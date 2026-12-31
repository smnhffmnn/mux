//go:build !notray

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/docs/setup"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/oauth"
	"github.com/smnhffmnn/mux/internal/provisioning"
	"github.com/smnhffmnn/mux/internal/proxy"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/sshclient"
	"github.com/smnhffmnn/mux/internal/tools"
)

// The components that speak from this file: the backend of the desktop UI,
// the device-code flow and the connection tests behind the Test button. The
// self-update logs through updateLog (update.go).
var (
	desktopLog  = logging.For("desktop")
	oauthLog    = logging.For("oauth")
	connTestLog = logging.For("test")
)

// App is the Wails v3 service struct. All exported methods become frontend bindings.
type App struct {
	ctx       context.Context
	cfg       *config.Config
	version   string
	buildTime string
	startTime time.Time
	port      int
	mcpServer *server.MCPServer
	tm        *tunnelManager

	// oauth runs the browser-based OAuth flows (internal/oauth); the App
	// contributes mounting and frontend notification via onOAuthAuthorized.
	oauth *oauth.Manager

	deviceMu      sync.Mutex
	pendingDevice map[string]*pendingDeviceFlow

	// obs is the activity journal and the telemetry of the process (set by
	// runDesktop before the app serves).
	obs *observability

	// emitEvent sends a named event to the Wails frontend (set by main before app.Run).
	// Nil in stdio mode.
	emitEvent func(name string, data any)

	// book tracks the MCP tool names and io.Closers (e.g. sql.DB pools) per
	// connection for removal on hot-reload; shared with startup registration.
	book *toolBook
}

type pendingDeviceFlow struct {
	connName   string
	deviceCode string
	clientID   string
	scopes     string
	expiresAt  time.Time
}

// NewApp creates the App instance. Called before wails.Run().
func NewApp(cfg *config.Config, version, buildTime string, port int, mcpServer *server.MCPServer, tm *tunnelManager, book *toolBook) *App {
	a := &App{
		cfg:           cfg,
		version:       version,
		buildTime:     buildTime,
		startTime:     time.Now(),
		port:          port,
		mcpServer:     mcpServer,
		tm:            tm,
		pendingDevice: make(map[string]*pendingDeviceFlow),
		book:          book,
	}
	a.oauth = oauth.NewManager(cfg, port, a.onOAuthAuthorized)
	return a
}

// onOAuthAuthorized runs after a successful token exchange: reload the
// connection in the background, which mounts the proxy with the fresh token
// and tracks its tools like every other mount, and notify the frontend.
// Called synchronously from the OAuth callback handler — keep it fast, the
// provider's browser redirect is waiting on the response.
func (a *App) onOAuthAuthorized(service string) {
	oauthAuthorizedReload(a.cfg, a)(service)
	if a.emitEvent != nil {
		a.emitEvent("oauth:complete", service)
	}
}

// --- Hot-reload: ToolReloader interface ---

// ReloadConnection re-registers MCP tools for a connection (implements tools.ToolReloader).
func (a *App) ReloadConnection(conn config.Connection) {
	a.registerConnectionTools(conn)
}

// UnloadConnection removes MCP tools for a connection (implements tools.ToolReloader).
func (a *App) UnloadConnection(name string) {
	a.unregisterConnectionTools(name)
}

// unregisterConnectionTools removes all MCP tools previously registered for a connection
// and closes any associated resources (e.g. sql.DB pools).
func (a *App) unregisterConnectionTools(connName string) {
	if a.mcpServer == nil {
		return
	}
	a.book.remove(a.mcpServer, connName)
}

// registerConnectionTools registers (or re-registers) MCP tools for a connection.
func (a *App) registerConnectionTools(conn config.Connection) {
	if a.mcpServer == nil {
		return
	}

	// Always unregister first to avoid duplicates
	a.unregisterConnectionTools(conn.Name)

	if !conn.Enabled() {
		return
	}

	if config.IsProxyType(conn.Type) {
		a.registerProxyConnection(conn)
		return
	}

	// Resolve tunnel dialer (fail-closed)
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			desktopLog.Error("connection skipped, tunnel not available", "connection", conn.Name, "type", conn.Type, "tunnel", conn.Tunnel)
			return
		}
		dialer = t
	}

	names, closer, err := tools.RegisterConnection(a.mcpServer, conn, dialer)
	if err != nil {
		desktopLog.Error("connection not available", "connection", conn.Name, "type", conn.Type, logging.Err(err))
		return
	}
	a.book.record(conn.Name, names, closer)
}

// oauthMount builds the OAuth proxy mount for a connection. Thin wrapper
// around the shared oauthProxyMount builder (register.go) that supplies the
// app's port — shared by hot-reload (which also serves the post-authorization
// mount) and the test button so their transport construction cannot drift
// apart (the test button once omitted the client credentials).
func (a *App) oauthMount(conn config.Connection, tokenStore *config.KeychainTokenStore) proxy.Mount {
	return oauthProxyMount(conn, a.port, tokenStore)
}

// registerProxyConnection handles hot-reload for proxy-type connections.
func (a *App) registerProxyConnection(conn config.Connection) {
	var mount proxy.Mount
	if conn.OAuth {
		tokenStore := config.NewKeychainTokenStore(conn.Name)
		if !tokenStore.HasToken() {
			return
		}
		mount = a.oauthMount(conn, tokenStore)
	} else {
		// Token, custom-header, and/or no-auth mount — routed through the
		// connection's tunnel when set (fail-closed if it's unavailable).
		m, err := newProxyTokenMount(conn, conn.Token, a.tm)
		if err != nil {
			desktopLog.Error("proxy connection skipped", "connection", conn.Name, "type", conn.Type, logging.Err(err))
			return
		}
		mount = m
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	names, err := proxy.RegisterMount(ctx, a.mcpServer, mount)
	if err != nil {
		desktopLog.Error("proxy connection not available", "connection", conn.Name, "type", conn.Type, logging.Err(err))
		return
	}
	a.book.record(conn.Name, names, nil)
}

// --- Connection type registry ---
// The single source of truth for connection types lives in config.AllTypes.
// See internal/config/types.go.

func allTypes() []TypeListEntry {
	var types []TypeListEntry
	for _, td := range config.AllTypes {
		types = append(types, TypeListEntry{Type: td.Type, Label: td.Label})
	}
	sort.Slice(types, func(i, j int) bool {
		return strings.ToLower(types[i].Label) < strings.ToLower(types[j].Label)
	})
	return types
}

// checkboxValue is the form value of a checkbox field: "true" or "".
func checkboxValue(on bool) string {
	if on {
		return "true"
	}
	return ""
}

func buildConnInfo(conn config.Connection) ConnInfo {
	td := config.LookupType(conn.Type)

	var summary string
	switch {
	case config.IsProxyType(conn.Type), conn.Type == config.TypeHTTP, conn.Type == config.TypeFirecrawl, conn.Type == config.TypeBrave, conn.Type == config.TypeOpenAI, conn.Type == config.TypeElevenLabs, conn.Type == config.TypeRecraft, conn.Type == config.TypeIdeogram, conn.Type == config.TypeGemini, conn.Type == config.TypeHyperbrowser, conn.Type == config.TypeYouTrackREST:
		summary = conn.URL
	case conn.Type == config.TypeMicrosoftGraph:
		summary = "Microsoft Graph API"
	case conn.Type == config.TypeGoogleTagManager:
		summary = "Google Tag Manager"
	case conn.Type == config.TypeSSH:
		if conn.Host != "" {
			summary = fmt.Sprintf("%s@%s:%d", conn.User, conn.Host, conn.Port)
		}
	case conn.Type == config.TypeIMAP:
		if conn.Host != "" {
			summary = fmt.Sprintf("%s@%s:%d", conn.User, conn.Host, conn.Port)
			if conn.SendEnabled() {
				summary += fmt.Sprintf(" · sends via %s", conn.SMTPHost)
			}
		}
	case conn.Type == config.TypeSupabase:
		if conn.ProjectRef != "" {
			summary = "Supabase " + conn.ProjectRef
			if conn.ReadOnly {
				summary += " · read-only"
			}
		}
	case conn.Type == config.TypeBunq:
		summary = "bunq"
		if config.BunqSandbox(conn) {
			summary += " sandbox"
		}
		if conn.ReadOnly {
			summary += " · read-only"
		}
	case conn.Type == config.TypeHetznerCloud:
		summary = "Hetzner Cloud"
		switch {
		case conn.ReadOnly:
			summary += " · read-only"
		case conn.AllowLifecycle:
			summary += " · lifecycle allowed"
		default:
			summary += " · writes without lifecycle"
		}
		if len(conn.ProtectedResources) > 0 {
			summary += fmt.Sprintf(" · %d protected", len(conn.ProtectedResources))
		}
	case conn.Type == config.TypeNylas:
		if config.NylasApplicationMode(conn) {
			summary = fmt.Sprintf("Nylas %s · all grants of the application", conn.Region)
		} else {
			mailbox := conn.GrantID
			if conn.User != "" {
				mailbox = conn.User
			}
			summary = fmt.Sprintf("Nylas %s · %s", conn.Region, mailbox)
		}
		if conn.SendEnabled() {
			summary += " · sends"
		}
		if conn.ReadOnly {
			summary += " · read-only"
		}
	default:
		if conn.Host != "" {
			summary = fmt.Sprintf("%s:%d/%s", conn.Host, conn.Port, conn.Database)
		}
	}

	var fields []FieldInfo
	if td != nil {
		for _, fd := range td.Fields {
			fi := FieldInfo{
				Key:         fd.Key,
				Label:       fd.Label,
				Placeholder: fd.Placeholder,
				Secret:      fd.Secret,
				Small:       fd.Small,
				Multiline:   fd.Multiline,
				Checkbox:    fd.Checkbox,
			}
			if !fd.Secret {
				switch fd.Key {
				case "host":
					fi.Value = conn.Host
				case "port":
					if conn.Port > 0 {
						fi.Value = fmt.Sprintf("%d", conn.Port)
					}
				case "user":
					fi.Value = conn.User
				case "database":
					fi.Value = conn.Database
				case "url":
					fi.Value = conn.URL
				case "client_id":
					fi.Value = conn.ClientID
				case "scopes":
					fi.Value = conn.Scopes
				case "token_header":
					fi.Value = conn.TokenHeader
				case "token_scheme":
					fi.Value = conn.TokenScheme
				case "basic_suffix":
					fi.Value = conn.BasicSuffix
				case "insecure_skip_verify":
					fi.Value = checkboxValue(conn.InsecureSkipVerify)
				case "headers":
					fi.Value = config.FormatHeaderLines(conn.Headers)
				case "protected_fields":
					fi.Value = config.FormatLines(conn.ProtectedFields)
				case "set_once_fields":
					fi.Value = config.FormatLines(conn.SetOnceFields)
				case "auth":
					fi.Value = conn.Auth
				case "key_file":
					fi.Value = conn.KeyFile
				case "host_key":
					fi.Value = conn.HostKey
				case "allow_commands":
					fi.Value = config.FormatLines(conn.AllowCommands)
				case "deny_commands":
					fi.Value = config.FormatLines(conn.DenyCommands)
				case "smtp_host":
					fi.Value = conn.SMTPHost
				case "smtp_port":
					if conn.SMTPPort > 0 {
						fi.Value = fmt.Sprintf("%d", conn.SMTPPort)
					}
				case "from_name":
					fi.Value = conn.FromName
				case "allow_send":
					fi.Value = checkboxValue(conn.AllowSend)
				case "smtp_saves_sent":
					fi.Value = checkboxValue(conn.SMTPSavesSent)
				case "project_ref":
					fi.Value = conn.ProjectRef
				case "region":
					fi.Value = conn.Region
				case "grant_id":
					fi.Value = conn.GrantID
				case "allow_lifecycle":
					fi.Value = checkboxValue(conn.AllowLifecycle)
				case "protected_resources":
					fi.Value = config.FormatLines(conn.ProtectedResources)
				}
			}
			if fd.Secret {
				switch fd.Key {
				case "password":
					fi.SecretStored = conn.Password != ""
				case "token":
					fi.SecretStored = conn.Token != ""
				case "private_key":
					fi.SecretStored = conn.PrivateKey != ""
				case "passphrase":
					fi.SecretStored = conn.Passphrase != ""
				}
			}
			fields = append(fields, fi)
		}
	}

	isOAuth := config.IsProxyType(conn.Type) && conn.OAuth
	oauthOK := false
	if isOAuth {
		tokenStore := config.NewKeychainTokenStore(conn.Name)
		oauthOK = tokenStore.HasToken()
	}

	isDeviceAuth := conn.Type == config.TypeMicrosoftGraph
	deviceAuthOK := false
	if isDeviceAuth {
		if rt, err := config.GetSecret(conn.Name + "-oauth-refresh-token"); err == nil && rt != "" {
			deviceAuthOK = true
		}
	}

	return ConnInfo{
		Name:          conn.Name,
		Type:          conn.Type,
		TypeLabel:     config.TypeLabel(conn.Type),
		Configured:    conn.Enabled(),
		Source:        conn.Source,
		Tunnel:        conn.Tunnel,
		Summary:       summary,
		IsProxy:       config.IsProxyType(conn.Type),
		IsOAuth:       isOAuth,
		OAuthOK:       oauthOK,
		IsProvisioned: conn.Source == config.SourceProvisioning,
		IsDeviceAuth:  isDeviceAuth,
		DeviceAuthOK:  deviceAuthOK,
		ReadOnly:      conn.ReadOnly,
		Instructions:  conn.Instructions,
		Fields:        fields,
	}
}

// ========== Read Bindings ==========

// GetPageData returns the full page state (connections, tunnels, provisioning, server info).
func (a *App) GetPageData() PageData {
	data := PageData{
		Server: a.serverInfo(),
		Types:  allTypes(),
		// Initialize as empty (non-nil) slices: a nil Go slice marshals to JSON
		// `null`, which crashes the frontend's `.length`/`.map` access on a fresh
		// install with no tunnels/connections configured.
		Tunnels:     []TunnelInfo{},
		Connections: []ConnInfo{},
	}

	data.Provisioning = a.buildProvisioningInfo("", false)

	for _, t := range a.cfg.AllTunnels() {
		connected := false
		if a.tm != nil {
			connected = a.tm.IsUp(t.Name)
		}
		data.Tunnels = append(data.Tunnels, buildTunnelInfo(t, connected))
	}

	for _, conn := range a.cfg.AllConnections() {
		data.Connections = append(data.Connections, buildConnInfo(conn))
	}
	sort.Slice(data.Connections, func(i, j int) bool {
		return strings.ToLower(data.Connections[i].Name) < strings.ToLower(data.Connections[j].Name)
	})

	return data
}

// GetServerInfo returns server metadata for the header.
func (a *App) GetServerInfo() ServerInfo {
	return a.serverInfo()
}

func (a *App) serverInfo() ServerInfo {
	return ServerInfo{
		Version:       a.version,
		Uptime:        time.Since(a.startTime).Round(time.Second).String(),
		Port:          a.port,
		BuildTime:     a.buildTime,
		CanSelfUpdate: selfUpdateURL() != "",
		LogPath:       logging.Path(),
	}
}

// OpenLogFolder reveals the log directory in the OS file manager.
func (a *App) OpenLogFolder() error {
	p := logging.Path()
	if p == "" {
		return fmt.Errorf("file logging is not active")
	}
	dir := filepath.Dir(p)
	var cmd *exec.Cmd
	switch goruntime.GOOS {
	case "darwin":
		cmd = exec.Command("open", dir)
	case "windows":
		cmd = exec.Command("explorer", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap the opener; without a Wait every click leaves a zombie process
	// behind for the lifetime of the app. Its exit code is meaningless
	// (explorer.exe reports 1 even on success), so it is ignored.
	go func() { _ = cmd.Wait() }()
	return nil
}

// GetConnectionTypes returns available connection types for the add dialog.
func (a *App) GetConnectionTypes() []TypeListEntry {
	return allTypes()
}

// GetSetupDoc returns the setup documentation markdown for a connection type.
// Returns an empty string if no documentation exists for the given type.
func (a *App) GetSetupDoc(typ string) string {
	return setup.Get(typ)
}

// GetConnection returns a single connection's info.
func (a *App) GetConnection(name string) *ConnInfo {
	conn := a.cfg.FindAnyConnection(name)
	if conn == nil {
		return nil
	}
	ci := buildConnInfo(*conn)
	return &ci
}

// ========== Write Bindings ==========

// AddConnection creates a new connection and returns its info.
func (a *App) AddConnection(name, typ string) (*ConnInfo, error) {
	name = strings.TrimSpace(strings.ToLower(strings.ReplaceAll(name, " ", "-")))
	if name == "" || typ == "" {
		return nil, fmt.Errorf("name and type are required")
	}

	if !config.ValidType(typ) {
		return nil, fmt.Errorf("unknown connection type: %s", typ)
	}

	if a.cfg.FindAnyConnection(name) != nil {
		return nil, fmt.Errorf("connection already exists: %s", name)
	}

	conn := config.Connection{
		Name:   name,
		Type:   typ,
		Source: config.SourceLocal,
	}
	config.ApplyConnectionDefaults(&conn)
	// Secrets stored under this name before the connection existed
	// (secret_set first, add second) are picked up now, not at the next start.
	config.LoadConnectionSecrets(&conn)
	a.cfg.Connections = append(a.cfg.Connections, conn)

	if err := a.cfg.Save(); err != nil {
		desktopLog.Error("could not save config file", logging.Err(err))
	}
	desktopLog.Info("connection added", "connection", conn.Name, "type", conn.Type)

	a.registerConnectionTools(conn)

	ci := buildConnInfo(conn)
	return &ci, nil
}

// invalidateOAuthTokens drops stored OAuth tokens for a connection. Called
// when a setting changes that makes existing tokens unusable (e.g. the Azure
// App Registration ID for microsoft-graph). Matches the keys actually used
// by the codebase — OAuth-proxy flows write "<name>-oauth-token" (the full
// token blob) and microsoft-graph / device-code flows write
// "<name>-oauth-refresh-token". Errors from DeleteSecret are ignored because
// the secret may not have been stored at all for a given connection.
func (a *App) invalidateOAuthTokens(connName string) {
	config.DeleteSecret(connName + "-oauth-token")
	config.DeleteSecret(connName + "-oauth-refresh-token")
	desktopLog.Info("oauth tokens invalidated, configuration changed", "connection", connName)
}

// SaveConnection saves connection fields and returns the updated info.
func (a *App) SaveConnection(name string, fields SaveConnectionRequest) (*ConnInfo, error) {
	conn := a.cfg.FindAnyConnection(name)
	if conn == nil {
		return nil, fmt.Errorf("connection not found: %s", name)
	}
	isProvisioned := conn.Source == config.SourceProvisioning

	// How the token is sent is checked before anything is written, with the
	// values the connection would end up with.
	auth := *conn
	if !isProvisioned {
		if fields.TokenHeader != "" && !config.ValidHeaderName(fields.TokenHeader) {
			return nil, fmt.Errorf("invalid token_header %q: must be a valid HTTP header name", fields.TokenHeader)
		}
		if fields.URL != "" {
			auth.URL = fields.URL
		}
		auth.TokenHeader, auth.TokenScheme, auth.BasicSuffix = fields.TokenHeader, fields.TokenScheme, fields.BasicSuffix
		if conn.Type == config.TypeHTTP {
			// Written as sent: cleared scopes are gone, an unticked checkbox
			// switches certificate verification back on.
			auth.Scopes = strings.TrimSpace(fields.Scopes)
			auth.InsecureSkipVerify = fields.InsecureSkipVerify
		}
		config.ApplyConnectionDefaults(&auth)
		if auth.TokenScheme == config.TokenSchemeBasic && auth.TokenHeader != "" {
			return nil, fmt.Errorf("token_scheme=basic ignores token_header (Basic always uses the Authorization header) — set only one")
		}
	}
	if fields.Token != "" {
		auth.Token = fields.Token
	}
	if err := config.ValidateTokenAuth(auth); err != nil {
		return nil, err
	}

	if !isProvisioned {
		if fields.Host != "" {
			conn.Host = fields.Host
		}
		if fields.Port != "" {
			fmt.Sscanf(fields.Port, "%d", &conn.Port)
		}
		if fields.User != "" {
			conn.User = fields.User
		}
		if fields.Database != "" {
			conn.Database = fields.Database
		}
		if fields.URL != "" {
			conn.URL = fields.URL
		}
		if fields.Scopes != "" {
			conn.Scopes = fields.Scopes
		}
		// Client ID change invalidates existing OAuth tokens (they were issued
		// against the old Azure app). Drop them proactively so the UI surfaces
		// the Reauthorize path instead of a zombie "token present, all calls 401".
		if fields.ClientID != "" && fields.ClientID != conn.ClientID {
			a.invalidateOAuthTokens(conn.Name)
			conn.ClientID = fields.ClientID
		}
		conn.Tunnel = fields.Tunnel
		conn.Instructions = fields.Instructions
		conn.TokenHeader, conn.TokenScheme, conn.BasicSuffix = auth.TokenHeader, auth.TokenScheme, auth.BasicSuffix
		if conn.Type == config.TypeHTTP {
			conn.Scopes, conn.InsecureSkipVerify = auth.Scopes, auth.InsecureSkipVerify
		}
		headers, err := config.ParseHeaderLines(fields.Headers)
		if err != nil {
			return nil, fmt.Errorf("invalid headers: %w", err)
		}
		conn.Headers = headers
		protected := config.ParseLines(fields.ProtectedFields)
		if err := config.ValidateFieldGuards(protected); err != nil {
			return nil, fmt.Errorf("invalid protected_fields: %w", err)
		}
		setOnce := config.ParseLines(fields.SetOnceFields)
		if err := config.ValidateFieldGuards(setOnce); err != nil {
			return nil, fmt.Errorf("invalid set_once_fields: %w", err)
		}
		conn.ProtectedFields = protected
		conn.SetOnceFields = setOnce

		if fields.Auth != "" && !sshclient.ValidAuth(fields.Auth) {
			return nil, fmt.Errorf("invalid auth %q: must be %q or %q", fields.Auth, sshclient.AuthKey, sshclient.AuthAgent)
		}
		if conn.Type == config.TypeSSH {
			// Plain text fields are written as sent, so a cleared field clears
			// the value (same as instructions and tunnel above).
			conn.Auth = fields.Auth
			conn.KeyFile = fields.KeyFile
			if hk := strings.TrimSpace(fields.HostKey); hk != "" {
				if _, err := sshclient.ParsePublicKey(hk); err != nil {
					return nil, fmt.Errorf("invalid host_key: %w", err)
				}
				conn.HostKey = hk
			} else {
				conn.HostKey = ""
			}
			allow := config.ParseLines(fields.AllowCommands)
			if err := config.ValidateCommandPatterns(allow); err != nil {
				return nil, fmt.Errorf("invalid allow_commands: %w", err)
			}
			deny := config.ParseLines(fields.DenyCommands)
			if err := config.ValidateCommandPatterns(deny); err != nil {
				return nil, fmt.Errorf("invalid deny_commands: %w", err)
			}
			conn.AllowCommands = allow
			conn.DenyCommands = deny
		}
		if conn.Type == config.TypeIMAP {
			// Written as sent, like the ssh fields: a cleared field clears the
			// value, an unticked checkbox switches sending off.
			next := *conn
			next.SMTPHost = strings.TrimSpace(fields.SMTPHost)
			next.SMTPPort = 0
			if p := strings.TrimSpace(fields.SMTPPort); p != "" {
				port, err := strconv.Atoi(p)
				if err != nil {
					return nil, fmt.Errorf("invalid smtp_port %q: must be a number", p)
				}
				next.SMTPPort = port
			}
			next.FromName = strings.TrimSpace(fields.FromName)
			next.AllowSend = fields.AllowSend
			next.SMTPSavesSent = fields.SMTPSavesSent
			config.ApplyConnectionDefaults(&next)
			if err := config.ValidateIMAPSending(next); err != nil {
				return nil, err
			}
			conn.SMTPHost, conn.SMTPPort, conn.FromName = next.SMTPHost, next.SMTPPort, next.FromName
			conn.AllowSend, conn.SMTPSavesSent = next.AllowSend, next.SMTPSavesSent
		}
		if conn.Type == config.TypeSupabase {
			// Written as sent: a cleared URL falls back to the default host.
			next := *conn
			next.ProjectRef = strings.TrimSpace(fields.ProjectRef)
			next.URL = strings.TrimSpace(fields.URL)
			config.ApplyConnectionDefaults(&next)
			if err := config.ValidateSupabase(next); err != nil {
				return nil, err
			}
			conn.ProjectRef, conn.URL = next.ProjectRef, next.URL
		}
		if conn.Type == config.TypeBunq {
			// Written as sent: a cleared URL falls back to the production host.
			next := *conn
			next.URL = strings.TrimSpace(fields.URL)
			config.ApplyConnectionDefaults(&next)
			if err := config.ValidateBunq(next); err != nil {
				return nil, err
			}
			conn.URL = next.URL
		}
		if conn.Type == config.TypeHetznerCloud {
			// Written as sent: an unticked checkbox switches lifecycle
			// operations off, a cleared list guards nothing, a cleared URL
			// falls back to the default host.
			next := *conn
			next.AllowLifecycle = fields.AllowLifecycle
			next.ProtectedResources = config.ParseLines(fields.ProtectedResources)
			next.URL = strings.TrimSpace(fields.URL)
			config.ApplyConnectionDefaults(&next)
			if err := config.ValidateHetznerCloud(next); err != nil {
				return nil, err
			}
			conn.AllowLifecycle, conn.ProtectedResources, conn.URL = next.AllowLifecycle, next.ProtectedResources, next.URL
		}
		if conn.Type == config.TypeNylas {
			// Written as sent, like the imap fields: a cleared field clears the
			// value, an unticked checkbox switches sending off.
			next := *conn
			next.Region = strings.ToLower(strings.TrimSpace(fields.Region))
			next.GrantID = strings.TrimSpace(fields.GrantID)
			next.User = strings.TrimSpace(fields.User) // the mailbox address; cleared, it is read from the grant again
			next.FromName = strings.TrimSpace(fields.FromName)
			next.AllowSend = fields.AllowSend
			config.ApplyConnectionDefaults(&next)
			if err := config.ValidateNylas(next); err != nil {
				return nil, err
			}
			conn.Region, conn.GrantID, conn.User = next.Region, next.GrantID, next.User
			conn.FromName, conn.AllowSend = next.FromName, next.AllowSend
		}
	}

	// The names of the secrets that were stored, for the log; never a value.
	var stored []string
	if fields.PrivateKey != "" {
		conn.PrivateKey = fields.PrivateKey
		if err := config.SaveSecret(conn.Name+"-private-key", fields.PrivateKey); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "connection", conn.Name, "key", conn.Name+"-private-key", logging.Err(err))
		} else {
			stored = append(stored, conn.Name+"-private-key")
		}
	}
	if fields.Passphrase != "" {
		conn.Passphrase = fields.Passphrase
		if err := config.SaveSecret(conn.Name+"-private-key-passphrase", fields.Passphrase); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "connection", conn.Name, "key", conn.Name+"-private-key-passphrase", logging.Err(err))
		} else {
			stored = append(stored, conn.Name+"-private-key-passphrase")
		}
	}

	if fields.Password != "" {
		conn.Password = fields.Password
		if err := config.SaveSecret(conn.Name+"-password", fields.Password); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "connection", conn.Name, "key", conn.Name+"-password", logging.Err(err))
		} else {
			stored = append(stored, conn.Name+"-password")
		}
	}
	if fields.Token != "" {
		conn.Token = fields.Token
		if err := config.SaveSecret(conn.Name+"-token", fields.Token); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "connection", conn.Name, "key", conn.Name+"-token", logging.Err(err))
		} else {
			stored = append(stored, conn.Name+"-token")
		}
		if tp := proxy.GetTokenProvider(conn.Name); tp != nil {
			tp.Set(fields.Token)
		}
	}

	if !isProvisioned {
		if err := a.cfg.Save(); err != nil {
			desktopLog.Error("could not save config file", logging.Err(err))
		}
	}
	if len(stored) > 0 {
		desktopLog.Info("connection saved", "connection", conn.Name, "type", conn.Type, "keys", stored)
	} else {
		desktopLog.Info("connection saved", "connection", conn.Name, "type", conn.Type)
	}

	a.registerConnectionTools(*conn)

	ci := buildConnInfo(*conn)
	return &ci, nil
}

// DeleteConnection removes a local connection.
func (a *App) DeleteConnection(name string) error {
	// Before anything changes: a connection deleted while its secrets
	// cannot be would leave them for the next connection of that name.
	if err := config.ConnectionSecretsDeletable(); err != nil {
		return err
	}
	found := false
	var deleted config.Connection
	var newConns []config.Connection
	for _, c := range a.cfg.Connections {
		if c.Name == name {
			if c.Source == config.SourceProvisioning {
				return fmt.Errorf("provisioned connections cannot be deleted")
			}
			found = true
			deleted = c
			continue
		}
		newConns = append(newConns, c)
	}

	if !found {
		return fmt.Errorf("connection not found: %s", name)
	}

	a.unregisterConnectionTools(name)
	a.cfg.Connections = newConns
	if err := a.cfg.Save(); err != nil {
		// The connection comes back at the next start; its secrets stay
		// with it rather than leaving it without credentials.
		desktopLog.Error("could not save config file, secrets of the connection kept", "connection", name, logging.Err(err))
		return nil
	}
	desktopLog.Info("connection deleted", "connection", name, "type", deleted.Type)
	// No credential outlives its connection (same rule as connection_delete).
	if _, err := config.DeleteConnectionSecrets(deleted.Name, a.cfg.AllConnections()); err != nil {
		return fmt.Errorf("connection %q deleted, but its secrets were kept: %w", name, err)
	}
	return nil
}

// AddTunnel creates a new tunnel and returns its info.
func (a *App) AddTunnel(name, typ string) (*TunnelInfo, error) {
	name = strings.TrimSpace(strings.ToLower(strings.ReplaceAll(name, " ", "-")))
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}

	if typ != config.TunnelTypeWireGuard && typ != config.TunnelTypeSSH {
		return nil, fmt.Errorf("type must be 'wireguard' or 'ssh'")
	}

	if a.cfg.FindAnyTunnel(name) != nil {
		return nil, fmt.Errorf("tunnel already exists: %s", name)
	}

	t := config.TunnelConfig{
		Name:   name,
		Type:   typ,
		Source: config.SourceLocal,
	}
	if typ == config.TunnelTypeSSH {
		t.Port = 22
	} else {
		t.MTU = 1420
		t.KeepAlive = 25
	}
	a.cfg.Tunnels = append(a.cfg.Tunnels, t)

	if err := a.cfg.Save(); err != nil {
		desktopLog.Error("could not save config file", logging.Err(err))
	}
	desktopLog.Info("tunnel added", "tunnel", t.Name, "type", t.Type)

	info := buildTunnelInfo(t, false)
	return &info, nil
}

// SaveTunnel saves tunnel fields and returns the updated info.
func (a *App) SaveTunnel(name string, fields SaveTunnelRequest) (*TunnelInfo, error) {
	t := a.cfg.FindAnyTunnel(name)
	if t == nil {
		return nil, fmt.Errorf("tunnel not found: %s", name)
	}
	isProvisioned := t.Source == config.SourceProvisioning

	if !isProvisioned {
		// WireGuard fields
		if fields.PeerPublicKey != "" {
			t.PeerPublicKey = fields.PeerPublicKey
		}
		if fields.PeerEndpoint != "" {
			t.PeerEndpoint = fields.PeerEndpoint
		}
		if fields.AllowedIPs != "" {
			t.AllowedIPs = fields.AllowedIPs
		}
		if fields.TunnelAddress != "" {
			t.TunnelAddress = fields.TunnelAddress
		}
		if fields.DNS != "" {
			t.DNS = fields.DNS
		}
		if fields.MTU != "" {
			fmt.Sscanf(fields.MTU, "%d", &t.MTU)
		}
		if fields.KeepAlive != "" {
			fmt.Sscanf(fields.KeepAlive, "%d", &t.KeepAlive)
		}

		// SSH fields
		if fields.Host != "" {
			t.Host = fields.Host
		}
		if fields.Port != "" {
			fmt.Sscanf(fields.Port, "%d", &t.Port)
		}
		if fields.User != "" {
			t.User = fields.User
		}
		if fields.KeyFile != "" {
			t.KeyFile = fields.KeyFile
		}
		if fields.Auth != "" {
			if !sshclient.ValidAuth(fields.Auth) {
				return nil, fmt.Errorf("invalid auth %q: must be %q or %q", fields.Auth, sshclient.AuthKey, sshclient.AuthAgent)
			}
			t.Auth = fields.Auth
		}
		if fields.InsecureHostKey != nil {
			t.InsecureHostKey = *fields.InsecureHostKey
		}
	}

	// Secrets — always saveable (even for provisioned tunnels, to allow local key override)
	// The names of the secrets that were stored, for the log; never a value.
	var stored []string
	if fields.PrivateKey != "" {
		t.PrivateKey = fields.PrivateKey
		if err := config.SaveSecret("tunnel-"+name+"-private-key", fields.PrivateKey); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "tunnel", name, "key", "tunnel-"+name+"-private-key", logging.Err(err))
		} else {
			stored = append(stored, "tunnel-"+name+"-private-key")
		}
	}
	if fields.Passphrase != "" {
		t.Passphrase = fields.Passphrase
		if err := config.SaveSecret("tunnel-"+name+"-private-key-passphrase", fields.Passphrase); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "tunnel", name, "key", "tunnel-"+name+"-private-key-passphrase", logging.Err(err))
		} else {
			stored = append(stored, "tunnel-"+name+"-private-key-passphrase")
		}
	}
	if fields.PresharedKey != "" {
		t.PresharedKey = fields.PresharedKey
		if err := config.SaveSecret("tunnel-"+name+"-preshared-key", fields.PresharedKey); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "tunnel", name, "key", "tunnel-"+name+"-preshared-key", logging.Err(err))
		} else {
			stored = append(stored, "tunnel-"+name+"-preshared-key")
		}
	}

	if !isProvisioned {
		if err := a.cfg.Save(); err != nil {
			desktopLog.Error("could not save config file", logging.Err(err))
		}
	}

	connected := false
	if a.tm != nil {
		connected = a.tm.IsUp(name)
	}
	info := buildTunnelInfo(*t, connected)
	if len(stored) > 0 {
		desktopLog.Info("tunnel saved", "tunnel", name, "type", info.Type, "keys", stored)
	} else {
		desktopLog.Info("tunnel saved", "tunnel", name, "type", info.Type)
	}
	return &info, nil
}

// DeleteTunnel removes a local tunnel.
func (a *App) DeleteTunnel(name string) error {
	found := false
	var newTunnels []config.TunnelConfig
	for _, t := range a.cfg.Tunnels {
		if t.Name == name {
			if t.Source == config.SourceProvisioning {
				return fmt.Errorf("provisioned tunnels cannot be deleted")
			}
			found = true
			continue
		}
		newTunnels = append(newTunnels, t)
	}

	if !found {
		return fmt.Errorf("tunnel not found: %s", name)
	}

	a.cfg.Tunnels = newTunnels
	if err := a.cfg.Save(); err != nil {
		desktopLog.Error("could not save config file", logging.Err(err))
	}

	// Best-effort cleanup of orphaned secrets
	config.DeleteSecret("tunnel-" + name + "-private-key")
	config.DeleteSecret("tunnel-" + name + "-private-key-passphrase")
	config.DeleteSecret("tunnel-" + name + "-preshared-key")

	desktopLog.Info("tunnel deleted", "tunnel", name)

	return nil
}

// buildTunnelInfo creates a TunnelInfo from a TunnelConfig.
func buildTunnelInfo(t config.TunnelConfig, connected bool) TunnelInfo {
	typ := config.TunnelTypeWireGuard
	if t.IsSSH() {
		typ = config.TunnelTypeSSH
	}
	return TunnelInfo{
		Name:            t.Name,
		Type:            typ,
		PeerEndpoint:    t.PeerEndpoint,
		TunnelAddress:   t.TunnelAddress,
		PeerPublicKey:   t.PeerPublicKey,
		AllowedIPs:      t.AllowedIPs,
		DNS:             t.DNS,
		MTU:             t.MTU,
		KeepAlive:       t.KeepAlive,
		Host:            t.Host,
		Port:            t.Port,
		User:            t.User,
		Auth:            t.Auth,
		KeyFile:         t.KeyFile,
		InsecureHostKey: t.InsecureHostKey,
		Source:          t.Source,
		Connected:       connected,
		PrivateKeySet:   t.PrivateKey != "",
		PassphraseSet:   t.Passphrase != "",
		PresharedKeySet: t.PresharedKey != "",
	}
}

// TunnelLookup resolves a hostname through a WireGuard tunnel's DNS.
// Only works for WireGuard tunnels (SSH tunnels do not provide DNS resolution).
func (a *App) TunnelLookup(tunnelName, hostname string) *TestResult {
	// DNS lookup is WireGuard-specific (gVisor netstack)
	wgTunnel := a.tm.wg.Get(tunnelName)
	if wgTunnel == nil {
		return &TestResult{Connection: tunnelName, Message: fmt.Sprintf("tunnel %q not available or not a WireGuard tunnel (DNS lookup requires WireGuard)", tunnelName)}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	addrs, err := wgTunnel.LookupHost(ctx, hostname)
	if err != nil {
		return &TestResult{
			Connection: tunnelName,
			Message:    fmt.Sprintf("DNS lookup failed: %v", err),
			Latency:    time.Since(start).Round(time.Millisecond).String(),
		}
	}

	return &TestResult{
		Connection: tunnelName,
		Connected:  true,
		Message:    fmt.Sprintf("Resolved: %s", strings.Join(addrs, ", ")),
		Latency:    time.Since(start).Round(time.Millisecond).String(),
	}
}

// TestConnection tests a connection and returns the result.
func (a *App) TestConnection(name string) *TestResult {
	conn := a.cfg.FindAnyConnection(name)
	if conn == nil {
		return &TestResult{Connection: name, Message: "Connection not found"}
	}

	if conn.Tunnel != "" {
		testLog(name, "connection test started", "type", conn.Type, "tunnel", conn.Tunnel)
	} else {
		testLog(name, "connection test started", "type", conn.Type)
	}

	// Vault-exclusive setups: config.Load ran before the vault was unlocked,
	// so conn.Token can still be empty here while the live mounts resolved
	// their token from the secret store after the unlock (register.go,
	// retryAfterVaultUnlock). The test must see the same token the live path
	// uses, or it reports a false 401.
	if conn.Token == "" {
		if tok, err := config.GetSecret(conn.Name + "-token"); err == nil && tok != "" {
			testLog(name, "token resolved from secret store")
			c := *conn
			c.Token = tok
			conn = &c
		}
	}

	if conn.Type == config.TypeSSH && conn.Auth != sshclient.AuthAgent && conn.PrivateKey == "" && conn.KeyFile == "" {
		if key, err := config.GetSecret(conn.Name + "-private-key"); err == nil && key != "" {
			testLog(name, "private key resolved from secret store")
			c := *conn
			c.PrivateKey = key
			if pp, err := config.GetSecret(conn.Name + "-private-key-passphrase"); err == nil {
				c.Passphrase = pp
			}
			conn = &c
		}
	}

	start := time.Now()
	var result testResponse

	switch conn.Type {
	case config.TypeSSH:
		result = a.testSSH(*conn)
	case config.TypeSupabase:
		result = a.testSupabase(*conn)
	case config.TypeBunq:
		result = a.testBunq(*conn)
	case config.TypeHetznerCloud:
		result = a.testHetznerCloud(*conn)
	case config.TypeMariaDB:
		result = a.testMariaDB(*conn)
	case config.TypeClickHouse:
		result = a.testClickHouse(*conn)
	case config.TypePostgreSQL:
		result = a.testPostgreSQL(*conn)
	case config.TypeHTTP:
		result = a.testHTTP(*conn)
	case config.TypeFirecrawl:
		result = a.testFirecrawl(*conn)
	case config.TypeBrave:
		result = a.testBrave(*conn)
	case config.TypeOpenAI:
		result = a.testOpenAI(*conn)
	case config.TypeElevenLabs:
		result = a.testElevenLabs(*conn)
	case config.TypeRecraft:
		result = a.testRecraft(*conn)
	case config.TypeIdeogram:
		result = a.testIdeogram(*conn)
	case config.TypeMicrosoftGraph:
		result = a.testMicrosoftGraph(*conn)
	case config.TypeGoogleTagManager:
		result = a.testGoogleTagManager(*conn)
	case config.TypeMeilisearch:
		result = a.testMeilisearch(*conn)
	case config.TypeYouTrackAgile:
		result = a.testYouTrackAgile(*conn)
	case config.TypeYouTrackREST:
		result = a.testYouTrackREST(*conn)
	case config.TypeAsana:
		result = a.testAsana(*conn)
	case config.TypeGemini:
		result = a.testGemini(*conn)
	case config.TypeHyperbrowser:
		result = a.testHyperbrowser(*conn)
	case config.TypeIMAP:
		result = a.testIMAP(*conn)
	case config.TypeNylas:
		result = a.testNylas(*conn)
	case config.TypeGit:
		result = a.testGit(*conn)
	default:
		if config.IsProxyType(conn.Type) {
			if conn.OAuth {
				result = a.testOAuthProxy(*conn)
			} else {
				result = a.testTokenProxy(*conn)
			}
		} else {
			result = testResponse{Connection: conn.Name, Connected: false, Message: "Unknown type: " + conn.Type}
		}
	}

	elapsed := time.Since(start).Round(time.Millisecond)
	latency := elapsed.String()
	// The outcome is the one line of a test a reader sees without asking for
	// debug detail. The message is what the Test button shows.
	if result.Connected {
		connTestLog.Info("connection test passed", "connection", name, "type", conn.Type, "duration", elapsed, "result", result.Message)
	} else {
		connTestLog.Info("connection test failed", "connection", name, "type", conn.Type, "duration", elapsed, logging.Err(errors.New(result.Message)))
	}

	return &TestResult{
		Connection: result.Connection,
		Connected:  result.Connected,
		Message:    result.Message,
		Latency:    latency,
	}
}

// SetupProvisioning saves provisioning endpoint and token.
func (a *App) SetupProvisioning(endpoint, token string) (*ProvisioningInfo, error) {
	if endpoint == "" && token == "" {
		return nil, fmt.Errorf("enter at least an endpoint or token")
	}
	if endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("endpoint must be a valid http(s) URL")
		}
	}

	// Upsert the default (unnamed) endpoint. Multi-endpoint setups are configured
	// via config.toml or MCP provisioning_set tool with a name.
	defaultEp := a.cfg.FindProvisioning("")
	if defaultEp == nil {
		a.cfg.Provisioning = append(a.cfg.Provisioning, config.ProvisioningConfig{})
		defaultEp = &a.cfg.Provisioning[len(a.cfg.Provisioning)-1]
	}
	if endpoint != "" {
		defaultEp.Endpoint = endpoint
	}
	// The name of the secret that was stored, for the log; never its value.
	var stored []string
	if token != "" {
		defaultEp.Token = token
		if err := config.SaveSecret(defaultEp.SecretKey(), token); err != nil {
			desktopLog.Warn("could not save secret, kept in memory until restart", "key", defaultEp.SecretKey(), logging.Err(err))
		} else {
			stored = append(stored, defaultEp.SecretKey())
		}
	}
	if err := a.cfg.Save(); err != nil {
		desktopLog.Error("could not save config file", logging.Err(err))
	}
	if len(stored) > 0 {
		desktopLog.Info("provisioning endpoint set", "endpoint", redact.RawURL(defaultEp.Endpoint), "keys", stored)
	} else {
		desktopLog.Info("provisioning endpoint set", "endpoint", redact.RawURL(defaultEp.Endpoint))
	}

	info := a.buildProvisioningInfo("Provisioning settings saved.", true)
	return &info, nil
}

// SyncProvisioning fetches config from every configured endpoint and returns updated page data.
func (a *App) SyncProvisioning() (*PageData, error) {
	if !a.cfg.HasProvisioning() {
		return nil, fmt.Errorf("provisioning not configured (no endpoint with token)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Collect old provisioned connection names before overwriting (per endpoint).
	oldProvisioned := make(map[string]bool)
	for _, c := range a.cfg.AllConnections() {
		if c.Source == config.SourceProvisioning {
			oldProvisioned[c.Name] = true
		}
	}

	var totalTunnels, totalConns int
	var errs []string
	var toRegister []config.Connection
	for i := range a.cfg.Provisioning {
		p := a.cfg.Provisioning[i]
		if !p.Enabled() {
			continue
		}
		label := p.Name
		if label == "" {
			label = "default"
		}
		resp, err := provisioning.Fetch(ctx, p.Endpoint, p.Token, config.InstanceIdentity())
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", label, err))
			continue
		}
		a.cfg.SetProvisioned(p.Name, resp.Tunnels, resp.Connections)
		totalTunnels += len(resp.Tunnels)
		totalConns += len(resp.Connections)
		desktopLog.Info("provisioning endpoint synced", "provisioning", label, "tunnels", len(resp.Tunnels), "connections", len(resp.Connections))

		for _, c := range resp.Connections {
			delete(oldProvisioned, c.Name)
		}
		toRegister = append(toRegister, resp.Connections...)
	}

	// Start any provisioned tunnels that aren't running yet BEFORE registering
	// connections — a freshly provisioned connection may reference a tunnel mux
	// has never started, and registration is fail-closed on missing tunnels.
	// Read the list back from cfg (not resp) so keychain-supplemented secrets
	// from SetProvisioned are in effect.
	for name, err := range a.tm.StartMissing(a.cfg.AllTunnels()) {
		desktopLog.Warn("provisioned tunnel failed to start, connections using it will be skipped", "tunnel", name, logging.Err(err))
	}

	for _, conn := range toRegister {
		a.registerConnectionTools(conn)
	}

	// Unregister connections that were removed from any provisioning source.
	for name := range oldProvisioned {
		a.unregisterConnectionTools(name)
	}

	if len(errs) > 0 && totalConns == 0 && totalTunnels == 0 {
		return nil, fmt.Errorf("all provisioning endpoints failed: %s", strings.Join(errs, "; "))
	}
	desktopLog.Info("provisioning synced", "tunnels", totalTunnels, "connections", totalConns, "failed_endpoints", len(errs))

	data := a.GetPageData()
	msg := fmt.Sprintf("Synced: %d tunnels, %d connections", totalTunnels, totalConns)
	if len(errs) > 0 {
		msg += fmt.Sprintf(" (errors: %s)", strings.Join(errs, "; "))
	}
	data.Provisioning.ResultMessage = msg
	data.Provisioning.ResultSuccess = len(errs) == 0
	return &data, nil
}

// buildProvisioningInfo assembles the UI-facing view of provisioning status
// across all configured endpoints.
func (a *App) buildProvisioningInfo(resultMsg string, resultSuccess bool) ProvisioningInfo {
	totalT, totalC := a.cfg.ProvisioningStatus()
	info := ProvisioningInfo{
		Configured:    a.cfg.HasProvisioning(),
		Tunnels:       totalT,
		Connections:   totalC,
		ResultMessage: resultMsg,
		ResultSuccess: resultSuccess,
		// Non-nil so it marshals to JSON `[]`, not `null`. Without provisioning
		// endpoints configured the loop below never runs, leaving Endpoints nil,
		// which crashes the frontend's `endpoints.find`/`.length` access.
		Endpoints: []ProvisioningEndpointInfo{},
	}
	for _, p := range a.cfg.Provisioning {
		tc, cc := a.cfg.ProvisionedCountFor(p.Name)
		info.Endpoints = append(info.Endpoints, ProvisioningEndpointInfo{
			Name:        p.Name,
			Endpoint:    p.Endpoint,
			TokenSet:    p.Token != "",
			Tunnels:     tc,
			Connections: cc,
		})
	}
	return info
}

// SelfUpdate downloads the platform-specific binary and replaces the current one.
func (a *App) SelfUpdate() *UpdateResult {
	updateURL := selfUpdateURL()
	if updateURL == "" {
		return &UpdateResult{Message: "Self-update is not supported on this platform"}
	}

	exePath, err := os.Executable()
	if err != nil {
		return &UpdateResult{Message: fmt.Sprintf("Cannot determine exe path: %v", err)}
	}
	exePath, _ = filepath.EvalSymlinks(exePath)

	updateLog.Info("downloading update", "url", updateURL)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, updateURL, nil)
	httpClient := &http.Client{Timeout: 60 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return &UpdateResult{Message: fmt.Sprintf("Download failed: %v", err)}
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return &UpdateResult{Message: fmt.Sprintf("Download failed: HTTP %d", resp.StatusCode)}
	}

	newPath := exePath + ".new"
	oldPath := exePath + ".old"

	f, err := os.Create(newPath)
	if err != nil {
		return &UpdateResult{Message: fmt.Sprintf("Cannot write update: %v", err)}
	}

	written, err := io.Copy(f, resp.Body)
	f.Close()
	if err != nil {
		os.Remove(newPath)
		return &UpdateResult{Message: fmt.Sprintf("Download interrupted: %v", err)}
	}

	os.Chmod(newPath, 0755)

	// Swap: current → .old, new → current
	// On Windows the running .exe may be locked, but Rename (MoveFile) typically
	// works for the running executable on Windows (delete doesn't, but rename does).
	os.Remove(oldPath)
	if err := os.Rename(exePath, oldPath); err != nil {
		os.Remove(newPath)
		return &UpdateResult{Message: fmt.Sprintf("Cannot replace binary: %v", err)}
	}
	if err := os.Rename(newPath, exePath); err != nil {
		os.Rename(oldPath, exePath)
		return &UpdateResult{Message: fmt.Sprintf("Cannot rename update: %v", err)}
	}

	updateLog.Info("update installed, restart to use the new version", "path", exePath, "bytes", written)
	return &UpdateResult{
		Success: true,
		Message: fmt.Sprintf("Updated (%d KB). Restart mux to use new version.", written/1024),
	}
}

// ========== Auth Bindings ==========

// StartOAuth begins an OAuth flow and returns the auth URL.
func (a *App) StartOAuth(name string) (*OAuthStartResult, error) {
	authURL, err := a.oauth.Start(name)
	if err != nil {
		return nil, err
	}
	return &OAuthStartResult{AuthURL: authURL}, nil
}

// GetOAuthStatus checks if an OAuth flow has completed.
func (a *App) GetOAuthStatus(name string) *OAuthStatus {
	conn := a.cfg.FindAnyConnection(name)
	if conn == nil {
		return &OAuthStatus{Message: "Connection not found"}
	}

	if config.IsProxyType(conn.Type) && conn.OAuth {
		tokenStore := config.NewKeychainTokenStore(conn.Name)
		if tokenStore.HasToken() {
			return &OAuthStatus{Authorized: true, Message: "Authorization successful!"}
		}
	}

	return &OAuthStatus{Message: "Waiting for authorization..."}
}

// StartDeviceAuth begins a device code auth flow (Microsoft Graph).
func (a *App) StartDeviceAuth(name string) (*DeviceAuthStart, error) {
	conn := a.cfg.FindAnyConnection(name)
	if conn == nil || conn.Type != config.TypeMicrosoftGraph {
		return nil, fmt.Errorf("device auth not supported for: %s", name)
	}
	if conn.ClientID == "" {
		return nil, fmt.Errorf("microsoft-graph connection %q: client_id (Azure App Registration ID) is required", name)
	}

	scopes := conn.Scopes
	if scopes == "" {
		scopes = tools.GraphDefaultScopes
	}

	form := url.Values{
		"client_id": {conn.ClientID},
		"scope":     {scopes},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://login.microsoftonline.com/common/oauth2/v2.0/devicecode", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpClient := &http.Client{Timeout: 10 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("device code request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("device code error (HTTP %d): %s", resp.StatusCode, string(body))
	}

	var result struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse device code failed: %w", err)
	}

	a.deviceMu.Lock()
	a.pendingDevice[name] = &pendingDeviceFlow{
		connName:   name,
		deviceCode: result.DeviceCode,
		clientID:   conn.ClientID,
		scopes:     scopes,
		expiresAt:  time.Now().Add(time.Duration(result.ExpiresIn) * time.Second),
	}
	a.deviceMu.Unlock()

	oauthLog.Info("device code flow started", "connection", name)
	return &DeviceAuthStart{
		UserCode:        result.UserCode,
		VerificationURI: result.VerificationURI,
	}, nil
}

// GetDeviceAuthStatus checks if a device code auth flow has completed.
func (a *App) GetDeviceAuthStatus(name string) *DeviceAuthStatus {
	a.deviceMu.Lock()
	pending, ok := a.pendingDevice[name]
	a.deviceMu.Unlock()

	if !ok {
		if rt, err := config.GetSecret(name + "-oauth-refresh-token"); err == nil && rt != "" {
			return &DeviceAuthStatus{Completed: true, Message: "Authenticated!"}
		}
		return &DeviceAuthStatus{Message: "No pending authentication"}
	}

	if time.Now().After(pending.expiresAt) {
		a.deviceMu.Lock()
		delete(a.pendingDevice, name)
		a.deviceMu.Unlock()
		return &DeviceAuthStatus{Message: "Device code expired. Try again."}
	}

	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {pending.clientID},
		"device_code": {pending.deviceCode},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	httpClient := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://login.microsoftonline.com/common/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return &DeviceAuthStatus{Message: "Waiting for authorization..."}
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	json.Unmarshal(body, &tokenResp)

	switch tokenResp.Error {
	case "authorization_pending":
		return &DeviceAuthStatus{Message: "Waiting for authorization..."}
	case "authorization_declined":
		a.deviceMu.Lock()
		delete(a.pendingDevice, name)
		a.deviceMu.Unlock()
		return &DeviceAuthStatus{Message: "Authorization declined."}
	case "expired_token":
		a.deviceMu.Lock()
		delete(a.pendingDevice, name)
		a.deviceMu.Unlock()
		return &DeviceAuthStatus{Message: "Device code expired. Try again."}
	case "":
		if err := config.SaveSecret(name+"-oauth-refresh-token", tokenResp.RefreshToken); err != nil {
			oauthLog.Error("could not save refresh token", "connection", name, "key", name+"-oauth-refresh-token", logging.Err(err))
		}
		a.deviceMu.Lock()
		delete(a.pendingDevice, name)
		a.deviceMu.Unlock()
		oauthLog.Info("device code flow completed", "connection", name)
		return &DeviceAuthStatus{Completed: true, Message: "Successfully authenticated!"}
	default:
		a.deviceMu.Lock()
		delete(a.pendingDevice, name)
		a.deviceMu.Unlock()
		return &DeviceAuthStatus{Message: fmt.Sprintf("Auth error: %s", tokenResp.Error)}
	}
}

// ========== Test Connection Implementations ==========

type testResponse struct {
	Connection string
	Connected  bool
	Message    string
}

// testLog records one step of a connection test — tunnel resolution, target
// endpoint, HTTP status — as a debug record of the component "test". Only
// test runs log at this detail — normal operation does not pass through these
// helpers — so the detail is there where it matters (remote debugging) and
// absent elsewhere. msg is a constant; what varies goes into attrs as
// key-value pairs. Connection names, hosts and URLs are free-form (and may
// come from a remote provisioning endpoint): as attributes every sink encodes
// them as values, so none can forge a line of its own in a file people read
// as ground truth.
func testLog(conn string, msg string, attrs ...any) {
	connTestLog.Debug(msg, append([]any{"connection", conn}, attrs...)...)
}

// redactURL strips userinfo credentials from a URL before logging it —
// mux.log is meant to be handed around for debugging.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Redacted()
}

// tunnelUnavailable is the uniform fail-closed result for a test whose
// connection references a tunnel that is not up. Matches the live
// registration paths, which skip such connections instead of connecting
// directly past the tunnel.
func tunnelUnavailable(conn config.Connection) testResponse {
	testLog(conn.Name, "tunnel not available, failing closed", "tunnel", conn.Tunnel)
	return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("tunnel %q not available", conn.Tunnel)}
}

// testHTTPClient returns the HTTP client a connection test must use: routed
// through the connection's tunnel when one is set — like every live
// registration path, fail-closed (ok=false) when that tunnel is unavailable —
// and a direct client otherwise. It verifies certificates in both cases, as the
// live API types do. The http type tests through tools.HTTP.Probe instead,
// because insecure_skip_verify is its own. Proxy-type tests don't come through here — they share proxyTunnelClient
// with the live mounts via newProxyTokenMount.
func (a *App) testHTTPClient(conn config.Connection, timeout time.Duration) (*http.Client, bool) {
	tr := &http.Transport{}
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return nil, false
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return t.DialContext(ctx, network, addr)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}, true
}

// testGet runs an authenticated GET against url with the given headers and
// returns the response status, logging target and outcome. The response body
// is discarded — connection tests only interpret status codes.
func testGet(client *http.Client, connName, url string, headers map[string]string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("invalid URL: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	testLog(connName, "sending request", "method", http.MethodGet, "url", redactURL(url))
	resp, err := client.Do(req)
	if err != nil {
		testLog(connName, "request failed", logging.Err(err))
		return 0, err
	}
	resp.Body.Close()
	testLog(connName, "response received", "status", resp.StatusCode)
	return resp.StatusCode, nil
}

func (a *App) testMariaDB(conn config.Connection) testResponse {
	if !conn.Enabled() {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured"}
	}

	networkName := "tcp"
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		networkName = fmt.Sprintf("wg-test-%d", time.Now().UnixNano())
		mysql.RegisterDialContext(networkName, func(ctx context.Context, addr string) (net.Conn, error) {
			return t.DialContext(ctx, "tcp", addr)
		})
	}

	dsn := fmt.Sprintf("%s:%s@%s(%s:%d)/%s?timeout=5s",
		conn.User, conn.Password, networkName, conn.Host, conn.Port, conn.Database)
	testLog(conn.Name, "connecting to database", "host", conn.Host, "port", conn.Port, "database", conn.Database, "user", conn.User)

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	var version string
	db.QueryRow("SELECT VERSION()").Scan(&version)
	return testResponse{Connection: conn.Name, Connected: true, Message: "Connected: " + version}
}

func (a *App) testClickHouse(conn config.Connection) testResponse {
	if !conn.Enabled() {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured"}
	}

	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}

	testLog(conn.Name, "connecting to database", "host", conn.Host, "port", conn.Port, "database", conn.Database, "user", conn.User)
	db := tools.OpenClickHouseDB(conn, dialer)
	defer db.Close()

	if err := db.Ping(); err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	var version string
	db.QueryRow("SELECT version()").Scan(&version)
	return testResponse{Connection: conn.Name, Connected: true, Message: "Connected: ClickHouse " + version}
}

func (a *App) testPostgreSQL(conn config.Connection) testResponse {
	if !conn.Enabled() {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured"}
	}

	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}

	testLog(conn.Name, "connecting to database", "host", conn.Host, "port", conn.Port, "database", conn.Database, "user", conn.User)
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable&connect_timeout=5",
		url.QueryEscape(conn.User), url.QueryEscape(conn.Password),
		conn.Host, conn.Port, conn.Database)

	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	if dialer != nil {
		connector.Dialer(tools.NewPQDialerAdapter(dialer))
	}

	db := sql.OpenDB(connector)
	defer db.Close()

	if err := db.Ping(); err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	var version string
	db.QueryRow("SELECT version()").Scan(&version)
	return testResponse{Connection: conn.Name, Connected: true, Message: "Connected: " + version}
}

func (a *App) testHTTP(conn config.Connection) testResponse {
	if conn.URL == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "URL not configured"}
	}

	testURL := conn.URL
	// A Google access token is for the Google API only, not for the server
	// that delivered the connection.
	if conn.Source == config.SourceProvisioning && conn.TokenScheme != config.TokenSchemeGoogleServiceAccount {
		if epName, ok := a.cfg.ConnectionEndpointName(conn.Name); ok {
			if ep := a.cfg.FindProvisioning(epName); ep != nil && ep.Endpoint != "" {
				testURL = ep.Endpoint
			}
		} else if len(a.cfg.Provisioning) > 0 && a.cfg.Provisioning[0].Endpoint != "" {
			testURL = a.cfg.Provisioning[0].Endpoint
		}
	}

	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	h, err := tools.NewHTTP(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	testLog(conn.Name, "sending request", "method", http.MethodGet, "url", redactURL(testURL))
	status, err := h.Probe(ctx, testURL)
	if err != nil {
		testLog(conn.Name, "probe failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	testLog(conn.Name, "response received", "status", status)

	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: HTTP %d", status)}
}

func (a *App) testFirecrawl(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = tools.FirecrawlDefaultURL
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	// The probe is a real scrape, billed like any other. No maxAge is sent:
	// a cached copy of example.com proves URL and key just as well.
	probeURL := apiURL + tools.FirecrawlProbePath
	reqBody := strings.NewReader(`{"url":"https://example.com","formats":[{"type":"markdown"}],"onlyMainContent":true}`)
	req, err := http.NewRequest(http.MethodPost, probeURL, reqBody)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Invalid URL: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+conn.Token)

	testLog(conn.Name, "sending request", "method", http.MethodPost, "url", redactURL(probeURL))
	resp, err := httpClient.Do(req)
	if err != nil {
		testLog(conn.Name, "request failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	resp.Body.Close()
	testLog(conn.Name, "response received", "status", resp.StatusCode)

	connected, message := tools.FirecrawlProbeResult(resp.StatusCode)
	return testResponse{Connection: conn.Name, Connected: connected, Message: message}
}

func (a *App) testBrave(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://api.search.brave.com"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, apiURL+"/res/v1/web/search?q=test&count=1", map[string]string{"X-Subscription-Token": conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Brave Search API (HTTP %d)", status)}
}

func (a *App) testOpenAI(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://api.openai.com"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, apiURL+"/v1/models", map[string]string{"Authorization": "Bearer " + conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: OpenAI API (HTTP %d)", status)}
}

func (a *App) testElevenLabs(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://api.elevenlabs.io"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, apiURL+"/v1/user/subscription", map[string]string{"xi-api-key": conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: ElevenLabs API (HTTP %d)", status)}
}

func (a *App) testRecraft(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://external.api.recraft.ai/v1"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, apiURL+"/users/me", map[string]string{"Authorization": "Bearer " + conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Recraft API (HTTP %d)", status)}
}

func (a *App) testIdeogram(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://api.ideogram.ai"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	// Ideogram has no simple GET health endpoint. POST an empty body to the
	// generate endpoint: 400 = authenticated (bad request), 401/403 = bad key.
	req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/ideogram-v3/generate", strings.NewReader("{}"))
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Invalid URL: %v", err)}
	}
	req.Header.Set("Api-Key", conn.Token)
	req.Header.Set("Content-Type", "application/json")

	testLog(conn.Name, "sending request", "method", http.MethodPost, "url", redactURL(apiURL+"/v1/ideogram-v3/generate"))
	resp, err := httpClient.Do(req)
	if err != nil {
		testLog(conn.Name, "request failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	resp.Body.Close()
	testLog(conn.Name, "response received", "status", resp.StatusCode)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", resp.StatusCode)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Ideogram API (HTTP %d)", resp.StatusCode)}
}

func (a *App) testMicrosoftGraph(conn config.Connection) testResponse {
	rt, err := config.GetSecret(conn.Name + "-oauth-refresh-token")
	if err != nil || rt == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not authenticated — use Authenticate button"}
	}

	if conn.ClientID == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "client_id (Azure App Registration ID) not configured"}
	}
	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	scopes := conn.Scopes
	if scopes == "" {
		scopes = tools.GraphDefaultScopes
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {conn.ClientID},
		"refresh_token": {rt},
		"scope":         {scopes},
	}
	testLog(conn.Name, "refreshing access token", "method", http.MethodPost, "url", "https://login.microsoftonline.com/common/oauth2/v2.0/token")
	tokenResp, err := httpClient.PostForm("https://login.microsoftonline.com/common/oauth2/v2.0/token", form)
	if err != nil {
		testLog(conn.Name, "token refresh failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: "Token refresh failed: " + err.Error()}
	}
	defer tokenResp.Body.Close()

	body, _ := io.ReadAll(tokenResp.Body)
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	json.Unmarshal(body, &tok)
	if tok.Error != "" || tok.AccessToken == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Token refresh failed — re-authenticate"}
	}

	testLog(conn.Name, "sending request", "method", http.MethodGet, "url", "https://graph.microsoft.com/v1.0/me")
	req, _ := http.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/me?$select=displayName,mail", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	meResp, err := httpClient.Do(req)
	if err != nil {
		testLog(conn.Name, "request failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: "Graph API unreachable: " + err.Error()}
	}
	defer meResp.Body.Close()

	meBody, _ := io.ReadAll(meResp.Body)
	var me struct {
		DisplayName string `json:"displayName"`
		Mail        string `json:"mail"`
	}
	json.Unmarshal(meBody, &me)

	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Authenticated: %s (%s)", me.DisplayName, me.Mail)}
}

func (a *App) testGoogleTagManager(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Service account JSON key not configured"}
	}

	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}

	gtm, err := tools.NewGoogleTagManager(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	testLog(conn.Name, "listing GTM accounts")
	account, err := gtm.Probe(ctx)
	if err != nil {
		testLog(conn.Name, "probe failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: "Connected: " + account}
}

func (a *App) testAsana(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Personal access token not configured"}
	}

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, "https://app.asana.com/api/1.0/users/me", map[string]string{"Authorization": "Bearer " + conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your personal access token", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Asana API (HTTP %d)", status)}
}

func (a *App) testGemini(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://generativelanguage.googleapis.com/v1beta"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, apiURL+"/models", map[string]string{"x-goog-api-key": conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusBadRequest {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Gemini API (HTTP %d)", status)}
}

func (a *App) testHyperbrowser(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}

	apiURL := conn.URL
	if apiURL == "" {
		apiURL = "https://api.hyperbrowser.ai"
	}
	apiURL = strings.TrimRight(apiURL, "/")

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	// /api/sessions lists active sessions — auth check without spending scrape credits.
	status, err := testGet(httpClient, conn.Name, apiURL+"/api/sessions", map[string]string{"x-api-key": conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Hyperbrowser API (HTTP %d)", status)}
}

func (a *App) testIMAP(conn config.Connection) testResponse {
	if conn.Host == "" || conn.User == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Host or user not configured"}
	}
	if conn.Password == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Password not configured"}
	}

	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}

	im, err := tools.NewIMAP(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}

	// Two servers to sign in to when the connection may send.
	timeout := 15 * time.Second
	if im.SendEnabled() {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	port := conn.Port
	if port == 0 {
		port = 993 // NewIMAP's default — log the port actually dialed
	}
	testLog(conn.Name, "connecting and logging in", "host", conn.Host, "port", port, "user", conn.User)
	if im.SendEnabled() {
		smtpPort := conn.SMTPPort
		if smtpPort == 0 {
			smtpPort = config.DefaultSMTPPort
		}
		testLog(conn.Name, "sending is enabled, also signing in to the SMTP server", "host", conn.SMTPHost, "port", smtpPort)
	}
	if err := im.Verify(ctx); err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("IMAP check failed: %v", err)}
	}

	if im.SendEnabled() {
		return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: IMAP and SMTP login verified (%s)", conn.User)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: IMAP login verified (%s)", conn.User)}
}

// testNylas resolves the grant and lists the folders the way the live tools
// do — same key, same region, same tunnel routing — so a key for the wrong
// region, an expired key or a revoked grant is reported here. In application
// mode it lists the grants and reports how many there are and their status.
func (a *App) testNylas(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	ny, err := tools.NewNylas(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch {
	case ny.ApplicationMode():
		testLog(conn.Name, "listing the application's grants", "url", config.NylasBaseURL(conn.Region))
	case conn.GrantID != "":
		testLog(conn.Name, "reading the grant", "grant", conn.GrantID, "url", config.NylasBaseURL(conn.Region))
	default:
		testLog(conn.Name, "looking up the grant of the mailbox", "user", conn.User, "url", config.NylasBaseURL(conn.Region))
	}
	info, err := ny.Verify(ctx)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Nylas check failed: %v", err)}
	}
	var msg string
	if info.Application {
		msg = nylasApplicationTestMessage(info)
	} else {
		msg = fmt.Sprintf("Connected: grant valid (%s, %s), %d folders", info.Email, info.Provider, info.Folders)
	}
	if ny.SendEnabled() {
		msg += " — sending enabled"
	}
	if conn.ReadOnly {
		msg += " — read-only"
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: msg}
}

// nylasApplicationTestMessage summarizes an application key's grants for the
// Test button: how many, how many valid, and the first few mailboxes.
func nylasApplicationTestMessage(info tools.NylasVerifyInfo) string {
	valid := 0
	var names []string
	for _, g := range info.Grants {
		if g.GrantStatus == "valid" {
			valid++
		}
		if len(names) < 5 {
			status := ""
			if g.GrantStatus != "valid" {
				status = ", " + g.GrantStatus
			}
			names = append(names, fmt.Sprintf("%s (%s%s)", g.Email, g.Provider, status))
		}
	}
	msg := fmt.Sprintf("Connected: application key, %d grants (%d valid)", len(info.Grants), valid)
	if len(names) > 0 {
		msg += ": " + strings.Join(names, ", ")
		if len(info.Grants) > len(names) {
			msg += fmt.Sprintf(", … %d more", len(info.Grants)-len(names))
		}
	}
	return msg
}

func (a *App) testGit(conn config.Connection) testResponse {
	if conn.Host == "" || conn.User == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Host or user not configured"}
	}
	// Git credentials are passive — no network call needed.
	// Just verify the token is stored in the secret store.
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Personal access token not configured in secret store"}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Configured: %s@%s (token stored)", conn.User, conn.Host)}
}

func (a *App) testMeilisearch(conn config.Connection) testResponse {
	scheme := "http"
	if conn.Secure {
		scheme = "https"
	}
	baseURL := fmt.Sprintf("%s://%s:%d", scheme, conn.Host, conn.Port)

	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}

	// Search the configured index with an empty query — the same endpoint the
	// live tools use, so reachability, API key AND index are all verified
	// (the previous /health check answered without authentication).
	searchURL := fmt.Sprintf("%s/indexes/%s/search", baseURL, conn.Database)
	req, err := http.NewRequest(http.MethodPost, searchURL, strings.NewReader(`{"q":"","limit":1}`))
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Invalid URL: %v", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	if conn.Token != "" {
		req.Header.Set("Authorization", "Bearer "+conn.Token)
	}

	testLog(conn.Name, "sending request", "method", http.MethodPost, "url", redactURL(searchURL))
	resp, err := httpClient.Do(req)
	if err != nil {
		testLog(conn.Name, "request failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	resp.Body.Close()
	testLog(conn.Name, "response received", "status", resp.StatusCode)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusNotFound {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Index %q not found (HTTP 404)", conn.Database)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: Meilisearch index %q (HTTP %d)", conn.Database, resp.StatusCode)}
}

func (a *App) testYouTrackAgile(conn config.Connection) testResponse {
	if conn.URL == "" || conn.Token == "" || conn.Database == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured (URL, token, or board ID missing)"}
	}

	baseURL := strings.TrimRight(conn.URL, "/")
	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	status, err := testGet(httpClient, conn.Name, baseURL+"/api/agiles/"+conn.Database+"?fields=id,name", map[string]string{"Authorization": "Bearer " + conn.Token})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}

	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your permanent token", status)}
	}
	if status == http.StatusNotFound {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Board %q not found (HTTP 404) — check the board ID", conn.Database)}
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected: YouTrack Agile board %s (HTTP %d)", conn.Database, status)}
}

// testSupabase reads the project the way every tool does — same token, same
// host, same tunnel routing — so a token without access to the project, a
// wrong ref or a paused project is reported here.
func (a *App) testSupabase(conn config.Connection) testResponse {
	if conn.Token == "" || conn.ProjectRef == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured (project ref or access token missing)"}
	}
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	sb, err := tools.NewSupabase(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	testLog(conn.Name, "sending request", "method", http.MethodGet, "path", "/v1/projects/"+conn.ProjectRef)
	p, err := sb.Verify(ctx)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Supabase check failed: %v", err)}
	}
	msg := fmt.Sprintf("Connected: project %s (%s, %s, %s)", p.Name, p.Ref, p.Region, p.Status)
	if conn.ReadOnly {
		msg += " — read-only"
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: msg}
}

// testHetznerCloud reads the project the way the tools do — one page of
// servers and one of zones — so a wrong or revoked token is reported here
// with the API's message; a valid token of another project answers with that
// project's counts, which is how the projects are told apart.
func (a *App) testHetznerCloud(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API token not configured"}
	}
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	hc, err := tools.NewHetznerCloud(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	testLog(conn.Name, "listing servers and zones", "url", redactURL(conn.URL))
	info, err := hc.Verify(ctx)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Hetzner Cloud check failed: %v", err)}
	}
	msg := fmt.Sprintf("Connected: project with %d servers and %d DNS zones", info.Servers, info.Zones)
	switch {
	case conn.ReadOnly:
		msg += " — read-only"
	case conn.AllowLifecycle:
		msg += " — lifecycle operations allowed"
	default:
		msg += " — writes without lifecycle operations"
	}
	if len(conn.ProtectedResources) > 0 {
		msg += fmt.Sprintf(", %d protected", len(conn.ProtectedResources))
	}
	if info.RateLimit > 0 {
		msg += fmt.Sprintf(" (%d of %d requests left this hour)", info.RateRemaining, info.RateLimit)
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: msg}
}

// testBunq signs in the way the tools do — key, installation and device on
// first use, then a session — and lists the accounts, so a key bound to
// another IP, a revoked key or a context from the wrong host is reported
// here.
func (a *App) testBunq(conn config.Connection) testResponse {
	if conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "API key not configured"}
	}
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	bq, err := tools.NewBunq(conn, dialer)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	testLog(conn.Name, "signing in and listing the accounts", "url", redactURL(conn.URL))
	info, err := bq.Verify(ctx)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("bunq check failed: %v", err)}
	}
	msg := fmt.Sprintf("Connected: %s (%s %d), %d accounts (%d active)", info.DisplayName, info.UserType, info.UserID, info.Accounts, info.Active)
	if !info.Expires.IsZero() {
		msg += fmt.Sprintf(", session until %s", info.Expires.Local().Format("2006-01-02 15:04"))
	}
	if info.Sandbox {
		msg += " — sandbox"
	}
	if conn.ReadOnly {
		msg += " — read-only"
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: msg}
}

func (a *App) testYouTrackREST(conn config.Connection) testResponse {
	if conn.URL == "" || conn.Token == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured (URL or token missing)"}
	}
	baseURL, _, err := tools.YouTrackBaseURL(conn.URL)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	httpClient, ok := a.testHTTPClient(conn, 10*time.Second)
	if !ok {
		return tunnelUnavailable(conn)
	}
	url := baseURL + "/api/users/me?fields=login,fullName,profiles(general(timezone(id)))"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("invalid URL: %v", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+conn.Token)
	testLog(conn.Name, "sending request", "method", http.MethodGet, "url", redactURL(url))
	resp, err := httpClient.Do(req)
	if err != nil {
		testLog(conn.Name, "request failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	defer resp.Body.Close()
	testLog(conn.Name, "response received", "status", resp.StatusCode)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Authentication failed (HTTP %d) — check your permanent token", resp.StatusCode)}
	case resp.StatusCode == http.StatusNotFound:
		return testResponse{Connection: conn.Name, Connected: false, Message: "HTTP 404 — the base URL should point at YouTrack itself (e.g. https://instance.youtrack.cloud or https://host/youtrack), without /api"}
	case resp.StatusCode != http.StatusOK:
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Unexpected HTTP %d", resp.StatusCode)}
	}
	var me struct {
		Login    string `json:"login"`
		Profiles struct {
			General struct {
				Timezone struct {
					ID string `json:"id"`
				} `json:"timezone"`
			} `json:"general"`
		} `json:"profiles"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&me); err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Unexpected response (not the YouTrack API?): %v", err)}
	}
	msg := fmt.Sprintf("Connected as %s", me.Login)
	if tz := me.Profiles.General.Timezone.ID; tz != "" {
		msg += " (time zone " + tz + ")"
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: msg}
}

// testSSH connects the way the live tools do — same key source, same host
// key policy, same tunnel routing — and reports the server's version string.
// No command is run: a restricted account that may only run a few programs
// still gets a truthful "connected".
func (a *App) testSSH(conn config.Connection) testResponse {
	if conn.Host == "" || conn.User == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured (host or user missing)"}
	}
	var dialer sshclient.Dialer
	if conn.Tunnel != "" {
		t := a.tm.Get(conn.Tunnel)
		if t == nil {
			return tunnelUnavailable(conn)
		}
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
		dialer = t
	}
	client, err := sshclient.New(sshclient.Config{
		Name: conn.Name, Host: conn.Host, Port: conn.Port, User: conn.User,
		Key: sshclient.KeySource{
			Auth: conn.Auth, PrivateKey: conn.PrivateKey, Passphrase: conn.Passphrase,
			KeyFile: config.ExpandHome(conn.KeyFile), SecretName: conn.Name + "-private-key",
		},
		HostKey: sshclient.HostKeyPolicy{Pinned: conn.HostKey, KnownHosts: sshclient.DefaultKnownHostsFiles(config.Dir())},
		Dialer:  dialer,
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sshConn, err := client.Get(ctx)
	if err != nil {
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	policy := "any command"
	if conn.ReadOnly {
		policy = "read-only"
	}
	return testResponse{Connection: conn.Name, Connected: true, Message: fmt.Sprintf("Connected to %s (%s; %s; %s; %s)",
		client.Target(), string(sshConn.ServerVersion()), client.AuthDescription(), client.HostKeyDescription(), policy)}
}

// testTokenProxy tests a non-OAuth proxy connection by connecting exactly like
// the live mount does: newProxyTokenMount + proxy.Probe give it the same tunnel
// routing, auth scheme (bearer/custom-header/basic) and transport construction.
// Anything hand-rolled here drifts from the mount path and produces false
// negatives — a tunneled Basic connection used to be tested against its
// internal IP with a hardcoded Bearer header.
func (a *App) testTokenProxy(conn config.Connection) testResponse {
	if conn.URL == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not configured (URL missing)"}
	}

	mount, err := newProxyTokenMount(conn, conn.Token, a.tm)
	if err != nil {
		testLog(conn.Name, "not probing", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: err.Error()}
	}
	if conn.Tunnel != "" {
		testLog(conn.Name, "routing through tunnel", "tunnel", conn.Tunnel)
	}

	switch {
	case conn.Token == "":
		testLog(conn.Name, "probing MCP server", "url", redactURL(conn.URL), "auth", "none")
	case conn.TokenScheme == config.TokenSchemeBasic:
		testLog(conn.Name, "probing MCP server", "url", redactURL(conn.URL), "auth", "basic", "basic_suffix", conn.BasicSuffix)
	case conn.TokenHeader != "":
		testLog(conn.Name, "probing MCP server", "url", redactURL(conn.URL), "auth", "header", "header", conn.TokenHeader)
	default:
		testLog(conn.Name, "probing MCP server", "url", redactURL(conn.URL), "auth", "bearer")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := proxy.Probe(ctx, mount)
	if err != nil {
		testLog(conn.Name, "probe failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	return probeResponse(conn.Name, res)
}

func (a *App) testOAuthProxy(conn config.Connection) testResponse {
	if conn.URL == "" {
		return testResponse{Connection: conn.Name, Connected: false, Message: "URL not configured"}
	}

	tokenStore := config.NewKeychainTokenStore(conn.Name)
	if !tokenStore.HasToken() {
		return testResponse{Connection: conn.Name, Connected: false, Message: "Not authorized — click Authorize to connect"}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	testLog(conn.Name, "probing MCP server", "url", redactURL(conn.URL), "auth", "oauth")
	res, err := proxy.Probe(ctx, a.oauthMount(conn, tokenStore))
	if err != nil {
		testLog(conn.Name, "probe failed", logging.Err(err))
		return testResponse{Connection: conn.Name, Connected: false, Message: fmt.Sprintf("Connection failed: %v", err)}
	}
	return probeResponse(conn.Name, res)
}

// probeResponse maps a successful probe onto the test-button result.
func probeResponse(name string, res proxy.ProbeResult) testResponse {
	if res.ToolsErr != nil {
		return testResponse{Connection: name, Connected: true, Message: fmt.Sprintf("Connected (%s) — could not list tools: %v", res.ServerName, res.ToolsErr)}
	}
	return testResponse{Connection: name, Connected: true, Message: fmt.Sprintf("Connected: %s (%d tools)", res.ServerName, res.ToolCount)}
}

package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/sshclient"
)

// logger is the logger of the configuration: the config file, the config
// directory and the instance identity. The secret stores log as "secrets"
// (secretsLog in secrets.go).
var logger = logging.For("config")

// legacyProvisioningHeader matches a standalone `[provisioning]` header on its
// own line (with optional surrounding whitespace). Used to migrate the old
// single-endpoint schema to the new array-of-tables form.
var legacyProvisioningHeader = regexp.MustCompile(`(?m)^(\s*)\[provisioning\]\s*$`)

// arrayProvisioningHeader matches a standalone `[[provisioning]]` header. Used
// as a guard: if the file already uses the new array form anywhere, we leave
// it alone to avoid mixing both schemas.
var arrayProvisioningHeader = regexp.MustCompile(`(?m)^\s*\[\[provisioning\]\]\s*$`)

// migrateLegacyProvisioningHeader rewrites `[provisioning]` (singular table)
// to `[[provisioning]]` (array of tables) in-place. Leaves files that already
// use the array form untouched. Operates only on header lines — string
// occurrences inside values or comments are not affected because table
// headers must be on their own line.
func migrateLegacyProvisioningHeader(content []byte) []byte {
	// Skip migration if the file already uses `[[provisioning]]` anywhere —
	// mixed formats would be ambiguous.
	if arrayProvisioningHeader.Match(content) {
		return content
	}
	return legacyProvisioningHeader.ReplaceAll(content, []byte("${1}[[provisioning]]"))
}

const (
	ServiceName    = "mux"
	DefaultPort    = 7700
	ConfigFileName = "config.toml"
)

// Dir returns the mux configuration directory.
// Windows: %USERPROFILE%\.mux
// Otherwise: $XDG_CONFIG_HOME/mux if set, ~/.config/mux as fallback.
//
// As a transitional aid for installations created before the XDG layout: when
// the preferred path does not yet exist but the legacy ~/.mux directory does,
// Dir returns the legacy path. Callers should invoke MigrateLegacyDir once at
// startup so the directory is moved on first run after the upgrade; until
// that succeeds, mux keeps reading and writing the legacy location.
func Dir() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "windows" {
		return filepath.Join(home, ".mux")
	}
	preferred := preferredDir(home)
	if _, err := os.Stat(preferred); err == nil {
		return preferred
	}
	legacy := filepath.Join(home, ".mux")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return preferred
}

// preferredDir returns the XDG-compliant config directory, preferring an
// explicit XDG_CONFIG_HOME over the default ~/.config layout.
func preferredDir(home string) string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, ServiceName)
	}
	return filepath.Join(home, ".config", ServiceName)
}

// LogDir returns the directory mux writes its log file to.
// Windows: <Dir()>\logs
// Otherwise: $XDG_STATE_HOME/mux if set to an absolute path, ~/.local/state/mux
// as fallback. Logs are state, not configuration, so they stay out of Dir().
func LogDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(Dir(), "logs")
	}
	return xdgStateDir()
}

// MigrateLegacyDir performs a one-time migration of ~/.mux to the preferred
// XDG path. It is safe to call on every startup — the function is a no-op
// when there is nothing to migrate, when both paths already exist, or on
// Windows. Failures are logged but not fatal: Dir falls back to the legacy
// path so mux continues to find the user's data.
func MigrateLegacyDir() {
	if runtime.GOOS == "windows" {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	legacy := filepath.Join(home, ".mux")
	if _, err := os.Stat(legacy); err != nil {
		return
	}
	preferred := preferredDir(home)
	if _, err := os.Stat(preferred); err == nil {
		logger.Warn("both the legacy and the preferred config directory exist, using the preferred one, please reconcile and remove the legacy directory",
			"path", preferred, "legacy_path", legacy)
		return
	}
	if err := os.MkdirAll(filepath.Dir(preferred), 0o700); err != nil {
		logger.Warn("could not prepare the config directory, continuing to read from the legacy path",
			"path", filepath.Dir(preferred), "legacy_path", legacy, logging.Err(err))
		return
	}
	if err := os.Rename(legacy, preferred); err != nil {
		logger.Warn("could not migrate the config directory, continuing to read from the legacy path, please move it manually",
			"path", preferred, "legacy_path", legacy, logging.Err(err))
		return
	}
	logger.Info("config directory migrated", "path", preferred, "legacy_path", legacy)
}

// --- Core types ---

// Connection represents a database or proxy backend.
type Connection struct {
	Name         string `toml:"name" json:"name"`
	Type         string `toml:"type" json:"type"` // see Type* constants in identifiers.go
	Host         string `toml:"host,omitempty" json:"host,omitempty"`
	Port         int    `toml:"port,omitzero" json:"port,omitempty"`
	User         string `toml:"user,omitempty" json:"user,omitempty"`
	Password     string `toml:"-" json:"password,omitempty"`
	Database     string `toml:"database,omitempty" json:"database,omitempty"`
	ReadOnly     bool   `toml:"read_only,omitempty" json:"readOnly,omitempty"`
	Secure       bool   `toml:"secure,omitempty" json:"secure,omitempty"`
	URL          string `toml:"url,omitempty" json:"url,omitempty"`
	Token        string `toml:"-" json:"token,omitempty"`
	OAuth        bool   `toml:"oauth,omitempty" json:"oauth,omitempty"`        // proxy: use OAuth instead of bearer token
	ClientID     string `toml:"client_id,omitempty" json:"clientId,omitempty"` // OAuth client ID (microsoft-graph: Azure App Registration ID)
	Scopes       string `toml:"scopes,omitempty" json:"scopes,omitempty"`
	Instructions string `toml:"instructions,omitempty" json:"instructions,omitempty"`
	TokenHeader  string `toml:"token_header,omitempty" json:"tokenHeader,omitempty"`  // custom header name for token (default: "Authorization: Bearer {token}")
	TokenScheme  string `toml:"token_scheme,omitempty" json:"tokenScheme,omitempty"`  // see TokenScheme* constants in token_auth.go (default: bearer)
	BasicSuffix  string `toml:"basic_suffix,omitempty" json:"basicSuffix,omitempty"`  // non-secret constant placed after the token in Basic auth (token:suffix) when token_scheme=basic; a public constant, not a secret (e.g. Graylog "token", GitHub "x-oauth-basic")
	Tunnel       string `toml:"tunnel,omitempty" json:"tunnel,omitempty"`             // name of a defined tunnel
	MonthlyLimit int    `toml:"monthly_limit,omitzero" json:"monthlyLimit,omitempty"` // optional request limit per month
	Source       string `toml:"-" json:"source,omitempty"`                            // see Source* constants in identifiers.go

	// Headers are extra HTTP headers sent with every request (http and proxy
	// types), e.g. API version headers like "Notion-Version: 2022-06-28". The
	// vault-managed token header always wins over an entry of the same name.
	Headers map[string]string `toml:"headers,omitempty" json:"headers,omitempty"`

	// InsecureSkipVerify (http type) accepts any TLS certificate, for an
	// internal host whose certificate this machine cannot verify. Whoever
	// can answer in that host's place then receives the token.
	InsecureSkipVerify bool `toml:"insecure_skip_verify,omitempty" json:"insecureSkipVerify,omitempty"`

	// ProtectedFields and SetOnceFields are write guards for connection types
	// that edit issue fields (youtrack-rest). Entries read "Project:Field" or
	// just "Field" (every project). A protected field is never written through
	// this connection; a set-once field is written only while it is still
	// empty. Enforced in code so the rule holds for every client and agent,
	// not only for the ones that read the connection's instructions.
	ProtectedFields []string `toml:"protected_fields,omitempty" json:"protectedFields,omitempty"`
	SetOnceFields   []string `toml:"set_once_fields,omitempty" json:"setOnceFields,omitempty"`

	// IMAP connection type (TypeIMAP): sending over SMTP. SMTPHost and
	// SMTPPort name the submission server (port 465 is implicit TLS, any
	// other port must offer STARTTLS); it signs in with the IMAP user and
	// password. AllowSend is the explicit decision that agents may send
	// through this connection — a configured SMTPHost alone registers no
	// send tool. SMTPSavesSent marks providers that file mail submitted over
	// SMTP in the Sent folder themselves (Gmail does); mux then skips its own
	// copy. FromName is the display name in the From header of drafts and
	// sent mail.
	SMTPHost      string `toml:"smtp_host,omitempty" json:"smtpHost,omitempty"`
	SMTPPort      int    `toml:"smtp_port,omitzero" json:"smtpPort,omitempty"`
	AllowSend     bool   `toml:"allow_send,omitempty" json:"allowSend,omitempty"`
	SMTPSavesSent bool   `toml:"smtp_saves_sent,omitempty" json:"smtpSavesSent,omitempty"`
	FromName      string `toml:"from_name,omitempty" json:"fromName,omitempty"`

	// Supabase connection type (TypeSupabase): one project behind the
	// Supabase Management API. ProjectRef is the project's reference (the
	// 20-letter id in the dashboard URL); URL is the API host and defaults to
	// https://api.supabase.com. The access token is Token / {name}-token.
	ProjectRef string `toml:"project_ref,omitempty" json:"projectRef,omitempty"`

	// Nylas connection type (TypeNylas): mailboxes behind the Nylas API.
	// Region selects the API host ("us", the default, or "eu" — the region
	// of the Nylas application that owns the grants). GrantID names the
	// connected mailbox; when it is empty and User carries the mailbox
	// address, mux looks the grant up by it. User is also the account's own
	// address for the reply logic; left empty, it is read from the grant.
	// With both empty the connection is in application mode: the key serves
	// every grant of the application and the mail tools take the mailbox as
	// an argument. AllowSend and FromName are shared with the imap type;
	// ReadOnly keeps the reading tools only.
	Region  string `toml:"region,omitempty" json:"region,omitempty"`
	GrantID string `toml:"grant_id,omitempty" json:"grantId,omitempty"`

	// Hetzner Cloud connection type (TypeHetznerCloud): one project behind
	// the Cloud API, the token is Token / {name}-token, URL defaults to
	// https://api.hetzner.cloud. AllowLifecycle admits the operations that
	// cost money or destroy data or availability — creating billed resources,
	// every delete, resize, change of type, rebuild, hard power cut, backups
	// and snapshots, zone import; without it a writable connection changes
	// labels, names, DNS records, firewall rules, attachments and the like.
	// ProtectedResources lists resources ("name", "kind:name", patterns with
	// *) the connection never changes, acts on or deletes, whatever the other
	// switches say. Both enforced in code, like the field guards above.
	AllowLifecycle     bool     `toml:"allow_lifecycle,omitempty" json:"allowLifecycle,omitempty"`
	ProtectedResources []string `toml:"protected_resources,omitempty" json:"protectedResources,omitempty"`

	// SSH connection type (TypeSSH). Auth selects the key source: "key"
	// (default — the secret {name}-private-key or key_file) or "agent" (the
	// user's ssh-agent, no key in mux). HostKey pins the server's public key;
	// without it the known_hosts files decide. AllowCommands and DenyCommands
	// are command patterns ("systemctl status", "journalctl --vacuum*"); a
	// read-only connection without AllowCommands runs the built-in list of
	// reading commands. Enforced in code, like the field guards above.
	Auth          string   `toml:"auth,omitempty" json:"auth,omitempty"`
	KeyFile       string   `toml:"key_file,omitempty" json:"keyFile,omitempty"`
	HostKey       string   `toml:"host_key,omitempty" json:"hostKey,omitempty"`
	AllowCommands []string `toml:"allow_commands,omitempty" json:"allowCommands,omitempty"`
	DenyCommands  []string `toml:"deny_commands,omitempty" json:"denyCommands,omitempty"`
	// PrivateKey (PEM, may be encrypted) and Passphrase come from the secret
	// store ({name}-private-key, {name}-private-key-passphrase) or inbound
	// from provisioning; never serialized. The bunq type keeps the RSA key
	// it signs requests with under the same secret (generated on first use).
	PrivateKey string `toml:"-" json:"-"`
	Passphrase string `toml:"-" json:"-"`
}

// Enabled reports whether the connection has enough config to attempt a connection.
func (c *Connection) Enabled() bool {
	switch {
	case c.Type == TypeHTTP && c.TokenScheme == TokenSchemeGoogleServiceAccount:
		// Unlike a plain API token, the key is not optional here.
		return c.URL != "" && c.Token != ""
	case IsProxyType(c.Type), c.Type == TypeHTTP:
		return c.URL != ""
	case c.Type == TypeMicrosoftGraph:
		// Azure App Registration (Client ID) must be configured — there is no
		// longer a built-in default. Auth is interactive via MCP tools.
		return c.ClientID != ""
	case c.Type == TypeFirecrawl, c.Type == TypeBrave, c.Type == TypeGoogleTagManager,
		c.Type == TypeOpenAI, c.Type == TypeElevenLabs, c.Type == TypeRecraft, c.Type == TypeIdeogram,
		c.Type == TypeAsana, c.Type == TypeGemini, c.Type == TypeFalAI, c.Type == TypeHyperbrowser:
		return c.Token != ""
	case c.Type == TypeYouTrackAgile:
		return c.URL != "" && c.Token != "" && c.Database != ""
	case c.Type == TypeYouTrackREST:
		return c.URL != "" && c.Token != ""
	case c.Type == TypeMeilisearch:
		return c.Host != "" && c.Database != ""
	case c.Type == TypeIMAP:
		return c.Host != "" && c.User != "" && c.Password != ""
	case c.Type == TypeNylas:
		// The key alone is enough: a mailbox is addressed by grant_id, by
		// the address in user, or — both empty — per call, because the key
		// serves every grant of the application.
		return c.Token != ""
	case c.Type == TypeGit:
		// Token is fetched from vault at request time, not at startup.
		// Only require host and user for the connection to be considered enabled.
		return c.Host != "" && c.User != ""
	case c.Type == TypeSupabase:
		// The URL has a default; the token and the project are what a
		// connection needs.
		return c.Token != "" && c.ProjectRef != ""
	case c.Type == TypeBunq:
		// The URL has a default; the API key is what a connection needs. The
		// RSA key and the API context are created on first use.
		return c.Token != ""
	case c.Type == TypeHetznerCloud:
		// The URL has a default; the project token is what a connection needs.
		return c.Token != ""
	case c.Type == TypeSSH:
		// With auth = "agent" the key lives in the user's ssh-agent, so no
		// stored key is needed for the connection to count as configured.
		return c.Host != "" && c.User != "" && (c.Auth == sshclient.AuthAgent || c.PrivateKey != "" || c.KeyFile != "")
	default:
		return c.Host != "" && c.User != ""
	}
}

// IsProxyType reports whether a connection type proxies an upstream MCP server.
func IsProxyType(typ string) bool {
	switch typ {
	case TypeProxy, TypeYouTrack, TypeSentry, TypeNetdata, TypeNotion, TypeAsanaMCP, TypeGoogleWorkspace, TypeHiggsfield:
		return true
	}
	return false
}

// TunnelConfig represents a WireGuard or SSH tunnel definition.
type TunnelConfig struct {
	Name string `toml:"name" json:"name"`
	Type string `toml:"type,omitempty" json:"type,omitempty"` // see TunnelType* constants in identifiers.go (default: wireguard)

	// WireGuard fields
	PeerPublicKey string `toml:"peer_public_key,omitempty" json:"peerPublicKey,omitempty"`
	PeerEndpoint  string `toml:"peer_endpoint,omitempty" json:"peerEndpoint,omitempty"`
	AllowedIPs    string `toml:"allowed_ips,omitempty" json:"allowedIPs,omitempty"`
	TunnelAddress string `toml:"tunnel_address,omitempty" json:"tunnelAddress,omitempty"`
	DNS           string `toml:"dns,omitempty" json:"dns,omitempty"`
	PresharedKey  string `toml:"-" json:"-"` // never serialize
	MTU           int    `toml:"mtu,omitzero" json:"mtu,omitempty"`
	KeepAlive     int    `toml:"keepalive,omitzero" json:"keepalive,omitempty"`

	// SSH fields
	Host            string `toml:"host,omitempty" json:"host,omitempty"`
	Port            int    `toml:"port,omitzero" json:"port,omitempty"`
	User            string `toml:"user,omitempty" json:"user,omitempty"`
	Auth            string `toml:"auth,omitempty" json:"auth,omitempty"`                         // "key" (default: stored key or key_file) or "agent" (user's ssh-agent)
	KeyFile         string `toml:"key_file,omitempty" json:"keyFile,omitempty"`                  // path to SSH private key file
	InsecureHostKey bool   `toml:"insecure_host_key,omitempty" json:"insecureHostKey,omitempty"` // skip host key verification (default: false)

	// Shared
	PrivateKey string `toml:"-" json:"-"`                // WG: base64 key; SSH: PEM key content (may be encrypted) — never serialize
	Passphrase string `toml:"-" json:"-"`                // SSH: decrypts an encrypted PrivateKey (secret tunnel-{name}-private-key-passphrase) — never serialize
	Source     string `toml:"-" json:"source,omitempty"` // see Source* constants in identifiers.go
}

// IsSSH reports whether the tunnel is an SSH tunnel.
func (t *TunnelConfig) IsSSH() bool {
	return t.Type == TunnelTypeSSH
}

// Enabled reports whether the tunnel has enough config to be started.
func (t *TunnelConfig) Enabled() bool {
	if t.IsSSH() {
		return t.Host != "" && t.User != "" && (t.Auth == sshclient.AuthAgent || t.PrivateKey != "" || t.KeyFile != "")
	}
	// WireGuard
	return t.PrivateKey != "" && t.PeerPublicKey != "" && t.PeerEndpoint != ""
}

// ProvisioningConfig holds a single remote provisioning endpoint.
// Multiple endpoints can be configured as `[[provisioning]]` blocks in config.toml;
// Name is required when more than one endpoint is configured so tokens and
// provisioned entries can be attributed back to their source.
type ProvisioningConfig struct {
	Name     string `toml:"name,omitempty" json:"name,omitempty"`
	Endpoint string `toml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Token    string `toml:"-" json:"-"`
}

// Enabled reports whether this endpoint is ready to fetch (endpoint + token present).
func (p ProvisioningConfig) Enabled() bool {
	return p.Endpoint != "" && p.Token != ""
}

// SecretKey returns the keychain key under which this endpoint's token is stored.
// Endpoints without a Name fall back to the legacy "provisioning-token" key for
// backward compatibility with single-endpoint configs.
func (p ProvisioningConfig) SecretKey() string {
	if p.Name == "" {
		return "provisioning-token"
	}
	return "provisioning-" + p.Name + "-token"
}

// StdioProxy modes — see ServerConfig.StdioProxy.
const (
	StdioProxyAuto   = "auto"   // bridge when an instance is already serving, else run standalone
	StdioProxyAlways = "always" // require an already-serving instance; fail if there is none
	StdioProxyNever  = "never"  // always run standalone, even alongside a serving instance
)

type ServerConfig struct {
	Port int    `toml:"port"`
	Mode string `toml:"mode,omitempty" json:"mode,omitempty"` // "desktop", "headless", or "" (auto-detect)
	// StdioProxy controls what a stdio invocation does when another instance is
	// already serving MCP on Port: "auto" (default) bridges to it, "never" runs
	// a full standalone instance anyway, "always" refuses to start without one.
	StdioProxy string `toml:"stdio_proxy,omitempty" json:"stdioProxy,omitempty"`
	TLSCert    string `toml:"tls_cert,omitempty" json:"tlsCert,omitempty"` // path to TLS certificate
	TLSKey     string `toml:"tls_key,omitempty" json:"tlsKey,omitempty"`   // path to TLS private key
	TLSPort    int    `toml:"tls_port,omitzero" json:"tlsPort,omitempty"`  // HTTPS port for WebAuthn/Vault (default: port + 1)
}

// EffectiveTLSPort returns the configured TLS port, defaulting to Port + 1.
func (s ServerConfig) EffectiveTLSPort() int {
	if s.TLSPort != 0 {
		return s.TLSPort
	}
	return s.Port + 1
}

// EffectiveStdioProxy returns the configured stdio proxy mode, defaulting to
// StdioProxyAuto. An unrecognized value falls back to the default rather than
// failing startup — a typo in this field should not cost the user their tools.
func (s ServerConfig) EffectiveStdioProxy() string {
	switch strings.ToLower(strings.TrimSpace(s.StdioProxy)) {
	case StdioProxyNever:
		return StdioProxyNever
	case StdioProxyAlways:
		return StdioProxyAlways
	default:
		return StdioProxyAuto
	}
}

// MCPEndpoint returns the local MCP URL this instance serves on.
func (s ServerConfig) MCPEndpoint() string {
	return fmt.Sprintf("http://127.0.0.1:%d/mcp", s.Port)
}

// VaultConfig holds settings for the encrypted secret vault.
type VaultConfig struct {
	Enabled           bool     `toml:"enabled,omitempty" json:"enabled,omitempty"`
	Exclusive         bool     `toml:"exclusive,omitempty" json:"exclusive,omitempty"`                  // when true, vault-stored secrets skip legacy keyring/file
	InactivityTimeout string   `toml:"inactivity_timeout,omitempty" json:"inactivityTimeout,omitempty"` // e.g. "30m"
	WebAuthnRPID      string   `toml:"webauthn_rp_id,omitempty" json:"webauthnRpId,omitempty"`          // e.g. "mux.local"
	WebAuthnOrigins   []string `toml:"webauthn_origins,omitempty" json:"webauthnOrigins,omitempty"`     // e.g. ["https://mux.local:7700"]
	BaseURL           string   `toml:"base_url,omitempty" json:"baseUrl,omitempty"`                     // public URL for approval links, e.g. "https://mux.example.com:7701"
}

// Config is the application configuration.
type Config struct {
	Server       ServerConfig         `toml:"server"`
	Provisioning []ProvisioningConfig `toml:"provisioning,omitempty"`
	Vault        VaultConfig          `toml:"vault,omitempty"`
	Tunnels      []TunnelConfig       `toml:"tunnels,omitempty"`
	Blobs        BlobsConfig          `toml:"blobs,omitempty"`
	Log          *LogConfig           `toml:"log,omitempty"`
	Activity     ActivityConfig       `toml:"activity,omitempty"`
	Telemetry    TelemetryConfig      `toml:"telemetry,omitempty"`
	Connections  []Connection         `toml:"connections,omitempty"`

	// Runtime fields (not persisted). Provisioned entries are tracked by
	// the name of the endpoint that delivered them so a sync of a single
	// endpoint only replaces its own entries.
	provisionedByEndpoint map[string]provisionedEntries
	path                  string
}

type provisionedEntries struct {
	Tunnels     []TunnelConfig
	Connections []Connection
}

// ProvisionedTunnels returns all tunnels delivered across all provisioning endpoints.
func (cfg *Config) ProvisionedTunnels() []TunnelConfig {
	var all []TunnelConfig
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		all = append(all, entries.Tunnels...)
	}
	return all
}

// ProvisionedConnections returns all connections delivered across all provisioning endpoints.
func (cfg *Config) ProvisionedConnections() []Connection {
	var all []Connection
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		all = append(all, entries.Connections...)
	}
	return all
}

// AllTunnels returns local + provisioned tunnels. On name collision, provisioned wins.
func (cfg *Config) AllTunnels() []TunnelConfig {
	provisioned := cfg.ProvisionedTunnels()
	if len(provisioned) == 0 {
		return cfg.Tunnels
	}
	seen := make(map[string]bool)
	var all []TunnelConfig
	for _, t := range provisioned {
		seen[t.Name] = true
		all = append(all, t)
	}
	for _, t := range cfg.Tunnels {
		if !seen[t.Name] {
			all = append(all, t)
		}
	}
	return all
}

// AllConnections returns local + provisioned connections.
func (cfg *Config) AllConnections() []Connection {
	provisioned := cfg.ProvisionedConnections()
	if len(provisioned) == 0 {
		return cfg.Connections
	}
	var all []Connection
	all = append(all, provisioned...)
	all = append(all, cfg.Connections...)
	return all
}

// SetProvisioned stores provisioned tunnels and connections for a single endpoint
// (identified by endpointName — matches ProvisioningConfig.Name). A call only replaces
// the entries that came from that endpoint; others remain untouched.
// HTTP connections without a token inherit the endpoint's bearer token when their URL
// points to the same host as the endpoint (same API, same credentials).
func (cfg *Config) SetProvisioned(endpointName string, tunnels []TunnelConfig, connections []Connection) {
	endpoint := cfg.FindProvisioning(endpointName)
	if endpoint == nil {
		// Writing into a bucket whose endpoint isn't configured means the
		// entries would be invisible to every aggregator (which iterates
		// cfg.Provisioning). Log a warning — callers should not hit this path.
		logger.Warn("provisioned entries stored for an unknown endpoint, they are tracked but invisible until that endpoint is added to the config",
			"endpoint", endpointName)
	}
	var provHost, provToken string
	if endpoint != nil {
		provHost = hostFromURL(endpoint.Endpoint)
		provToken = endpoint.Token
	}

	for i := range connections {
		if connections[i].Source == "" {
			connections[i].Source = SourceProvisioning
		}
		// Provisioned http connections without their own token reuse this endpoint's
		// bearer token if they point to the same host as the endpoint URL.
		if connections[i].Type == TypeHTTP && connections[i].Token == "" && provToken != "" {
			if provHost != "" && hostFromURL(connections[i].URL) == provHost {
				connections[i].Token = provToken
			}
		}
		// Supplement with locally stored secrets from keychain/file.
		// Only fills in gaps — if the provisioning server provides a secret, it wins.
		if connections[i].Password == "" {
			if v, err := getSecret(connections[i].Name + "-password"); err == nil {
				connections[i].Password = v
			}
		}
		if connections[i].Token == "" {
			if v, err := getSecret(connections[i].Name + "-token"); err == nil {
				connections[i].Token = v
			}
		}
		// An ssh connection provisioned without key material is the common
		// shape: the server knows host, user and host key, the key stays with
		// the user. Without this lookup such a connection never counts as
		// enabled and silently registers nothing.
		if connections[i].Type == TypeSSH || connections[i].Type == TypeBunq {
			if connections[i].PrivateKey == "" {
				if v, err := getSecret(connections[i].Name + "-private-key"); err == nil {
					connections[i].PrivateKey = v
				}
			}
			if connections[i].Passphrase == "" {
				if v, err := getSecret(connections[i].Name + "-private-key-passphrase"); err == nil {
					connections[i].Passphrase = v
				}
			}
		}
		ApplyConnectionDefaults(&connections[i])
	}
	for i := range tunnels {
		if tunnels[i].Source == "" {
			tunnels[i].Source = SourceProvisioning
		}
		if tunnels[i].IsSSH() {
			if tunnels[i].Port == 0 {
				tunnels[i].Port = 22
			}
			// Host key verification is not something a provisioning server
			// switches off for its clients: the flag stays a local decision.
			if tunnels[i].InsecureHostKey {
				logger.Warn("provisioned tunnel asks for insecure_host_key, ignored, host keys are verified against known_hosts",
					"tunnel", tunnels[i].Name)
				tunnels[i].InsecureHostKey = false
			}
		} else {
			if tunnels[i].MTU == 0 {
				tunnels[i].MTU = 1420
			}
			if tunnels[i].KeepAlive == 0 {
				tunnels[i].KeepAlive = 25
			}
		}
		// Supplement tunnel secrets from keychain/file
		if tunnels[i].PrivateKey == "" {
			if v, err := getSecret("tunnel-" + tunnels[i].Name + "-private-key"); err == nil {
				tunnels[i].PrivateKey = v
			}
		}
		if tunnels[i].PresharedKey == "" {
			if v, err := getSecret("tunnel-" + tunnels[i].Name + "-preshared-key"); err == nil {
				tunnels[i].PresharedKey = v
			}
		}
		if tunnels[i].IsSSH() && tunnels[i].Passphrase == "" {
			if v, err := getSecret("tunnel-" + tunnels[i].Name + "-private-key-passphrase"); err == nil {
				tunnels[i].Passphrase = v
			}
		}
	}
	if cfg.provisionedByEndpoint == nil {
		cfg.provisionedByEndpoint = make(map[string]provisionedEntries)
	}
	cfg.provisionedByEndpoint[endpointName] = provisionedEntries{
		Tunnels:     tunnels,
		Connections: connections,
	}
}

// ClearProvisioned drops all provisioned entries for an endpoint (used when an
// endpoint is removed from config).
func (cfg *Config) ClearProvisioned(endpointName string) {
	delete(cfg.provisionedByEndpoint, endpointName)
}

// FindProvisioning returns the ProvisioningConfig for a given name, or nil.
func (cfg *Config) FindProvisioning(name string) *ProvisioningConfig {
	for i := range cfg.Provisioning {
		if cfg.Provisioning[i].Name == name {
			return &cfg.Provisioning[i]
		}
	}
	return nil
}

// HasProvisioning reports whether at least one provisioning endpoint is fully configured.
func (cfg *Config) HasProvisioning() bool {
	for _, p := range cfg.Provisioning {
		if p.Enabled() {
			return true
		}
	}
	return false
}

// ProvisioningStatus reports the aggregate count of provisioned tunnels and connections
// across all endpoints.
func (cfg *Config) ProvisioningStatus() (tunnels, connections int) {
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		tunnels += len(entries.Tunnels)
		connections += len(entries.Connections)
	}
	return
}

func DefaultConfigPath() string {
	return filepath.Join(Dir(), ConfigFileName)
}

// --- Legacy types for backward-compatible config loading ---

type legacyProxyConfig struct {
	URL   string `toml:"url"`
	Token string `toml:"-"`
}

type legacyDBConfig struct {
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	User     string `toml:"user"`
	Password string `toml:"-"`
	Database string `toml:"database"`
	ReadOnly bool   `toml:"read_only"`
	Secure   bool   `toml:"secure"`
}

type legacyConfigFile struct {
	YouTrack   *legacyProxyConfig `toml:"youtrack"`
	Sentry     *legacyProxyConfig `toml:"sentry"`
	MariaDB    *legacyDBConfig    `toml:"mariadb"`
	ClickHouse *legacyDBConfig    `toml:"clickhouse"`
	PostgreSQL *legacyDBConfig    `toml:"postgresql"`
}

// migrateFromLegacy converts old-format config sections into Connections.
// Only migrates if no connections with the same name already exist.
func migrateFromLegacy(cfg *Config, legacy *legacyConfigFile) {
	existing := make(map[string]bool)
	for _, c := range cfg.Connections {
		existing[c.Name] = true
	}

	if legacy.YouTrack != nil && legacy.YouTrack.URL != "" && !existing["youtrack"] {
		cfg.Connections = append(cfg.Connections, Connection{
			Name:   "youtrack",
			Type:   TypeProxy,
			URL:    legacy.YouTrack.URL,
			Token:  legacy.YouTrack.Token,
			Source: SourceLocal,
		})
	}

	if legacy.Sentry != nil && legacy.Sentry.URL != "" && !existing["sentry"] {
		cfg.Connections = append(cfg.Connections, Connection{
			Name:   "sentry",
			Type:   TypeProxy,
			URL:    legacy.Sentry.URL,
			OAuth:  true,
			Source: SourceLocal,
		})
	}

	if legacy.MariaDB != nil && legacy.MariaDB.Host != "" && !existing["mariadb"] {
		port := legacy.MariaDB.Port
		if port == 0 {
			port = 3306
		}
		cfg.Connections = append(cfg.Connections, Connection{
			Name:     "mariadb",
			Type:     TypeMariaDB,
			Host:     legacy.MariaDB.Host,
			Port:     port,
			User:     legacy.MariaDB.User,
			Password: legacy.MariaDB.Password,
			Database: legacy.MariaDB.Database,
			ReadOnly: legacy.MariaDB.ReadOnly,
			Source:   SourceLocal,
		})
	}

	if legacy.ClickHouse != nil && legacy.ClickHouse.Host != "" && !existing["clickhouse"] {
		port := legacy.ClickHouse.Port
		if port == 0 {
			port = 8123
		}
		db := legacy.ClickHouse.Database
		if db == "" {
			db = "default"
		}
		cfg.Connections = append(cfg.Connections, Connection{
			Name:     "clickhouse",
			Type:     TypeClickHouse,
			Host:     legacy.ClickHouse.Host,
			Port:     port,
			User:     legacy.ClickHouse.User,
			Password: legacy.ClickHouse.Password,
			Database: db,
			Secure:   legacy.ClickHouse.Secure,
			Source:   SourceLocal,
		})
	}

	if legacy.PostgreSQL != nil && legacy.PostgreSQL.Host != "" && !existing["postgresql"] {
		port := legacy.PostgreSQL.Port
		if port == 0 {
			port = 5432
		}
		cfg.Connections = append(cfg.Connections, Connection{
			Name:     "postgresql",
			Type:     TypePostgreSQL,
			Host:     legacy.PostgreSQL.Host,
			Port:     port,
			User:     legacy.PostgreSQL.User,
			Password: legacy.PostgreSQL.Password,
			Database: legacy.PostgreSQL.Database,
			Source:   SourceLocal,
		})
	}
}

// --- Loading ---

func Load(path string) (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{Port: DefaultPort},
	}

	if path == "" {
		path = DefaultConfigPath()
	}
	if _, err := os.Stat(path); err == nil {
		logger.Info("loading configuration", "path", path)
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		// Legacy migration: the old schema wrote a singular `[provisioning]`
		// table. The new schema uses an array-of-tables `[[provisioning]]`.
		// Rewrite a standalone `[provisioning]` header on a line of its own
		// to `[[provisioning]]` so BurntSushi/toml decodes it into the slice.
		migrated := migrateLegacyProvisioningHeader(content)
		if _, err := toml.Decode(string(migrated), cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}

		// Migrate old-format config sections (best-effort)
		var legacy legacyConfigFile
		toml.Decode(string(migrated), &legacy)
		migrateFromLegacy(cfg, &legacy)
	} else {
		logger.Info("no configuration file found, using defaults", "path", path)
	}

	// Mark local connections
	for i := range cfg.Connections {
		if cfg.Connections[i].Source == "" {
			cfg.Connections[i].Source = SourceLocal
		}
	}
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].Source == "" {
			cfg.Tunnels[i].Source = SourceLocal
		}
	}

	// Headless mode skips the OS keyring entirely.
	if strings.EqualFold(cfg.Server.Mode, "headless") {
		skipKeyring.Store(true)
	}

	// Load secrets from OS keychain (best-effort)
	loadKeychain(cfg)

	// Environment variables override everything
	loadEnv(cfg)

	// Apply defaults for connections
	for i := range cfg.Connections {
		ApplyConnectionDefaults(&cfg.Connections[i])
	}
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].IsSSH() {
			if cfg.Tunnels[i].Port == 0 {
				cfg.Tunnels[i].Port = 22
			}
			// Load SSH key from file if not already in keychain
			if cfg.Tunnels[i].PrivateKey == "" && cfg.Tunnels[i].KeyFile != "" {
				if data, err := os.ReadFile(ExpandHome(cfg.Tunnels[i].KeyFile)); err == nil {
					cfg.Tunnels[i].PrivateKey = string(data)
				}
			}
		} else {
			if cfg.Tunnels[i].MTU == 0 {
				cfg.Tunnels[i].MTU = 1420
			}
			if cfg.Tunnels[i].KeepAlive == 0 {
				cfg.Tunnels[i].KeepAlive = 25
			}
		}
	}

	// Log summary
	connTypes := make(map[string]int)
	for _, c := range cfg.Connections {
		connTypes[c.Type]++
	}
	if len(cfg.Connections) > 0 {
		parts := make([]string, 0, len(connTypes))
		for t, n := range connTypes {
			parts = append(parts, fmt.Sprintf("%d× %s", n, t))
		}
		sort.Strings(parts)
		logger.Info("configuration loaded", "connections", len(cfg.Connections), "types", strings.Join(parts, ", "), "tunnels", len(cfg.Tunnels))
	} else {
		logger.Info("no connections configured")
	}

	cfg.path = path
	// Absolute: a tool names the file by its full path, whatever directory
	// mux was started in.
	if abs, err := filepath.Abs(path); err == nil {
		loadedPath.Store(abs)
	} else {
		loadedPath.Store(path)
	}
	return cfg, nil
}

// ApplyConnectionDefaults fills in what a connection of its type leaves open.
func ApplyConnectionDefaults(c *Connection) {
	c.TokenScheme = strings.ToLower(strings.TrimSpace(c.TokenScheme))
	switch c.Type {
	case TypeMariaDB:
		if c.Port == 0 {
			c.Port = 3306
		}
	case TypeClickHouse:
		if c.Port == 0 {
			c.Port = 8123
		}
		if c.Database == "" {
			c.Database = "default"
		}
	case TypePostgreSQL:
		if c.Port == 0 {
			c.Port = 5432
		}
	case TypeAsanaMCP:
		c.OAuth = true
		if c.URL == "" {
			c.URL = "https://mcp.asana.com/v2/mcp"
		}
	case TypeNotion:
		c.OAuth = true
		if c.URL == "" {
			c.URL = "https://mcp.notion.com/mcp"
		}
	case TypeSentry:
		c.OAuth = true
	case TypeHiggsfield:
		c.OAuth = true
		if c.URL == "" {
			c.URL = "https://mcp.higgsfield.ai/mcp"
		}
		// offline_access yields a refresh token so the proxy can refresh
		// silently instead of re-prompting — essential for headless and
		// long-running sessions. openid and email are the identity scopes
		// the server advertises in its OAuth challenge.
		if c.Scopes == "" {
			c.Scopes = "openid email offline_access"
		}
	case TypeGemini:
		if c.URL == "" {
			c.URL = "https://generativelanguage.googleapis.com/v1beta"
		}
	case TypeFalAI:
		if c.URL == "" {
			c.URL = "https://queue.fal.run"
		}
	case TypeIMAP:
		if c.Port == 0 {
			c.Port = 993
		}
		if c.SMTPHost != "" && c.SMTPPort == 0 {
			c.SMTPPort = DefaultSMTPPort
		}
	case TypeMeilisearch:
		if c.Port == 0 {
			c.Port = 7700
		}
	case TypeNylas:
		if c.Region == "" {
			c.Region = NylasRegionUS
		}
	case TypeSSH:
		if c.Port == 0 {
			c.Port = 22
		}
	case TypeSupabase:
		if c.URL == "" {
			c.URL = SupabaseDefaultURL
		}
	case TypeBunq:
		if c.URL == "" {
			c.URL = BunqProductionURL
		}
	case TypeHetznerCloud:
		if c.URL == "" {
			c.URL = HetznerCloudDefaultURL
		}
	}
}

// ExpandHome replaces a leading ~ with the user's home directory.
func ExpandHome(path string) string {
	if strings.HasPrefix(path, "~/") || path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}

func hostFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// Save writes the non-sensitive config back to the TOML file.
func (cfg *Config) Save() error {
	path := cfg.path
	if path == "" {
		path = DefaultConfigPath()
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create config file %s: %w", path, err)
	}
	defer f.Close()

	enc := toml.NewEncoder(f)
	if err := enc.Encode(cfg); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	logger.Info("configuration saved", "path", path)
	return nil
}

// --- Keychain ---

// LoadConnectionSecrets fills a connection's secrets from the secret store
// where they are still empty — the same lookups loadKeychain does at startup,
// for a connection created at runtime after its secrets were stored.
func LoadConnectionSecrets(c *Connection) {
	if c.Password == "" {
		if v, err := getSecret(c.Name + "-password"); err == nil {
			c.Password = v
		}
	}
	if c.Token == "" {
		if v, err := getSecret(c.Name + "-token"); err == nil {
			c.Token = v
		}
	}
	if c.Type == TypeSSH || c.Type == TypeBunq {
		if c.PrivateKey == "" {
			if v, err := getSecret(c.Name + "-private-key"); err == nil {
				c.PrivateKey = v
			}
		}
		if c.Passphrase == "" {
			if v, err := getSecret(c.Name + "-private-key-passphrase"); err == nil {
				c.Passphrase = v
			}
		}
	}
}

func loadKeychain(cfg *Config) {
	secretsLoaded := 0

	// Provisioning tokens (one per endpoint, keyed by endpoint name).
	// Unnamed endpoints fall back to the legacy "provisioning-token" key.
	for i := range cfg.Provisioning {
		key := cfg.Provisioning[i].SecretKey()
		if v, err := getSecret(key); err == nil {
			cfg.Provisioning[i].Token = v
			secretsLoaded++
		}
	}

	// Connection secrets (password or token, keyed by connection name)
	for i := range cfg.Connections {
		name := cfg.Connections[i].Name
		if v, err := getSecret(name + "-password"); err == nil {
			cfg.Connections[i].Password = v
			secretsLoaded++
		}
		if v, err := getSecret(name + "-token"); err == nil && cfg.Connections[i].Token == "" {
			cfg.Connections[i].Token = v
			secretsLoaded++
		}
		if cfg.Connections[i].Type == TypeSSH || cfg.Connections[i].Type == TypeBunq {
			if v, err := getSecret(name + "-private-key"); err == nil {
				cfg.Connections[i].PrivateKey = v
				secretsLoaded++
			}
			if v, err := getSecret(name + "-private-key-passphrase"); err == nil {
				cfg.Connections[i].Passphrase = v
				secretsLoaded++
			}
		}
	}

	// Tunnel secrets (private key, its passphrase, preshared key)
	for i := range cfg.Tunnels {
		name := cfg.Tunnels[i].Name
		if v, err := getSecret("tunnel-" + name + "-private-key"); err == nil {
			cfg.Tunnels[i].PrivateKey = v
			secretsLoaded++
		}
		if v, err := getSecret("tunnel-" + name + "-private-key-passphrase"); err == nil {
			cfg.Tunnels[i].Passphrase = v
			secretsLoaded++
		}
		if v, err := getSecret("tunnel-" + name + "-preshared-key"); err == nil {
			cfg.Tunnels[i].PresharedKey = v
			secretsLoaded++
		}
	}

	secretsLog.Info("secrets loaded", "count", secretsLoaded)
}

func loadEnv(cfg *Config) {
	// Server port
	if v := os.Getenv("MUX_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = p
		}
	}

	// Provisioning — env vars override the first (default, unnamed) endpoint.
	// For multi-endpoint setups, configure additional endpoints via config.toml.
	if endpoint := os.Getenv("MUX_PROVISIONING_ENDPOINT"); endpoint != "" {
		setDefaultProvisioningEndpoint(cfg, endpoint)
	}
	if token := os.Getenv("MUX_PROVISIONING_TOKEN"); token != "" {
		setDefaultProvisioningToken(cfg, token)
	}

	// Legacy env vars: create or update connections by name
	applyLegacyEnv(cfg)
}

// applyLegacyEnv handles old-style environment variables for backward compatibility.
func applyLegacyEnv(cfg *Config) {
	// YouTrack
	if url := os.Getenv("YOUTRACK_MCP_URL"); url != "" {
		c := findOrCreateConnection(cfg, "youtrack", TypeProxy)
		c.URL = url
	}
	if token := os.Getenv("YOUTRACK_MCP_TOKEN"); token != "" {
		c := findOrCreateConnection(cfg, "youtrack", TypeProxy)
		c.Token = token
	}

	// Sentry
	if url := os.Getenv("SENTRY_MCP_URL"); url != "" {
		c := findOrCreateConnection(cfg, "sentry", TypeProxy)
		c.URL = url
		c.OAuth = true
	}
	if token := os.Getenv("SENTRY_MCP_TOKEN"); token != "" {
		c := findOrCreateConnection(cfg, "sentry", TypeProxy)
		c.Token = token
	}

	// MariaDB
	if v := os.Getenv("MARIADB_DB_HOST"); v != "" {
		findOrCreateConnection(cfg, "mariadb", TypeMariaDB).Host = v
	}
	if v := os.Getenv("MARIADB_DB_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			findOrCreateConnection(cfg, "mariadb", TypeMariaDB).Port = p
		}
	}
	if v := os.Getenv("MARIADB_DB_USER"); v != "" {
		findOrCreateConnection(cfg, "mariadb", TypeMariaDB).User = v
	}
	if v := os.Getenv("MARIADB_DB_PASSWORD"); v != "" {
		findOrCreateConnection(cfg, "mariadb", TypeMariaDB).Password = v
	}
	if v := os.Getenv("MARIADB_DB_NAME"); v != "" {
		findOrCreateConnection(cfg, "mariadb", TypeMariaDB).Database = v
	}

	// ClickHouse
	if v := os.Getenv("CLICKHOUSE_HOST"); v != "" {
		findOrCreateConnection(cfg, "clickhouse", TypeClickHouse).Host = v
	}
	if v := os.Getenv("CLICKHOUSE_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			findOrCreateConnection(cfg, "clickhouse", TypeClickHouse).Port = p
		}
	}
	if v := os.Getenv("CLICKHOUSE_USER"); v != "" {
		findOrCreateConnection(cfg, "clickhouse", TypeClickHouse).User = v
	}
	if v := os.Getenv("CLICKHOUSE_PASSWORD"); v != "" {
		findOrCreateConnection(cfg, "clickhouse", TypeClickHouse).Password = v
	}
	if v := os.Getenv("CLICKHOUSE_SECURE"); v != "" {
		findOrCreateConnection(cfg, "clickhouse", TypeClickHouse).Secure = v == "true" || v == "1"
	}

	// PostgreSQL
	if v := os.Getenv("POSTGRESQL_DB_HOST"); v != "" {
		findOrCreateConnection(cfg, "postgresql", TypePostgreSQL).Host = v
	}
	if v := os.Getenv("POSTGRESQL_DB_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			findOrCreateConnection(cfg, "postgresql", TypePostgreSQL).Port = p
		}
	}
	if v := os.Getenv("POSTGRESQL_DB_USER"); v != "" {
		findOrCreateConnection(cfg, "postgresql", TypePostgreSQL).User = v
	}
	if v := os.Getenv("POSTGRESQL_DB_PASSWORD"); v != "" {
		findOrCreateConnection(cfg, "postgresql", TypePostgreSQL).Password = v
	}
	if v := os.Getenv("POSTGRESQL_DB_NAME"); v != "" {
		findOrCreateConnection(cfg, "postgresql", TypePostgreSQL).Database = v
	}
}

// findOrCreateConnection returns a pointer to the connection with the given name,
// creating it if it doesn't exist.
func findOrCreateConnection(cfg *Config, name, typ string) *Connection {
	for i := range cfg.Connections {
		if cfg.Connections[i].Name == name {
			return &cfg.Connections[i]
		}
	}
	cfg.Connections = append(cfg.Connections, Connection{
		Name:   name,
		Type:   typ,
		Source: SourceLocal,
	})
	return &cfg.Connections[len(cfg.Connections)-1]
}

// FindTunnel returns the local tunnel with the given name, or nil.
func (cfg *Config) FindTunnel(name string) *TunnelConfig {
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].Name == name {
			return &cfg.Tunnels[i]
		}
	}
	return nil
}

// FindAnyTunnel returns the tunnel with the given name from
// local or provisioned tunnels. Returns a pointer to the actual element.
func (cfg *Config) FindAnyTunnel(name string) *TunnelConfig {
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].Name == name {
			return &cfg.Tunnels[i]
		}
	}
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		for i := range entries.Tunnels {
			if entries.Tunnels[i].Name == name {
				return &entries.Tunnels[i]
			}
		}
	}
	return nil
}

// FindConnection returns the connection with the given name, or nil.
// Searches local connections only.
func (cfg *Config) FindConnection(name string) *Connection {
	for i := range cfg.Connections {
		if cfg.Connections[i].Name == name {
			return &cfg.Connections[i]
		}
	}
	return nil
}

// FindAnyConnection returns the connection with the given name from
// local or provisioned connections. Returns a pointer to the actual element
// (not a copy), so mutations persist in memory.
func (cfg *Config) FindAnyConnection(name string) *Connection {
	for i := range cfg.Connections {
		if cfg.Connections[i].Name == name {
			return &cfg.Connections[i]
		}
	}
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		for i := range entries.Connections {
			if entries.Connections[i].Name == name {
				return &entries.Connections[i]
			}
		}
	}
	return nil
}

// setDefaultProvisioningEndpoint sets the Endpoint URL on the first (default)
// provisioning entry, creating one if none exists. Used by env-var overrides.
func setDefaultProvisioningEndpoint(cfg *Config, endpoint string) {
	if len(cfg.Provisioning) == 0 {
		cfg.Provisioning = []ProvisioningConfig{{Endpoint: endpoint}}
		return
	}
	cfg.Provisioning[0].Endpoint = endpoint
}

// setDefaultProvisioningToken sets the Token on the first (default)
// provisioning entry, creating one if none exists. Used by env-var overrides.
func setDefaultProvisioningToken(cfg *Config, token string) {
	if len(cfg.Provisioning) == 0 {
		cfg.Provisioning = []ProvisioningConfig{{Token: token}}
		return
	}
	cfg.Provisioning[0].Token = token
}

// ConnectionEndpointName returns the Name of the provisioning endpoint that
// delivered the given connection, and true if it was found. The returned name
// is "" for the unnamed/default endpoint — distinguishing that from the
// "not provisioned" case is what the boolean is for.
func (cfg *Config) ConnectionEndpointName(connName string) (string, bool) {
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		for i := range entries.Connections {
			if entries.Connections[i].Name == connName {
				return p.Name, true
			}
		}
	}
	return "", false
}

// TunnelEndpointName returns the Name of the provisioning endpoint that
// delivered the given tunnel, and true if it was found. Same semantics as
// ConnectionEndpointName.
func (cfg *Config) TunnelEndpointName(tunnelName string) (string, bool) {
	for _, p := range cfg.Provisioning {
		entries, ok := cfg.provisionedByEndpoint[p.Name]
		if !ok {
			continue
		}
		for i := range entries.Tunnels {
			if entries.Tunnels[i].Name == tunnelName {
				return p.Name, true
			}
		}
	}
	return "", false
}

// ProvisionedCountFor returns (tunnels, connections) delivered by the named
// endpoint. Returns (0, 0) if the endpoint is not configured or has not
// delivered anything yet.
// ProvisionedFrom reports whether this endpoint has delivered a config since
// startup. It differs from a zero ProvisionedCountFor in the case that matters:
// an endpoint that answered with an empty profile is provisioned, an endpoint
// that never answered is not — and only the second is a fault.
func (cfg *Config) ProvisionedFrom(endpointName string) bool {
	_, ok := cfg.provisionedByEndpoint[endpointName]
	return ok
}

func (cfg *Config) ProvisionedCountFor(endpointName string) (int, int) {
	entries, ok := cfg.provisionedByEndpoint[endpointName]
	if !ok {
		return 0, 0
	}
	return len(entries.Tunnels), len(entries.Connections)
}

// --- Secrets ---

// SaveSecret stores a credential in the OS keychain (with file fallback).
func SaveSecret(key, value string) error {
	return setSecret(key, value)
}

// GetSecret reads a credential from the OS keychain (with file fallback).
func GetSecret(key string) (string, error) {
	return getSecret(key)
}

// DeleteSecret removes a credential from the OS keychain (and file store).
func DeleteSecret(key string) error {
	return deleteSecret(key)
}

// ValidSecretKey checks that a keychain key matches known mux patterns.
func ValidSecretKey(key string) bool {
	if key == "provisioning-token" || key == TelemetryHeadersSecret {
		return true
	}
	// Vault internal secrets (notification config, etc.)
	if strings.HasPrefix(key, "vault-") {
		return true
	}
	for _, suffix := range []string{
		"-password", "-token", "-oauth-token", "-oauth-refresh-token",
		"-oauth-client-id", "-oauth-client-secret",
		// SSH connections: {name}-private-key, {name}-private-key-passphrase.
		// Tunnels use the same suffixes under the tunnel- prefix. bunq
		// connections hold their RSA key under -private-key as well and the
		// API context (installation, device, session) under -api-context.
		"-private-key", "-private-key-passphrase",
		"-api-context",
	} {
		if strings.HasSuffix(key, suffix) {
			return len(key) > len(suffix) // must have a prefix
		}
	}
	if strings.HasPrefix(key, "tunnel-") && strings.HasSuffix(key, "-preshared-key") {
		return len(key) > len("tunnel--preshared-key")
	}
	return false
}

// --- OAuth Token Store (backed by OS keychain) ---

// KeychainTokenStore stores and retrieves OAuth tokens as raw JSON in the
// OS keychain. It implements the mcp-go transport.TokenStore interface
// (GetToken/SaveToken with *transport.Token) via the transport package adapter.
type KeychainTokenStore struct {
	service string // e.g. "sentry"
	mu      sync.RWMutex
	cached  json.RawMessage
}

// NewKeychainTokenStore creates a token store for the given service name.
func NewKeychainTokenStore(service string) *KeychainTokenStore {
	s := &KeychainTokenStore{service: service}
	if raw, err := getSecret(service + "-oauth-token"); err == nil && raw != "" {
		s.cached = json.RawMessage(raw)
	}
	return s
}

// GetRawToken returns the stored token as raw JSON.
func (s *KeychainTokenStore) GetRawToken() (json.RawMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cached) == 0 {
		return nil, fmt.Errorf("no token available")
	}
	return s.cached, nil
}

// SaveRawToken persists a token as raw JSON to the OS keychain.
func (s *KeychainTokenStore) SaveRawToken(data json.RawMessage) error {
	if err := setSecret(s.service+"-oauth-token", string(data)); err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	s.mu.Lock()
	s.cached = data
	s.mu.Unlock()
	return nil
}

// HasToken returns true if a token exists in the store.
func (s *KeychainTokenStore) HasToken() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.cached) > 0
}

// SaveOAuthClient stores OAuth client credentials in the keychain.
func SaveOAuthClient(service, clientID, clientSecret string) error {
	if err := setSecret(service+"-oauth-client-id", clientID); err != nil {
		return err
	}
	if clientSecret != "" {
		return setSecret(service+"-oauth-client-secret", clientSecret)
	}
	return nil
}

// LoadOAuthClientID loads a stored OAuth client ID from the keychain/file store.
func LoadOAuthClientID(service string) (clientID, clientSecret string) {
	clientID, _ = getSecret(service + "-oauth-client-id")
	clientSecret, _ = getSecret(service + "-oauth-client-secret")
	return
}

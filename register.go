package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/provisioning"
	"github.com/smnhffmnn/mux/internal/proxy"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/tools"
	"github.com/smnhffmnn/mux/internal/tunnel"
	"github.com/smnhffmnn/mux/internal/wireguard"
)

var version = "dev"
var buildTime = ""

// Loggers of package main: the process itself, the ssh tunnels it holds, and
// what it does when the vault opens.
var (
	logger       = logging.For("mux")
	sshTunnelLog = logging.For("ssh-tunnel")
	vaultLog     = logging.For("vault")
)

// tunnelManager wraps WireGuard and SSH tunnels behind a common Dialer interface.
type tunnelManager struct {
	wg *wireguard.Manager

	mu  sync.RWMutex // guards ssh: StartMissing runs from the provisioning sync while Get/IsUp serve registrations and /health
	ssh map[string]*tunnel.SSHTunnel
}

func newTunnelManager(wgMgr *wireguard.Manager) *tunnelManager {
	return &tunnelManager{wg: wgMgr, ssh: make(map[string]*tunnel.SSHTunnel)}
}

// StartSSH creates and starts SSH tunnels from the given configs.
// Returns errors keyed by tunnel name for any that failed.
func (tm *tunnelManager) StartSSH(tunnels []config.TunnelConfig) map[string]error {
	errs := make(map[string]error)
	for _, cfg := range tunnels {
		if !cfg.IsSSH() || !cfg.Enabled() {
			continue
		}
		t, err := tunnel.NewSSH(cfg)
		if err != nil {
			errs[cfg.Name] = err
			continue
		}
		tm.mu.Lock()
		tm.ssh[cfg.Name] = t
		tm.mu.Unlock()
		sshTunnelLog.Info("tunnel started", "tunnel", cfg.Name, "user", cfg.User, "host", cfg.Host, "port", cfg.Port)
	}
	return errs
}

// Get returns a Dialer for the named tunnel (WireGuard or SSH), or nil.
func (tm *tunnelManager) Get(name string) tools.Dialer {
	if t := tm.wg.Get(name); t != nil {
		return t
	}
	tm.mu.RLock()
	t, ok := tm.ssh[name]
	tm.mu.RUnlock()
	if ok {
		return t
	}
	return nil
}

// StartMissing starts every tunnel in the list that isn't registered yet
// (WireGuard and SSH alike); already-known tunnels are left untouched. This
// lets a provisioning sync pass the full tunnel list after new entries
// appeared — without it, tunnels provisioned at runtime would only ever
// start on the next full mux restart. Returns errors keyed by tunnel name.
func (tm *tunnelManager) StartMissing(tunnels []config.TunnelConfig) map[string]error {
	var wgNew, sshNew []config.TunnelConfig
	for _, t := range tunnels {
		if tm.Get(t.Name) != nil {
			continue
		}
		if t.IsSSH() {
			sshNew = append(sshNew, t)
		} else {
			wgNew = append(wgNew, t)
		}
	}
	errs := make(map[string]error)
	if len(wgNew) > 0 {
		for name, err := range tm.wg.Start(wgNew) {
			errs[name] = err
		}
	}
	for name, err := range tm.StartSSH(sshNew) {
		errs[name] = err
	}
	return errs
}

// IsUp reports whether the named tunnel is running.
func (tm *tunnelManager) IsUp(name string) bool {
	if tm.wg.IsUp(name) {
		return true
	}
	tm.mu.RLock()
	t, ok := tm.ssh[name]
	tm.mu.RUnlock()
	if ok {
		return t.IsUp()
	}
	return false
}

// Close shuts down all SSH tunnels. WireGuard tunnels are closed via wg.Manager.
func (tm *tunnelManager) Close() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for name, t := range tm.ssh {
		sshTunnelLog.Info("closing tunnel", "tunnel", name)
		t.Close()
	}
}

// registerConnections registers native database tools for each configured connection.
// Fail-closed: if a connection references a tunnel that isn't available, it's skipped.
func registerConnections(s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook) {
	for _, conn := range cfg.AllConnections() {
		if config.IsProxyType(conn.Type) {
			continue // handled by registerProxies
		}
		if !conn.Enabled() {
			continue
		}

		// Resolve tunnel dialer (fail-closed)
		var dialer tools.Dialer
		if conn.Tunnel != "" {
			dialer = tm.Get(conn.Tunnel)
			if dialer == nil {
				logConnectionSkipped(conn, fmt.Errorf("tunnel %q not available", conn.Tunnel))
				continue
			}
		}

		names, closer, err := tools.RegisterConnection(s, conn, dialer)
		if err != nil {
			logConnectionSkipped(conn, err)
			continue
		}
		book.record(conn.Name, names, closer)
	}
}

// logConnectionSkipped reports a connection that is configured and could not
// be registered: its tools are missing until the cause is gone. Every path
// that registers connections — startup, the retry after a vault unlock, a
// reload — reports it the same way, so one filter finds them all.
func logConnectionSkipped(conn config.Connection, err error) {
	logger.Error("connection not registered", "connection", conn.Name, "type", conn.Type, logging.Err(err))
}

// proxyTunnelClient returns an HTTP client whose connections are dialed through
// the given tunnel dialer. A proxy to an MCP server that is only routable inside
// a tunnel (an internal host) needs this — without it the upstream connection
// uses the default network namespace and never reaches the host. TLS
// verification is skipped, because tunneled endpoints are internal and often
// present certificates for private names; the tunnel authenticates the way
// there. (The http type verifies through a tunnel too, unless the connection
// sets insecure_skip_verify.)
func proxyTunnelClient(dialer tools.Dialer) *http.Client {
	tr := &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
	}
	// Deliberately no http.Client.Timeout (unlike the http connection type): MCP
	// Streamable-HTTP/SSE connections are long-lived streams that a whole-request
	// deadline would sever. ResponseHeaderTimeout bounds the initial response only.
	return &http.Client{Transport: tr}
}

// oauthProxyMount builds the OAuth proxy mount for a connection. Every path
// that mounts or probes an OAuth proxy — startup registration, vault-unlock
// retry, hot-reload, post-authorization mounting, the test button — must go
// through this builder so the transport construction cannot drift apart.
func oauthProxyMount(conn config.Connection, port int, tokenStore *config.KeychainTokenStore) proxy.Mount {
	adapter := proxy.NewKeychainTokenAdapter(tokenStore)
	clientID, clientSecret := config.LoadOAuthClientID(conn.Name)
	return proxy.Mount{
		Name:       conn.Name,
		Type:       conn.Type,
		URL:        conn.URL,
		TokenStore: tokenStore,
		OAuth: &transport.OAuthConfig{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURI:  fmt.Sprintf("http://localhost:%d/oauth/callback", port),
			TokenStore:   adapter,
			PKCEEnabled:  true,
		},
	}
}

// oauthAuthorizedReload returns the oauth.Manager callback: after a
// successful authorization it reloads the connection through the reloader,
// which mounts the proxy with the fresh token and records its tools the way
// every other mount is recorded — so a later connection_delete or
// UnloadConnection removes them again instead of leaving them until a
// restart. The reload runs in a goroutine: the callback is invoked
// synchronously from the OAuth callback handler while the provider's browser
// redirect waits on the response.
func oauthAuthorizedReload(cfg *config.Config, r tools.ToolReloader) func(string) {
	return func(service string) {
		conn := cfg.FindAnyConnection(service)
		if conn == nil {
			return
		}
		c := *conn
		go r.ReloadConnection(c)
	}
}

// newProxyTokenMount builds a non-OAuth proxy mount for a connection, honouring
// a custom token header and extra static headers, and routing through the
// connection's tunnel when one is set. It is fail-closed: on an error no mount
// should be attempted — a connection whose tunnel is down would bypass it, and
// a token whose scheme mux does not know would go out in the wrong form. token
// is passed explicitly because callers resolve it from different places
// (in-memory config vs. the vault).
func newProxyTokenMount(conn config.Connection, token string, tm *tunnelManager) (proxy.Mount, error) {
	conn.Token = token
	if err := config.ValidateTokenAuth(conn); err != nil {
		return proxy.Mount{}, err
	}
	m := proxy.Mount{
		Name:    conn.Name,
		Type:    conn.Type,
		URL:     conn.URL,
		Headers: conn.Headers,
	}
	if conn.Tunnel != "" {
		dialer := tm.Get(conn.Tunnel)
		if dialer == nil {
			return proxy.Mount{}, fmt.Errorf("tunnel %q not available", conn.Tunnel)
		}
		m.HTTPClient = proxyTunnelClient(dialer)
	}
	if token != "" {
		if conn.TokenScheme == config.TokenSchemeBasic {
			m.Token = proxy.NewTokenProviderBasic(token, conn.BasicSuffix)
		} else {
			m.Token = proxy.NewTokenProviderWithHeader(token, conn.TokenHeader)
		}
	}
	return m, nil
}

// registerProxies connects to upstream MCP servers and re-exports their tools.
func registerProxies(ctx context.Context, s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook) {
	var mounts []proxy.Mount

	for _, conn := range cfg.AllConnections() {
		if !config.IsProxyType(conn.Type) || !conn.Enabled() {
			continue
		}

		if conn.OAuth {
			tokenStore := config.NewKeychainTokenStore(conn.Name)
			if tokenStore.HasToken() {
				mounts = append(mounts, oauthProxyMount(conn, cfg.Server.Port, tokenStore))
			}
			continue
		}

		// Token, custom-header, and/or no-auth mounts — all routed through the
		// connection's tunnel when set (fail-closed if it's unavailable).
		m, err := newProxyTokenMount(conn, conn.Token, tm)
		if err != nil {
			logConnectionSkipped(conn, err)
			continue
		}
		mounts = append(mounts, m)
	}

	for _, m := range mounts {
		names, err := proxy.RegisterMount(ctx, s, m)
		if err != nil {
			logConnectionSkipped(config.Connection{Name: m.Name, Type: m.Type}, err)
			continue
		}
		book.record(m.Name, names, nil)
	}
}

// retryAfterVaultUnlock re-resolves secrets from the now-unlocked vault
// and registers connections that were skipped at startup.
// This includes re-fetching provisioning if it failed due to a sealed vault.
// Runs in a goroutine — must be safe for concurrent access.
var retryMu sync.Mutex

func retryAfterVaultUnlock(ctx context.Context, s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook) {
	defer func() {
		if r := recover(); r != nil {
			vaultLog.Error("retry after unlock panicked", "panic", redact.Text(fmt.Sprint(r), 300), "stack", string(debug.Stack()))
		}
	}()

	// Prevent concurrent retries (e.g. rapid lock/unlock cycles)
	if !retryMu.TryLock() {
		vaultLog.Debug("retry after unlock already in progress")
		return
	}
	defer retryMu.Unlock()

	// Re-fetch provisioning for each endpoint whose fetch failed at startup
	// (typically because the token was still in a sealed vault).
	for i := range cfg.Provisioning {
		p := &cfg.Provisioning[i]
		if p.Endpoint == "" {
			continue
		}
		// Skip if this endpoint already delivered its share.
		if t, c := cfg.ProvisionedCountFor(p.Name); t > 0 || c > 0 {
			continue
		}

		token := p.Token
		if token == "" {
			token, _ = config.GetSecret(p.SecretKey())
		}
		if token == "" {
			continue
		}
		p.Token = token

		label := p.Name
		if label == "" {
			label = "default"
		}
		vaultLog.Info("fetching provisioning after unlock", "provisioning", label, "endpoint", redact.RawURL(p.Endpoint))
		provCtx, provCancel := context.WithTimeout(ctx, 20*time.Second)
		provResp, provErr := provisioning.Fetch(provCtx, p.Endpoint, token, config.InstanceIdentity())
		provCancel()
		if provErr != nil {
			vaultLog.Error("provisioning failed after unlock", "provisioning", label, logging.Err(provErr))
			continue
		}
		cfg.SetProvisioned(p.Name, provResp.Tunnels, provResp.Connections)
		vaultLog.Info("provisioned after unlock", "provisioning", label, "tunnels", len(provResp.Tunnels), "connections", len(provResp.Connections))
	}

	count := 0

	// Retry proxy connections (bearer token and OAuth)
	for _, conn := range cfg.AllConnections() {
		if !config.IsProxyType(conn.Type) || !conn.Enabled() {
			continue
		}
		if book.has(conn.Name) {
			continue
		}

		var mount proxy.Mount

		if conn.OAuth {
			tokenStore := config.NewKeychainTokenStore(conn.Name)
			if !tokenStore.HasToken() {
				continue
			}
			mount = oauthProxyMount(conn, cfg.Server.Port, tokenStore)
		} else {
			// Resolve token from vault without mutating the shared config
			token, _ := config.GetSecret(conn.Name + "-token")
			// A no-auth mount with no tunnel and no headers has nothing that
			// depends on the vault — it was already attempted at startup.
			if token == "" && conn.Tunnel == "" && len(conn.Headers) == 0 {
				continue
			}
			m, err := newProxyTokenMount(conn, token, tm)
			if err != nil {
				// A tunnel may still come up — a later unlock/retry sees it.
				logConnectionSkipped(conn, err)
				continue
			}
			mount = m
		}

		mountCtx, mountCancel := context.WithTimeout(ctx, 30*time.Second)
		if names, err := proxy.RegisterMount(mountCtx, s, mount); err != nil {
			logConnectionSkipped(conn, err)
		} else {
			book.record(conn.Name, names, nil)
			vaultLog.Debug("proxy connected after unlock", "connection", conn.Name)
			count++
		}
		mountCancel()
	}

	// Retry connections that need a secret from the vault: database passwords,
	// tokens and the ssh key (their absence is what made Enabled() false at
	// startup, so the secrets are resolved into the local copy before that
	// check).
	for _, conn := range cfg.AllConnections() {
		if config.IsProxyType(conn.Type) || book.has(conn.Name) {
			continue
		}
		if conn.Password == "" {
			if pw, _ := config.GetSecret(conn.Name + "-password"); pw != "" {
				conn.Password = pw
			}
		}
		if conn.Token == "" {
			if v, _ := config.GetSecret(conn.Name + "-token"); v != "" {
				conn.Token = v
			}
		}
		if conn.Type == config.TypeSSH {
			if conn.PrivateKey == "" {
				if v, _ := config.GetSecret(conn.Name + "-private-key"); v != "" {
					conn.PrivateKey = v
				}
			}
			if conn.Passphrase == "" {
				if v, _ := config.GetSecret(conn.Name + "-private-key-passphrase"); v != "" {
					conn.Passphrase = v
				}
			}
		}
		if !conn.Enabled() {
			continue
		}

		var dialer tools.Dialer
		if conn.Tunnel != "" {
			dialer = tm.Get(conn.Tunnel)
			if dialer == nil {
				continue
			}
		}
		if names, closer, err := tools.RegisterConnection(s, conn, dialer); err != nil {
			logConnectionSkipped(conn, err)
		} else {
			book.record(conn.Name, names, closer)
			vaultLog.Debug("connection registered after unlock", "connection", conn.Name)
			count++
		}
	}

	if count > 0 {
		vaultLog.Info("connections registered after unlock", "count", count)
	}
}

// simpleReloader implements tools.ToolReloader for stdio and headless modes (no App/Wails).
type simpleReloader struct {
	mcpServer *server.MCPServer
	cfg       *config.Config
	tm        *tunnelManager
	book      *toolBook // shared with startup registration
}

func newSimpleReloader(s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook) *simpleReloader {
	return &simpleReloader{mcpServer: s, cfg: cfg, tm: tm, book: book}
}

func (r *simpleReloader) ReloadConnection(conn config.Connection) {
	r.unregisterConnection(conn.Name)

	if !conn.Enabled() {
		return
	}

	if config.IsProxyType(conn.Type) {
		r.registerProxy(conn)
		return
	}

	// Resolve tunnel dialer (fail-closed)
	var dialer tools.Dialer
	if conn.Tunnel != "" {
		dialer = r.tm.Get(conn.Tunnel)
		if dialer == nil {
			logConnectionSkipped(conn, fmt.Errorf("tunnel %q not available", conn.Tunnel))
			return
		}
	}

	names, closer, err := tools.RegisterConnection(r.mcpServer, conn, dialer)
	if err != nil {
		logConnectionSkipped(conn, err)
		return
	}
	r.book.record(conn.Name, names, closer)
}

func (r *simpleReloader) UnloadConnection(name string) {
	r.unregisterConnection(name)
}

func (r *simpleReloader) unregisterConnection(name string) {
	r.book.remove(r.mcpServer, name)
}

func (r *simpleReloader) registerProxy(conn config.Connection) {
	var mount proxy.Mount
	if conn.OAuth {
		tokenStore := config.NewKeychainTokenStore(conn.Name)
		if !tokenStore.HasToken() {
			return
		}
		mount = oauthProxyMount(conn, r.cfg.Server.Port, tokenStore)
	} else {
		// Token, custom-header, and/or no-auth mount — routed through the
		// connection's tunnel when set (fail-closed if it's unavailable).
		m, err := newProxyTokenMount(conn, conn.Token, r.tm)
		if err != nil {
			logConnectionSkipped(conn, err)
			return
		}
		mount = m
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	names, err := proxy.RegisterMount(ctx, r.mcpServer, mount)
	if err != nil {
		logConnectionSkipped(conn, err)
		return
	}
	r.book.record(conn.Name, names, nil)
}

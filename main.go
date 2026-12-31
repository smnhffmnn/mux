package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/blob"
	"github.com/smnhffmnn/mux/internal/bridge"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/health"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/oauth"
	"github.com/smnhffmnn/mux/internal/provisioning"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/telemetry"
	"github.com/smnhffmnn/mux/internal/tools"
	"github.com/smnhffmnn/mux/internal/vault"
	"github.com/smnhffmnn/mux/internal/wireguard"
)

// mcpToolRegistry answers health's Registry from the live MCP server.
type mcpToolRegistry struct{ s *server.MCPServer }

func (r mcpToolRegistry) RegisteredToolNames() []string {
	tools := r.s.ListTools()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	return names
}

// processStart is when this process came up. The health report exposes uptime
// from it, which is what distinguishes "degraded because it is still starting"
// from "degraded and stuck".
var processStart = time.Now()

// mcpServerName is the name this instance reports over MCP, and the name a
// bridge requires its upstream to report. Shared so the two cannot drift.
const mcpServerName = "mux"

// Timeouts for probing an already-running instance. The first is short because
// it sits in the startup path of the calling MCP client and a closed port
// refuses immediately; the second gives a slow-but-live instance a real chance
// before we give up and build a second set of tunnels next to it.
const (
	stdioBridgeDialTimeout      = 3 * time.Second
	stdioBridgeRetryDialTimeout = 15 * time.Second
)

// dialUpstream probes for an instance already serving MCP at endpoint.
//
// A conclusive failure — nothing listening, or something that is not mux — is
// returned as-is so the caller runs standalone. A timeout is not conclusive:
// something holds the port but did not finish the handshake in time, and
// treating that as "nobody home" is the expensive mistake, because an owner
// that is merely slow (cold start, loaded machine, a keychain prompt) would end
// up with a second instance and duplicate tunnels beside it. That case gets one
// more attempt with a longer deadline.
func dialUpstream(endpoint string) (*bridge.Upstream, error) {
	opts := bridge.DialOptions{
		URL:              endpoint,
		ExpectServerName: mcpServerName,
		ClientName:       "mux-bridge",
		ClientVersion:    version,
	}

	ctx, cancel := context.WithTimeout(context.Background(), stdioBridgeDialTimeout)
	upstream, err := bridge.Dial(ctx, opts)
	cancel()
	// Check both shapes: the deadline may surface as context.DeadlineExceeded or,
	// once net/http has wrapped it, as an error that only reports Timeout().
	// Misclassifying here is not fatal — it just means falling back to standalone,
	// which is what happened before this retry existed.
	if err == nil || !(errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err)) {
		return upstream, err
	}

	logger.Warn("running instance did not answer in time, retrying before falling back",
		"endpoint", endpoint, "timeout", stdioBridgeDialTimeout)

	ctx, cancel = context.WithTimeout(context.Background(), stdioBridgeRetryDialTimeout)
	defer cancel()
	return bridge.Dial(ctx, opts)
}

func main() {
	// Subcommands are dispatched before anything else: before flag.Parse,
	// and before the look at stdin that decides between serving stdio and
	// serving HTTP. "mux logs" run from a script has a pipe for stdin, and
	// must print logs, not start an MCP server.
	// An empty first argument is no command: some clients are configured
	// with "args": [""] and mean none.
	if len(os.Args) > 1 && os.Args[1] != "" && !strings.HasPrefix(os.Args[1], "-") {
		switch os.Args[1] {
		case "git-credential":
			runGitCredential(os.Args[2:])
		case "activity":
			os.Exit(runActivityCommand(os.Args[2:], os.Stdout, os.Stderr))
		case "logs":
			os.Exit(runLogsCommand(os.Args[2:], os.Stdout, os.Stderr))
		default:
			// A typo must not start a second instance with tunnels of its
			// own next to the running one.
			fmt.Fprintf(os.Stderr, "mux: unknown command %q\n\nCommands: activity, logs, git-credential. Run mux --help for the options.\n", os.Args[1])
			os.Exit(2)
		}
		return
	}

	var (
		flagPort        int
		flagConfig      string
		flagVersion     bool
		flagHealthCheck bool
	)

	flag.IntVar(&flagPort, "port", 0, "HTTP port")
	flag.StringVar(&flagConfig, "config", "", "config file path")
	flag.BoolVar(&flagVersion, "version", false, "print version and exit")
	flag.BoolVar(&flagHealthCheck, "health-check", false, "probe a running instance's /health and exit 0 (ok) or 1 (degraded/unreachable)")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, `mux — MCP Unified Exchange

Single-binary MCP gateway for databases, APIs, and tunnels.
Provides Claude with unified access to configured connections
via the Model Context Protocol (MCP).

Usage:
  mux                          Start desktop app (GUI + MCP server)
  echo '...' | mux             Start in stdio mode (Claude Desktop)
  mux activity [options]       What agents did through mux: tool calls and
                               their operations (mux activity --help)
  mux logs [options]           What mux itself is doing: the diagnostic log
                               (mux logs --help)
  mux git-credential <op>      Git credential helper (get/store/erase)

Options:
  --config <path>    Config file (default: $XDG_CONFIG_HOME/mux/config.toml or ~/.config/mux/config.toml)
  --port <port>      MCP HTTP port (default: 7700)
  --version          Print version and exit
  --health-check     Probe a running instance's /health; exit 0 if ok, 1 if not

Transport modes:
  Desktop    Interactive terminal with display — launches GUI + HTTP server
  Headless   Interactive terminal, no display — HTTP server only (servers)
  Stdio      Piped input detected — MCP stdio transport (no UI; stdout carries
             the protocol, errors go to stderr, everything else to the log)

Stdio and a running instance:
  When another mux already serves MCP on the configured port, a stdio
  invocation relays to it instead of starting its own tunnels, vault and
  connections — only one instance per machine should own those. Control this
  with [server] stdio_proxy = "auto" (default) | "always" | "never".

More info: https://github.com/smnhffmnn/mux
`)
	}

	flag.Parse()

	// A word after the options is a command in the wrong place, or a typo.
	// Either way it must not start an instance.
	if rest := flag.Args(); len(rest) > 0 && rest[0] != "" {
		fmt.Fprintf(os.Stderr, "mux: unexpected argument %q — a command comes first (mux %s …), options have a leading dash. Run mux --help.\n", rest[0], rest[0])
		os.Exit(2)
	}

	if flagVersion {
		fmt.Printf("mux %s\n", version)
		os.Exit(0)
	}

	// --health-check probes a running instance and exits. It deliberately runs
	// before config load, logging setup and the legacy-dir migration: a
	// container health check fires every few seconds, and none of those
	// side effects belong in that loop. The port is resolved from the same
	// three sources the server itself uses, minus the config file.
	if flagHealthCheck {
		os.Exit(runHealthProbe(flagPort))
	}

	// Auto-detect transport mode: pipe = stdio, terminal = headless or desktop
	// Check EARLY before any log output: in stdio mode stdout belongs to the MCP
	// protocol, so the standard logger has to be silenced before it writes there.
	// Diagnostics still go to stderr, which the transport leaves free for them.
	fi, err := os.Stdin.Stat()
	useStdio := err == nil && fi != nil && (fi.Mode()&os.ModeCharDevice) == 0

	// In stdio mode stdout belongs to the MCP protocol, and stderr carries
	// errors only: the reason for a failed start has to reach the client
	// that launched mux, and nothing else should.
	if useStdio {
		logging.Quiet()
	}

	// One-time migration of pre-XDG installations (~/.mux → ~/.config/mux).
	// No-op on fresh installs and on Windows; logs and continues on failure.
	config.MigrateLegacyDir()

	// Open <log-dir>/mux.log. Every mode gets the file; desktop and headless
	// log to stderr alongside it. The level may be raised through the
	// environment before the configuration is read — which is what makes a
	// start that fails early debuggable.
	if level, err := logging.ParseLevel(os.Getenv(config.LogLevelEnv)); err == nil {
		logging.SetLevel(level)
	}
	logPath, logErr := logging.Setup(logging.Options{Dir: config.LogDir(), Stdio: useStdio, Format: os.Getenv(config.LogFormatEnv)})
	if logErr != nil {
		logger.Error("file logging unavailable", logging.Err(logErr))
	}

	mode := "desktop/headless"
	if useStdio {
		mode = "stdio"
	}
	cfgPath := flagConfig
	if cfgPath == "" {
		cfgPath = filepath.Join(config.Dir(), config.ConfigFileName)
	}
	logger.Info("starting", "version", version, "mode", mode, "config", cfgPath, "log", logPath)

	// Load configuration
	cfg, err := config.Load(flagConfig)
	if err != nil {
		logger.Error("configuration not loaded", "path", cfgPath, logging.Err(err))
		logging.Release()
		os.Exit(1)
	}
	applyLogConfig(cfg)

	if flagPort > 0 {
		cfg.Server.Port = flagPort
	}
	// Whether or not this process listens there: an instance of the same
	// installation does, and tools call neither.
	telemetry.SetOwnPort(cfg.Server.Port)

	// Warn about an unrecognized stdio_proxy value: it silently resolves to the
	// default, which is the opposite of what someone typing "nevr" or "of"
	// wanted.
	if raw := strings.TrimSpace(cfg.Server.StdioProxy); raw != "" {
		if effective := cfg.Server.EffectiveStdioProxy(); !strings.EqualFold(raw, effective) {
			logger.Warn("unknown stdio_proxy value, using the default", "value", raw, "using", effective)
		}
	}

	// --- Stdio bridge to an already-running instance ---
	// This has to sit ahead of provisioning, vault and tunnel startup, because
	// not doing any of that is the entire point: a second instance that builds
	// its own tunnels, vault and config view collides with the running one (see
	// internal/bridge for what breaks). Falls through to a full standalone
	// instance when nothing is serving locally.
	if useStdio && cfg.Server.EffectiveStdioProxy() != config.StdioProxyNever {
		endpoint := cfg.Server.MCPEndpoint()
		upstream, dialErr := dialUpstream(endpoint)

		switch {
		case dialErr == nil:
			info := upstream.ServerInfo()
			logger.Info("bridging stdio to the running instance", "endpoint", endpoint, "version", info.Version)
			if err := upstream.Serve(context.Background(), mcpServerName, version); err != nil {
				upstream.Close()
				// An error record reaches stderr in stdio mode too, so the
				// invoking MCP client surfaces it — the log file alone does
				// not help someone staring at a dead client.
				logger.Error("stdio bridge failed", logging.Err(err))
				os.Exit(1)
			}
			upstream.Close()
			return
		case cfg.Server.EffectiveStdioProxy() == config.StdioProxyAlways:
			logger.Error("stdio_proxy is \"always\" but no usable instance is serving",
				"endpoint", endpoint, logging.Err(dialErr))
			os.Exit(1)
		default:
			// Standalone means building our own tunnels, which is exactly the
			// collision the bridge exists to avoid — so say so plainly rather
			// than reporting it as routine.
			logger.Warn("no usable instance is serving, starting standalone with tunnels of its own",
				"endpoint", endpoint, logging.Err(dialErr))
		}
	}

	// Remote Provisioning: fetch tunnels + connections from each configured endpoint.
	// Errors on individual endpoints are logged and do not block startup.
	for i := range cfg.Provisioning {
		p := cfg.Provisioning[i]
		if !p.Enabled() {
			continue
		}
		label := p.Name
		if label == "" {
			label = "default"
		}
		provisioningLog.Info("fetching configuration", "provisioning", label, "endpoint", redact.RawURL(p.Endpoint))
		provCtx, provCancel := context.WithTimeout(context.Background(), 20*time.Second)
		provResp, provErr := provisioning.Fetch(provCtx, p.Endpoint, p.Token, config.InstanceIdentity())
		provCancel()
		if provErr != nil {
			// Without it the provisioned connections are missing until a
			// sync or a restart: someone has to look.
			provisioningLog.Error("provisioning failed, continuing without its connections", "provisioning", label, logging.Err(provErr))
			continue
		}
		cfg.SetProvisioned(p.Name, provResp.Tunnels, provResp.Connections)
		provisioningLog.Info("provisioned", "provisioning", label, "tunnels", len(provResp.Tunnels), "connections", len(provResp.Connections))
	}

	// --- Vault (encrypted secret store) ---
	var vlt *vault.Vault
	var waServer *vault.WebAuthnServer
	var approvalQueue *vault.ApprovalQueue

	if cfg.Vault.Enabled {
		var vaultOpts []vault.Option
		if cfg.Vault.InactivityTimeout != "" {
			d, err := time.ParseDuration(cfg.Vault.InactivityTimeout)
			if err != nil {
				vaultLog.Warn("invalid inactivity_timeout, using the default", "value", cfg.Vault.InactivityTimeout, logging.Err(err))
			} else {
				vaultOpts = append(vaultOpts, vault.WithInactivityTimeout(d))
			}
		}
		vlt = vault.New(vaultOpts...)

		if err := vlt.Load(); err != nil {
			vaultLog.Error("vault not loaded, continuing without it", logging.Err(err))
			vlt = nil
		} else {
			config.SetActiveVault(vlt)
			if cfg.Vault.Exclusive {
				config.SetVaultExclusive(true)
				vaultLog.Info("exclusive mode, secrets are kept in the vault only")
			} else {
				vaultLog.Warn("exclusive mode is off, secrets are also written to the plaintext secrets file")
			}
			vaultLog.Info("vault loaded", "state", vlt.State(), "secrets", vlt.Status().SecretCount)

			// WebAuthn server (only if RP ID is configured)
			if cfg.Vault.WebAuthnRPID != "" {
				wa, err := vault.NewWebAuthnServer(vault.WebAuthnConfig{
					RPID:          cfg.Vault.WebAuthnRPID,
					RPOrigins:     cfg.Vault.WebAuthnOrigins,
					RPDisplayName: "Mux Vault",
				}, vlt)
				if err != nil {
					vaultLog.Error("webauthn not available", logging.Err(err))
				} else {
					waServer = wa
					vaultLog.Info("webauthn enabled", "rp_id", cfg.Vault.WebAuthnRPID)
				}
			}

			// Approval queue + notifier(s)
			var notifiers []vault.Notifier
			tgToken, _ := config.GetSecret("vault-telegram-bot-token")
			tgChatID, _ := config.GetSecret("vault-telegram-chat-id")
			if tgToken != "" && tgChatID != "" {
				notifiers = append(notifiers, vault.NewTelegramNotifier(tgToken, tgChatID))
				vaultLog.Info("approval notifier configured", "channel", "telegram")
			}
			discordWebhook, _ := config.GetSecret("vault-discord-webhook")
			if discordWebhook != "" {
				notifiers = append(notifiers, vault.NewDiscordWebhookNotifier(discordWebhook))
				vaultLog.Info("approval notifier configured", "channel", "discord")
			}
			var notifier vault.Notifier
			if len(notifiers) > 0 {
				notifier = vault.NewMultiNotifier(notifiers...)
			} else {
				notifier = &vault.LogNotifier{}
			}

			baseURL := cfg.Vault.BaseURL
			if baseURL == "" {
				if cfg.Server.TLSCert != "" && cfg.Server.TLSKey != "" {
					baseURL = fmt.Sprintf("https://localhost:%d", cfg.Server.EffectiveTLSPort())
				} else {
					baseURL = fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
				}
			}
			approvalQueue = vault.NewApprovalQueue(notifier, baseURL)
			vaultLog.Debug("approval queue initialized")
		}
	}

	// Tunnels (WireGuard + SSH)
	wgMgr := wireguard.NewManager()
	defer wgMgr.Close()

	allTunnels := cfg.AllTunnels()

	// Start WireGuard tunnels
	var wgTunnels []config.TunnelConfig
	for _, t := range allTunnels {
		if !t.IsSSH() {
			wgTunnels = append(wgTunnels, t)
		}
	}
	if len(wgTunnels) > 0 {
		for name, err := range wgMgr.Start(wgTunnels) {
			logTunnelFailed(name, err)
		}
	}

	// Combined tunnel manager (WireGuard + SSH)
	tm := newTunnelManager(wgMgr)
	defer tm.Close()

	// Start SSH tunnels
	for name, err := range tm.StartSSH(allTunnels) {
		logTunnelFailed(name, err)
	}

	// The blob store moves files between the agent and mux (internal/blob).
	// It hangs off the HTTP listener, so a plain stdio instance — which has
	// none — runs without it and its tools fall back to local paths.
	var blobs *blob.Store
	if !useStdio {
		blobs = openBlobStore(cfg)
		tools.SetBlobStore(blobs)
		if blobs != nil {
			// A normal shutdown takes the blobs with it; after a crash the
			// next start reaps the directory.
			defer blobs.Close()
		}
	}

	// Build MCP instructions from connection descriptions
	instruction := "mux (MCP Unified Exchange) — a unified MCP gateway providing access to configured database and proxy connections."
	if blobs != nil {
		instruction += "\n\n" + blobs.Instructions()
	}
	for _, conn := range cfg.AllConnections() {
		instr := conn.Instructions
		if instr == "" {
			instr = tools.DefaultInstructions(conn)
		}
		if instr != "" {
			instruction += fmt.Sprintf("\n\n%s: %s", conn.Name, instr)
		}
	}

	// Activity journal and telemetry. From here on every tool call is
	// recorded; whatever ends the process calls obs.Shutdown first.
	obs := startObservability(cfg, useStdio)
	tools.SetActivityStore(obs.store)

	// Create MCP server. The telemetry middleware is the only one: it
	// records every call and recovers a panicking handler itself, with the
	// stack in the log.
	hooks := &server.Hooks{}
	hooks.AddOnError(telemetry.UnknownToolHook())
	s := server.NewMCPServer(mcpServerName, version,
		server.WithToolCapabilities(true),
		server.WithToolHandlerMiddleware(telemetry.ToolMiddleware()),
		server.WithHooks(hooks),
		server.WithInstructions(instruction),
	)

	// Register connections (with fail-closed tunnel logic). The book records
	// their tools, so the reloader below can remove them again.
	book := newToolBook()
	registerConnections(s, cfg, tm, book)

	// Register proxy mounts
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	registerProxies(ctx, s, cfg, tm, book)
	if blobs != nil {
		go blobs.Run(ctx.Done(), time.Minute)
	}

	// Wire up vault unlock → retry skipped connections
	if vlt != nil {
		vlt.SetOnUnlock(func() {
			retryAfterVaultUnlock(ctx, s, cfg, tm, book)
		})
	}

	// Always register the datetime tool
	tools.RegisterBuiltin(s, tools.DateTimeTool)

	// Register vault MCP tools (all modes)
	if vlt != nil {
		tools.RegisterBuiltin(s, tools.NewVaultTools(vlt, cfg).Tools()...)
	}

	// --- Stdio mode (Claude Desktop, piped stdin) ---
	if useStdio {
		logger.Info("serving stdio")
		registerConfigTools(s, cfg, tm, book)
		err := serveStdio(s,
			func() int { return len(obs.store.Running()) },
			func() { obs.Shutdown(stdioShutdownTimeout) })
		obs.Shutdown(stdioShutdownTimeout)
		if err != nil {
			logger.Error("stdio server failed", logging.Err(err))
			os.Exit(1)
		}
		return
	}

	// Detect display availability for GUI vs headless decision.
	// Config mode overrides auto-detection: "headless" forces HTTP-only, "desktop" forces GUI.
	var hasDisplay bool
	switch strings.ToLower(cfg.Server.Mode) {
	case "headless":
		hasDisplay = false
		logger.Info("mode forced by configuration", "mode", "headless")
	case "desktop":
		hasDisplay = true
		logger.Info("mode forced by configuration", "mode", "desktop")
	default:
		hasDisplay = runtime.GOOS == "darwin" || runtime.GOOS == "windows" ||
			os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
	}

	// --- Headless HTTP mode (no display server available) ---
	if !hasDisplay {
		logger.Info("serving headless")

		reloader := registerConfigTools(s, cfg, tm, book)
		hc := health.NewChecker(cfg, mcpToolRegistry{s}, tm, version, processStart)

		var vh *vault.VaultHandlers
		var tlsRoutes func(*http.ServeMux)
		if vlt != nil {
			vh = vault.NewVaultHandlers(vlt, waServer, approvalQueue)
			// TLS: vault only (SSH endpoints and OAuth are localhost-only).
			tlsRoutes = func(mux *http.ServeMux) { vh.Mount(mux) }
			vaultLog.Debug("vault endpoints mounted", "path", "/vault/*")

			// Credential socket for git credential helper (Unix domain socket, localhost-only)
			credSock := vault.NewCredentialSocket(vlt, gitHostsFromConfig(cfg))
			go func() {
				if err := credSock.Listen(); err != nil {
					vaultLog.Error("credential socket failed", logging.Err(err))
				}
			}()
			defer credSock.Close()
		}
		servers := startHTTPServer(s, cfg, hc, headlessLocalRoutes(cfg, reloader, vh, obs), tlsRoutes)

		// Block until SIGINT/SIGTERM
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		logger.Info("shutting down")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := servers.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown did not finish in time", logging.Err(err))
		}
		obs.Shutdown(serverShutdownTimeout)
		cancel()
		return
	}

	// --- Desktop mode (Wails v3 + MCP HTTP) ---
	runDesktop(s, cfg, tm, book, ctx, cancel, vlt, waServer, approvalQueue, obs)
}

// openBlobStore opens the temporary file store under the state directory
// with the limits of [blobs]. A failure is logged and leaves mux without a
// store: every file tool then needs a local path, and says so.
func openBlobStore(cfg *config.Config) *blob.Store {
	opts := blob.Options{BaseURL: fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)}
	var err error
	if opts.TTL, err = cfg.Blobs.EffectiveTTL(); err != nil {
		blobLog.Warn("invalid ttl, using the default", logging.Err(err), "default", blob.DefaultTTL)
	}
	if opts.MaxTotal, err = cfg.Blobs.EffectiveMaxTotal(); err != nil {
		blobLog.Warn("invalid max_total, using the default", logging.Err(err), "default", blob.FormatSize(blob.DefaultMaxTotal))
	}
	if opts.MaxBlob, err = cfg.Blobs.EffectiveMaxBlob(); err != nil {
		blobLog.Warn("invalid max_blob, using the default", logging.Err(err), "default", blob.FormatSize(blob.DefaultMaxBlob))
	}
	dir := filepath.Join(config.StateDir(), "blobs")
	store, err := blob.Open(dir, opts)
	if err != nil {
		blobLog.Error("blob store unavailable, file tools need local paths", logging.Err(err))
		return nil
	}
	blobLog.Info("blob store opened", "path", store.Dir(), "ttl", blob.FormatDuration(store.TTL()),
		"max_total", blob.FormatSize(store.MaxTotal()), "max_blob", blob.FormatSize(store.MaxBlob()))
	return store
}

// headlessLocalRoutes assembles the routes of the loopback HTTP server in
// headless mode: the OAuth endpoints, the activity and log endpoints and,
// with a vault, its handlers and SSH endpoints. vh is nil without a vault.
// r is the reloader that mounts a proxy once its OAuth flow has completed.
//
// The OAuth flow lives in internal/oauth and is part of every build, notray
// builds included: without a UI, GET /oauth/start?connection=<name> is the
// only way to authorize an OAuth proxy, and a notray binary had no such route
// while the flow lived in the tag-guarded app.go. The routes stay on the
// loopback server because the redirect_uri is always localhost.
//
// A function of its own so a test can build the route set of a notray binary
// without starting headless mode.
func headlessLocalRoutes(cfg *config.Config, r tools.ToolReloader, vh *vault.VaultHandlers, obs *observability) func(*http.ServeMux) {
	oauthMgr := oauth.NewManager(cfg, cfg.Server.Port, oauthAuthorizedReload(cfg, r))
	return func(mux *http.ServeMux) {
		if vh != nil {
			vh.Mount(mux)
			vh.MountSSH(mux)
		}
		obs.Mount(mux)
		oauthMgr.Routes(mux)
	}
}

// gitHostsFromConfig extracts git connection configs for the credential socket.
func gitHostsFromConfig(cfg *config.Config) []vault.GitHost {
	var hosts []vault.GitHost
	for _, c := range cfg.AllConnections() {
		if c.Type == config.TypeGit && c.Host != "" && c.User != "" {
			hosts = append(hosts, vault.GitHost{
				Host:      c.Host,
				Username:  c.User,
				SecretKey: c.Name + "-token",
			})
		}
	}
	return hosts
}

// registerConfigTools creates a simpleReloader, registers the config
// management tools on the MCP server and returns the reloader, so other
// paths that mount or unmount connections at runtime share its bookkeeping.
func registerConfigTools(s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook) *simpleReloader {
	reloader := newSimpleReloader(s, cfg, tm, book)
	tools.RegisterBuiltin(s, tools.NewConfigTools(cfg, reloader).Tools()...)
	return reloader
}

// runHealthProbe queries a running instance's /health and returns the process
// exit code: 0 when the instance reports ok, 1 for anything else — degraded,
// not listening, or an answer that is not a health report.
//
// It exists so a container image without a shell or curl (distroless) can still
// declare HEALTHCHECK ["/mux", "--health-check"].
func runHealthProbe(flagPort int) int {
	port := flagPort
	if port == 0 {
		if v := os.Getenv("MUX_PORT"); v != "" {
			if p, err := strconv.Atoi(v); err == nil {
				port = p
			}
		}
	}
	if port == 0 {
		port = config.DefaultPort
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "health: %v\n", err)
		return 1
	}
	defer resp.Body.Close()

	var rep health.Report
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		fmt.Fprintf(os.Stderr, "health: unreadable response from %s: %v\n", url, err)
		return 1
	}

	if rep.Status == health.StatusOK {
		fmt.Printf("ok — %d connections registered\n", len(rep.Connections))
		return 0
	}
	// The problems are the whole point of the probe: without them the operator
	// sees an exit code and has to go read logs to learn what is missing.
	for _, p := range rep.Problems {
		fmt.Fprintf(os.Stderr, "health: %s\n", p)
	}
	return 1
}

// httpServers holds one or two HTTP servers for coordinated shutdown.
type httpServers struct {
	http  *http.Server // always present: plain HTTP on localhost
	https *http.Server // nil when TLS is not configured
}

// Shutdown gracefully shuts down all servers in parallel. It returns once
// every server is down, or ctx expires; the error then names the server
// that did not finish in time. The MCP notification streams end at the
// first Shutdown call (see endStreamsOnShutdown), so what the deadline
// covers is tool calls still running: they get until ctx expires to finish
// and deliver their result, and an error here means one of them did not.
func (s *httpServers) Shutdown(ctx context.Context) error {
	var wg sync.WaitGroup
	var httpErr, httpsErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.http.Shutdown(ctx); err != nil {
			httpErr = fmt.Errorf("HTTP: %w", err)
		}
	}()
	if s.https != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.https.Shutdown(ctx); err != nil {
				httpsErr = fmt.Errorf("HTTPS: %w", err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(httpErr, httpsErr)
}

// endStreamsOnShutdown ends the MCP notification streams once shutdown is
// cancelled and leaves every other request alone.
//
// http.Server.Shutdown closes the listeners and the idle connections and
// then waits for the active ones — but it never cancels a running
// handler's context. The notification stream (GET /mcp) is such a handler:
// mcp-go blocks on r.Context().Done() for the life of the session, so that
// connection never went idle and every Ctrl-C sat out the full shutdown
// deadline before exiting with "HTTP shutdown error: context deadline
// exceeded". A GET therefore runs on a request context that is cancelled
// together with shutdown: the stream returns, the connection goes idle,
// Shutdown closes it.
//
// A POST carries a tool call, and a tool call may be writing somewhere
// remote. It keeps the plain connection context so it can finish and
// deliver its result inside the callers' deadline instead of being cut off
// the moment the stop begins; a call that outlives the deadline is what the
// deadline is for.
func endStreamsOnShutdown(h http.Handler, shutdown context.Context) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			h.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		// Cancel with shutdown; unhook when the request ends, so streams that
		// closed on their own leave nothing behind on the shutdown context.
		defer context.AfterFunc(shutdown, cancel)()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

// startHTTPServer creates and starts the MCP HTTP server(s).
//
// Plain HTTP always listens on localhost:port for local MCP clients (including /mcp).
// When TLS is configured, a second HTTPS server listens on 0.0.0.0:tls_port
// for external endpoints (reachable via Tailscale/LAN). /mcp is NOT exposed externally.
//
// localRoutes are mounted on the HTTP server (localhost only).
// tlsRoutes are mounted on the HTTPS server (all interfaces). May be nil.
//
// hc, when non-nil, mounts GET /health on the plain HTTP server only. It stays
// off the TLS listener deliberately: the report names every configured
// connection, and that listener faces the network while this one does not.
// A container health check runs inside the container and reaches loopback.
func startHTTPServer(s *server.MCPServer, cfg *config.Config, hc *health.Checker, localRoutes, tlsRoutes func(*http.ServeMux)) *httpServers {
	httpMux := http.NewServeMux()

	// The first Shutdown cancels streamCtx and with it every open
	// notification stream; see endStreamsOnShutdown for why only those.
	streamCtx, cancelStreams := context.WithCancel(context.Background())
	mcpHandler := server.NewStreamableHTTPServer(s)
	// A page in a browser is not an MCP client: one that was rebound to
	// this address would otherwise have every tool.
	httpMux.Handle("/mcp", blob.PageGuard(endStreamsOnShutdown(mcpHandler, streamCtx)))

	if hc != nil {
		hc.Mount(httpMux)
	}
	// /blob sits here with /health: loopback only, same trust boundary as
	// /mcp, in headless and desktop mode alike.
	tools.MountBlobRoutes(httpMux)

	if localRoutes != nil {
		localRoutes(httpMux)
	}

	timeouts := func() (time.Duration, time.Duration, time.Duration) {
		return 10 * time.Second, 30 * time.Second, 60 * time.Second
	}

	// Plain HTTP: always localhost-only (MCP + local routes).
	//
	// Read and write deadlines are deliberately off here, unlike on the TLS
	// server. Both are absolute from the start of the request, and MCP does not
	// fit that shape: a tool call can legitimately run for minutes (a crawl, a
	// browser agent), and the notification stream is a GET that stays open for
	// the life of the session. A 60s write deadline silently killed both. This
	// listener is bound to loopback, and ReadHeaderTimeout still bounds a client
	// that connects and then dawdles over its headers.
	httpAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port)
	rht, _, _ := timeouts()
	httpSrv := &http.Server{
		Addr:              httpAddr,
		Handler:           httpMux,
		ReadHeaderTimeout: rht,
		MaxHeaderBytes:    1 << 20,
	}
	httpSrv.RegisterOnShutdown(cancelStreams)
	go func() {
		logger.Info("http server starting", "address", httpAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server failed", "address", httpAddr, logging.Err(err))
			p, _ := os.FindProcess(os.Getpid())
			p.Signal(syscall.SIGTERM)
		}
	}()
	logger.Info("mcp endpoint ready", "url", fmt.Sprintf("http://localhost:%d/mcp", cfg.Server.Port))

	servers := &httpServers{http: httpSrv}

	// HTTPS: only when TLS is configured, on all interfaces.
	// Separate mux with tlsRoutes only — /mcp is NOT exposed.
	if cfg.Server.TLSCert != "" && cfg.Server.TLSKey != "" {
		tlsPort := cfg.Server.EffectiveTLSPort()

		httpsMux := http.NewServeMux()
		if tlsRoutes != nil {
			tlsRoutes(httpsMux)
		}

		httpsAddr := fmt.Sprintf(":%d", tlsPort)
		rht, rt, wt := timeouts()
		httpsSrv := &http.Server{
			Addr:              httpsAddr,
			Handler:           httpsMux,
			ReadHeaderTimeout: rht,
			ReadTimeout:       rt,
			WriteTimeout:      wt,
			MaxHeaderBytes:    1 << 20,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
		httpsSrv.RegisterOnShutdown(cancelStreams)
		go func() {
			certPath := config.ExpandHome(cfg.Server.TLSCert)
			keyPath := config.ExpandHome(cfg.Server.TLSKey)
			logger.Info("https server starting", "address", httpsAddr)
			if err := httpsSrv.ListenAndServeTLS(certPath, keyPath); err != nil && err != http.ErrServerClosed {
				logger.Error("https server failed", "address", httpsAddr, logging.Err(err))
				p, _ := os.FindProcess(os.Getpid())
				p.Signal(syscall.SIGTERM)
			}
		}()
		servers.https = httpsSrv
	}

	return servers
}

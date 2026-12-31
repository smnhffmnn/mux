# mux

Single-binary MCP gateway for databases, APIs, and tunnels.

## What is mux?

mux is a [Model Context Protocol](https://modelcontextprotocol.io) gateway that gives AI agents unified access to databases, upstream MCP servers, and API services through one endpoint. It connects to private networks via built-in WireGuard tunnels (no root required), runs as a desktop app with system tray or headless for servers and CI, and stores secrets in an encrypted vault or your OS keychain. No Docker, no Python, no runtime dependencies.

## Features

- **Databases** -- MariaDB, PostgreSQL, ClickHouse with schema introspection and query tools; Meilisearch full-text search
- **MCP Proxy** -- forward tool calls to upstream MCP servers with Bearer, HTTP Basic, custom-header, or OAuth auth, optionally routed through a tunnel (YouTrack, Sentry, Notion, Asana MCP, Netdata, or any MCP endpoint)
- **API Integrations** -- Microsoft Graph (mail, calendar, SharePoint), Google Workspace (Drive, Docs, Sheets, Gmail, Calendar, Tasks), Google Tag Manager, Google Gemini, OpenAI, ElevenLabs, Brave Search, Firecrawl, Hyperbrowser (stealth browser), fal.ai (async inference queue), Higgsfield (image/video generation via its hosted MCP), Recraft + Ideogram (image generation), Asana, YouTrack (REST: issues, comments, change history, attachments, agile boards, administration), IMAP mail (conversations in every folder, attachments, archive/move, folder management, drafts with attachments — with optional SMTP sending), Supabase (Management API: Edge Functions deployed from a checkout — a tree blob or a local path — with the CLI's file set, database migrations from the checkout, secrets, SQL, logs), Nylas mail (Gmail, Microsoft 365 and IMAP behind one type — conversations with ball position, archive/move, drafts and sending; one mailbox per connection, or every grant of the application with grant, connector and webhook administration), bunq (bank accounts, payments, events and statements behind the bunq public API — the way in with RSA key, installation, device and session done by mux; money moves only as a draft the owner accepts in the app), Hetzner Cloud (one project behind the Cloud API: servers, volumes, networks, firewalls, IPs, load balancers, images, server types with prices and availability, actions, metrics, DNS zones and record sets — a resource registry checked against Hetzner's OpenAPI document; read-only, lifecycle and protected-resource guards in code)
- **Generic HTTP** -- connect any REST API with token auth (Bearer or Basic) or as a Google service account (Search Console, Google Ads and other Google APIs), custom headers, file output and multipart file upload
- **Blobs** -- files between the agent and mux without a shared disk: upload to `POST /blob` and pass `blob:<id>` where a tool takes a file or a directory tree; results that carry a file name a blob to fetch instead of a path, and oversized responses are kept whole instead of cut off
- **SSH Hosts** -- run commands and copy files on remote hosts with the key held by mux (or the user's ssh-agent): arguments as a list, allow/deny lists per host, read-only mode, pinned host keys, every operation recorded and served on `/audit/ssh`
- **Activity and Logs** -- every tool call is recorded with its arguments (summarized, secrets left out), outcome and the requests, statements and commands it led to; `mux activity` and `mux logs` on the command line, an Activity and a Log view in the desktop app, loopback endpoints for scripts; structured diagnostic log; optional export to an OpenTelemetry collector (OTLP)
- **Git Credentials** -- serve PATs from the secret store to git via `mux git-credential`
- **WireGuard and SSH Tunnels** -- reach databases on private networks through userspace WireGuard (no root, no VPN client) or port forwarding over SSH (passphrase-protected keys and ssh-agent supported)
- **Remote Provisioning** -- centrally manage connections and tunnels for your team from one or more HTTP endpoints (configure multiple `[[provisioning]]` blocks to combine sources)
- **Two Transports, Three Modes** -- stdio (Claude Desktop) and Streamable HTTP (`/mcp`), with auto-detection of desktop, headless, and stdio modes
- **Desktop App** -- Wails v3 + Svelte 5 with system tray, web UI, OAuth flows, and connection testing
- **Encrypted Vault** -- hardware-security-grade secret storage with AES-256-GCM, Argon2id key derivation, inactivity auto-lock, and WebAuthn/FIDO2 unlock (FaceID, YubiKey)
- **OS Keychain** -- alternative secret storage via macOS Keychain, GNOME Keyring, or Windows Credential Manager
- **Approval Flow** -- human-in-the-loop approval for privileged agent actions (git push, etc.) with configurable notifications (Telegram, Discord) and browser-based WebAuthn approval page
- **Dynamic Config** -- add, remove, and manage connections at runtime via MCP tools
- **Cross-Platform** -- macOS, Linux, Windows (amd64 + arm64)

## Installation

### Homebrew (macOS)

```bash
brew tap smnhffmnn/tap
brew install mux                # CLI only
brew install --cask mux         # Desktop app (installs to /Applications)
```

> **macOS Gatekeeper:** The app is signed ad-hoc (no Developer ID, not notarized), so Gatekeeper blocks the first launch of a downloaded copy. Fix with:
> ```bash
> xattr -cr /Applications/mux.app
> ```
>
> **Local network:** the first time mux connects to a host on your LAN (Proxmox, Home Assistant, a NAS), macOS asks once for Local Network access. Without that permission every LAN dial fails with `connect: no route to host` while loopback and internet hosts keep working; the permission can be changed later in the system's privacy settings.

### GitHub Releases

Download the latest binary from [Releases](https://github.com/smnhffmnn/mux/releases).

### Build from Source

```bash
# Headless (all platforms, no CGO required)
git clone https://github.com/smnhffmnn/mux.git
cd mux && CGO_ENABLED=0 go build -tags notray -ldflags "-s -w" -o mux .

# Desktop (macOS, requires CGO + Wails v3)
make build
```

## Quick Start

Create `~/.config/mux/config.toml` (Windows: `%USERPROFILE%\.mux\config.toml`):

```toml
[[connections]]
name = "mydb"
type = "mariadb"
host = "localhost"
port = 3306
user = "root"
database = "myapp"
```

Run mux:

```bash
mux
```

mux auto-detects the mode: piped stdin = stdio mode, no display = headless HTTP server, terminal with display = desktop app + HTTP server on port 7700.

Set the database password (via your MCP client or the web UI):

```
secret_set key=mydb-password value=<your-password>
```

## Usage

### Connecting to mux

mux exposes two MCP transports:

| Transport | Endpoint | Use case |
|-----------|----------|----------|
| **Stdio** | Automatic when launched as subprocess | Clients that spawn mux themselves (Claude Desktop, Cursor) |
| **Streamable HTTP** | `http://localhost:<port>/mcp` | Clients that connect to a running mux instance (Claude Code, other HTTP-capable clients) |

mux auto-detects the transport: if stdin is piped, it runs in stdio mode. Otherwise it starts the HTTP server (desktop or headless, depending on whether a display is available).

Only one instance per machine should own the tunnels, the config file and the vault. When a stdio invocation finds an instance already serving on the configured port, it bridges to it rather than building its own — several instances with their own copies collide with each other (see [Running more than one instance](docs/configuration.md#running-more-than-one-instance)). Tool names and instructions pass through unchanged, so clients see the same surface either way. Configurable via `[server] stdio_proxy`.

### Claude Desktop

Add to your `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "mux": {
      "command": "mux"
    }
  }
}
```

Claude Desktop spawns mux as a subprocess with piped stdin/stdout — stdio mode is detected automatically.

### Claude Code

Add to your project's `.mcp.json`:

```json
{
  "mcpServers": {
    "mux": {
      "type": "http",
      "url": "http://localhost:7700/mcp"
    }
  }
}
```

This connects to a running mux instance. Start mux separately (desktop or headless) before using Claude Code.

### Other MCP Clients

Any MCP client that supports **Streamable HTTP** can connect to `http://localhost:<port>/mcp` while mux is running. Clients that only support **stdio** (like Claude Desktop) can launch mux as a subprocess — no flags needed, the transport is auto-detected.

### Desktop Mode

Run `mux` from a terminal. A system tray icon appears (macOS) and the web UI is available at `http://localhost:7700/ui`. Use the web UI to manage connections, test them, configure OAuth flows, and set up remote provisioning.

### Headless Mode

On servers without a display (no `DISPLAY` or `WAYLAND_DISPLAY`), mux automatically starts in headless HTTP mode -- no flags needed:

```bash
mux                                        # auto-detects headless
mux --port 8080 --config ./my-config.toml  # custom port and config
```

OAuth proxy connections (Sentry, Notion, Asana MCP, …) are authorized from a browser: open `http://localhost:7700/oauth/start?connection=<name>`. mux redirects to the provider, the provider redirects back to `/oauth/callback` on the same port, the token is stored, and the connection's tools appear without a restart. Until then `/health` lists the connection as `awaiting oauth login`.

## Configuration

Config file: `~/.config/mux/config.toml` (respects `$XDG_CONFIG_HOME`; Windows: `%USERPROFILE%\.mux\config.toml`. Pre-XDG installations at `~/.mux` are migrated automatically.)

Connection settings are loaded with this priority (highest wins): **Environment variables > TOML file > Defaults**

Secrets (passwords, tokens, keys) have their own resolution chain: **Encrypted Vault > OS Keychain > File fallback** (`secrets.toml` next to the config file)

```toml
[server]
port = 7700

[[connections]]
name = "production"
type = "postgresql"
host = "10.100.0.5"
port = 5432
user = "readonly"
database = "production"
read_only = true
tunnel = "office-vpn"
instructions = "Production database. Read-only access."
# Password stored as secret (key: "production-password")

[[connections]]
name = "youtrack"
type = "proxy"
url = "https://instance.myjetbrains.com/mcp"
# Token stored as secret (key: "youtrack-token")

[[connections]]
name = "web01"
type = "ssh"
host = "web01.internal.example.com"
user = "deploy"
read_only = true                      # built-in list of reading commands, no upload
host_key = "ssh-ed25519 AAAAC3…"      # pinned; otherwise known_hosts decides
# Private key stored as secret (key: "web01-private-key")

[[tunnels]]
name = "office-vpn"
peer_public_key = "xTIBA5rboUvnH4htodjb6e697QjLERt1NAB4mZqp8Dg="
peer_endpoint = "vpn.example.com:51820"
allowed_ips = "10.100.0.0/16"
tunnel_address = "10.100.0.42/32"
dns = "10.100.0.1"
# Private key stored as secret (key: "tunnel-office-vpn-private-key")
```

See [docs/configuration.md](docs/configuration.md) for the full reference.

## Vault (Encrypted Secret Store)

The vault encrypts all secrets at rest using AES-256-GCM with Argon2id key derivation. Secrets are only accessible in memory while the vault is unlocked, and automatically wiped after a configurable inactivity timeout. The vault is the recommended secret backend for headless deployments; without it, mux falls back to the OS keychain or a plaintext `secrets.toml` file.

### Setup

```toml
[server]
port = 7700                        # HTTP (localhost only, for MCP clients)
tls_cert = "/path/to/cert.pem"    # enables HTTPS server for WebAuthn/Vault
tls_key = "/path/to/key.pem"
tls_port = 7701                    # HTTPS port (default: port + 1), all interfaces

[vault]
enabled = true
exclusive = true                   # secrets only in vault, not in legacy keyring/file
inactivity_timeout = "30m"
webauthn_rp_id = "mux.example.com"
webauthn_origins = ["https://mux.example.com:7701"]
base_url = "https://mux.example.com:7701"
```

The dual-port architecture keeps MCP clients (`.mcp.json`) on plain HTTP localhost — unchanged across machines. The HTTPS port is only needed for browser-based WebAuthn and Vault unlock, reachable via Tailscale or LAN.

### Unlock Methods

1. **Passphrase** -- via MCP tool `vault_unlock` or `POST /vault/unlock`
2. **WebAuthn/FIDO2** -- via browser (FaceID, YubiKey) at `POST /vault/webauthn/login/*`

### MCP Tools

| Tool | Description |
|------|-------------|
| `vault_status` | Show vault state, secret count, credential info, remaining lock time |
| `vault_init` | Initialize vault with a passphrase (creates `vault.json` + `vault.key` in the config directory) |
| `vault_unlock` | Unlock with passphrase |
| `vault_lock` | Lock immediately (wipes DEK from memory) |
| `vault_migrate` | Migrate existing secrets from keychain/file into the encrypted vault |

### Approval Flow

The approval flow requires the vault to be enabled. When agents need to perform privileged actions (e.g., `git push`), the approval system creates a request, notifies the user via configured notification channels, and blocks until the user approves via WebAuthn in their browser.

```
Agent wants to push → POST /vault/approval → Notification sent
→ User opens approval link on phone → FaceID/YubiKey → Approved → Agent proceeds
```

Configure notification channels via secrets (one or both):
```
# Telegram Bot API:
secret_set key=vault-telegram-bot-token value=<bot-token>
secret_set key=vault-telegram-chat-id value=<chat-id>

# Discord Webhook:
secret_set key=vault-discord-webhook value=https://discord.com/api/webhooks/...
```

If multiple channels are configured, notifications are sent to all of them. If none are configured, approval requests are written to the log (and to stderr, except in a stdio instance).

A PreToolUse hook script for Claude Code is included at `scripts/approval-hook.sh`.

### HTTP API

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/vault/status` | GET | Vault state |
| `/vault/init` | POST | Initialize vault |
| `/vault/unlock` | POST | Unlock with passphrase (rate-limited) |
| `/vault/lock` | POST | Lock vault |
| `/vault/migrate` | POST | Bulk migrate secrets |
| `/vault/webauthn/register/begin` | POST | Start credential registration |
| `/vault/webauthn/register/finish` | POST | Complete registration |
| `/vault/webauthn/login/begin` | POST | Start authentication |
| `/vault/webauthn/login/finish` | POST | Complete authentication (returns session token) |
| `/vault/webauthn/credentials` | GET | List registered credentials |
| `/vault/approval` | POST | Create approval request |
| `/vault/approval/{id}` | GET | Check approval status |
| `/vault/approval/{id}/grant` | POST | Grant (requires session token) |
| `/vault/approval/{id}/deny` | POST | Deny |
| `/vault/approve/{id}` | GET | Approval page (HTML) |
| `/vault/approvals` | GET | List pending approvals |

## Documentation

| Document | Description |
|----------|-------------|
| [Configuration](docs/configuration.md) | Complete TOML reference, environment variables, keychain conventions |
| [Connections](docs/connections.md) | Every connection type with fields, examples, and exposed MCP tools |
| [Blobs](docs/blobs.md) | The temporary file store: routes, `blob:<id>` and `output_file = "blob"`, lifetime, trees |
| [Observability](docs/observability.md) | The activity journal and the diagnostic log: what is recorded, `mux activity` and `mux logs`, OpenTelemetry export, the rules for code; [why it is built this way](docs/design-observability.md) |
| [Tunnels](docs/tunnels.md) | WireGuard and SSH tunnel architecture, configuration, fail-closed logic |
| [Provisioning](docs/provisioning.md) | Remote provisioning API contract, JSON schema, server examples |
| [Deployment](docs/deployment.md) | Building, cross-compilation, systemd, Docker, CI/CD |

## License

[MIT](LICENSE)

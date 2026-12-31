# Contributing to mux

Thank you for your interest in contributing! This document provides guidelines for contributing to mux.

## Development Setup

### Prerequisites

- Go 1.26+ (check `go.mod` for the exact version)
- Node.js 22+ (for the desktop frontend)
- Make

### Building

```bash
# Headless binary (servers, CI)
CGO_ENABLED=0 go build -tags notray -ldflags "-s -w" -o mux .

# Desktop app (macOS, Windows — requires CGO + Wails v3)
make build

# Run tests
go test -tags notray ./...
```

### Project Structure

```
internal/
├── blob/       # Temporary file store on the loopback listener (/blob routes, trees, caps)
├── bridge/     # stdio↔HTTP relay to an already-running instance
├── config/     # Configuration loading, secret management, keychain
├── health/     # /health report: provisioning, tunnels, registered connections
├── activity/   # The activity journal: one record per tool call, its store and its readers
├── journal/    # JSON Lines files shared by several processes: append, rotation, reverse read, follow
├── logging/    # The diagnostic log: slog handler, sinks (file, stderr), reading the log file
├── oauth/      # Browser-based OAuth 2.0 flow for proxy connections (discovery, PKCE, /oauth/* routes)
├── provisioning/ # Remote provisioning client
├── proxy/      # MCP proxy mounts (OAuth, bearer token)
├── sshclient/  # SSH client for the ssh connection type (auth, host keys)
├── telemetry/  # OpenTelemetry instrumentation: tool call middleware, operations, argument summary, OTLP export
├── redact/     # What turns text from outside into text for a record: credentials, URLs, SQL, command lines
├── tools/      # MCP tool implementations (DB, API, config management)
├── tunnel/     # SSH tunnel transport
├── vault/      # Encrypted secret store, WebAuthn, approval flow
└── wireguard/  # WireGuard tunnel manager

frontend/       # Svelte desktop UI (Wails v3)
main.go         # Entry point, transport detection, server startup
register.go     # Connection registration and hot-reload
```

## Adding a New Connection Type

1. Add a `Type<Name>` constant in `internal/config/identifiers.go` (the wire-format string is the constant's value)
2. Add the type to `AllTypes` in `internal/config/types.go` using the new constant
3. Create a tool file in `internal/tools/` (see existing ones as examples); every `ToolDef` declares `Access`, and the type's HTTP client is built on `telemetry.Transport` (see [docs/observability.md](docs/observability.md#rules-for-code))
4. Add a case in `tools.RegisterConnection()` in `internal/tools/tools.go`
5. Add a TOML example in `config.example.toml`
6. Document in `docs/connections.md`
7. Create a setup guide in `docs/setup/<type>.md` — it is embedded into the binary and shown in the Add-Connection dialog
8. Add the type to the Features list in `README.md`

## Pull Requests

- Target the `main` branch
- Keep PRs focused — one feature or fix per PR
- Include a clear description of what changed and why
- Ensure `go test -tags notray ./...` passes
- Follow existing code style (run `gofmt`)

## Code Style

- Standard Go formatting (`gofmt`)
- Error wrapping with `%w` for context
- Logging through `log/slog` with the component's logger (`logging.For("component")`): a constant message, everything that varies as attributes — see the rules in [docs/observability.md](docs/observability.md#rules-for-code)
- Every tool declares its access (`ToolDef.Access`); HTTP clients are built on `telemetry.Transport`; guards refuse with `telemetry.Refuse`
- Mutex discipline: document what each mutex protects
- No `panic` in library code — return errors

## Reporting Issues

- Use GitHub Issues for bug reports and feature requests
- For security vulnerabilities, see [SECURITY.md](SECURITY.md)

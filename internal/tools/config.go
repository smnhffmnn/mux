package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/proxy"
	"github.com/smnhffmnn/mux/internal/sshclient"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// ToolReloader triggers hot-reload of MCP tools when connections change.
type ToolReloader interface {
	ReloadConnection(conn config.Connection)
	UnloadConnection(name string)
}

// ConfigTools holds MCP tools for querying and managing mux connections and secrets.
type ConfigTools struct {
	cfg      *config.Config
	reloader ToolReloader
}

// NewConfigTools creates the config management tool set.
// The reloader is called when connections are added, deleted, or become enabled via secret_set.
// Pass nil if hot-reload is not needed.
func NewConfigTools(cfg *config.Config, reloader ToolReloader) *ConfigTools {
	return &ConfigTools{cfg: cfg, reloader: reloader}
}

// Tools returns all config management tool definitions.
func (ct *ConfigTools) Tools() []ToolDef {
	return []ToolDef{
		ct.typeListTool(),
		ct.connectionListTool(),
		ct.connectionAddTool(),
		ct.connectionDeleteTool(),
		ct.tunnelAddTool(),
		ct.tunnelDeleteTool(),
		ct.secretSetTool(),
		ct.secretCheckTool(),
		ct.provisioningSetTool(),
	}
}

// --- Tool definitions ---

func (ct *ConfigTools) typeListTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("type_list",
			mcp.WithDescription("List all available connection types with their required fields."),
		),
		Handler: ct.handleTypeList,
		Access:  AccessRead,
	}
}

func (ct *ConfigTools) connectionListTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("connection_list",
			mcp.WithDescription("List all mux connections and tunnels. Shows type, source, and whether secrets are set — never the secret values themselves."),
		),
		Handler: ct.handleConnectionList,
		Access:  AccessRead,
	}
}

func (ct *ConfigTools) connectionAddTool() ToolDef {
	// Build type list dynamically from config.AllTypes
	var typeNames []string
	for _, td := range config.AllTypes {
		typeNames = append(typeNames, td.Type)
	}
	sort.Strings(typeNames)
	typeDesc := "Connection type: " + strings.Join(typeNames, ", ") + "."

	return ToolDef{
		Tool: mcp.NewTool("connection_add",
			mcp.WithDescription("Add a new connection. After creating, use secret_set to store the API key or password."),
			mcp.WithString("name", mcp.Required(),
				mcp.Description("Connection name (lowercase, hyphens allowed, e.g. 'my-firecrawl')."),
			),
			mcp.WithString("type", mcp.Required(),
				mcp.Description(typeDesc),
			),
			mcp.WithString("url",
				mcp.Description("URL for the connection (required for proxy/http/api types, optional for types with defaults like firecrawl/brave; bunq: https://api.bunq.com by default, https://public-api.sandbox.bunq.com for the sandbox; hetzner-cloud: https://api.hetzner.cloud by default)."),
			),
			mcp.WithString("host",
				mcp.Description("Host (for mariadb, postgresql, clickhouse, imap, meilisearch, ssh)."),
			),
			mcp.WithNumber("port",
				mcp.Description("Port (defaults applied per type if omitted; ssh: 22)."),
			),
			mcp.WithString("user",
				mcp.Description("User (for mariadb, postgresql, clickhouse, imap, git, ssh; nylas: the mailbox address — with grant_id the account's own address, without it the address mux looks the grant up by; both empty: application mode)."),
			),
			mcp.WithString("database",
				mcp.Description("Database name (for mariadb, postgresql, clickhouse)."),
			),
			mcp.WithString("tunnel",
				mcp.Description("Name of a tunnel (WireGuard or SSH) to route this connection through."),
			),
			mcp.WithString("instructions",
				mcp.Description("Instructions for AI agents describing when/how to use this connection."),
			),
			mcp.WithString("token_header",
				mcp.Description("Custom header name for the API token, sent verbatim (http and proxy types), e.g. 'x-goog-api-key'. Default: sends as 'Authorization: Bearer {token}'."),
			),
			mcp.WithString("token_scheme",
				mcp.Description("Auth scheme for the token (http and proxy types): 'bearer' (default), 'basic' or, for http only, 'google-service-account'. With 'basic', mux sends 'Authorization: Basic base64({token}:{basic_suffix})' — the token is the Basic username, so a user can supply just their raw token (e.g. a Graylog access token). With 'google-service-account' the secret {name}-token is the JSON key file of a Google service account; mux signs in with it for the scopes given and sends the resulting access token — for Search Console, Google Ads and other Google APIs."),
			),
			mcp.WithString("scopes",
				mcp.Description("OAuth scopes, separated by spaces (http with token_scheme=google-service-account, where they are required, e.g. 'https://www.googleapis.com/auth/webmasters.readonly'; also microsoft-graph and OAuth proxy types)."),
			),
			mcp.WithBoolean("insecure_skip_verify",
				mcp.Description("http only: accept any TLS certificate. For an internal host whose certificate this machine cannot verify; whoever can answer in its place then receives the token. Default false."),
			),
			mcp.WithString("basic_suffix",
				mcp.Description("Fixed password component used when token_scheme=basic (the token is the Basic username). E.g. Graylog uses 'token', GitHub 'x-oauth-basic', Stripe an empty value."),
			),
			mcp.WithString("headers",
				mcp.Description("Extra HTTP headers sent with every request (http and proxy types), one 'Name: Value' per line (e.g. 'Notion-Version: 2022-06-28')."),
			),
			mcp.WithBoolean("read_only",
				mcp.Description("Expose reading tools only (databases: no execute; http: no request; youtrack-rest: no write and no admin tools; ssh: no upload, exec limited to allow_commands or the built-in list of reading commands; supabase: no deploy, delete, migrations_apply or secret writes, SQL on the read-only endpoint; nylas: reading and searching only — no archive/delete/move, no drafts, no sending, no delete_grant or api_request; bunq: no create_draft_payment, no api_request; hetzner-cloud: list, get, actions, metrics, pricing, record sets, zonefile and api_get only). Default false."),
			),
			mcp.WithString("protected_fields",
				mcp.Description("youtrack-rest: fields this connection never writes, one per line as 'Project:Field' or 'Field' (e.g. 'P:Sprint priority')."),
			),
			mcp.WithString("set_once_fields",
				mcp.Description("youtrack-rest: fields this connection writes only while they are still empty, one per line as 'Project:Field' or 'Field'."),
			),
			mcp.WithString("auth",
				mcp.Description("ssh: 'key' (default — the secret {name}-private-key, or key_file) or 'agent' (the ssh-agent of the user running mux; no key stored in mux)."),
			),
			mcp.WithString("key_file",
				mcp.Description("ssh: path of the private key file to use instead of the stored secret (supports ~)."),
			),
			mcp.WithString("host_key",
				mcp.Description("ssh: the server's public host key ('ssh-ed25519 AAAA…') to pin. Without it the known_hosts files in the mux config directory and ~/.ssh decide."),
			),
			mcp.WithString("allow_commands",
				mcp.Description("ssh: commands the connection may run, one per line as leading tokens ('systemctl status'). A read-only ssh connection without this list runs the built-in list of reading commands."),
			),
			mcp.WithString("deny_commands",
				mcp.Description("ssh: commands the connection never runs, one per line ('journalctl --vacuum*'); applies on top of allow_commands and the read-only list."),
			),
			mcp.WithString("smtp_host",
				mcp.Description("imap: SMTP submission server for sending (e.g. 'smtp.example.com'). Signs in with the IMAP user and password. Sending also needs allow_send."),
			),
			mcp.WithNumber("smtp_port",
				mcp.Description("imap: SMTP port. Default 587 (STARTTLS); 465 is implicit TLS."),
			),
			mcp.WithBoolean("allow_send",
				mcp.Description("imap, nylas: register the send tools (send_draft, reply_send, forward_send; imap also send_message). imap requires smtp_host and a user that is an email address — a configured smtp_host alone does not enable sending. Default false."),
			),
			mcp.WithBoolean("smtp_saves_sent",
				mcp.Description("imap: the provider files mail submitted over SMTP in the Sent folder itself (Gmail does), so mux skips its own copy. Default false."),
			),
			mcp.WithString("from_name",
				mcp.Description("imap, nylas: display name in the From header of drafts and sent mail (e.g. 'Jane Doe')."),
			),
			mcp.WithString("region",
				mcp.Description("nylas: data-residency region of the Nylas application, 'us' (default) or 'eu'."),
			),
			mcp.WithBoolean("allow_lifecycle",
				mcp.Description("hetzner-cloud: allow the operations that cost money or destroy data or availability — creating servers, volumes, IPs and load balancers, every delete, resize, change of type, rebuild, hard power cut, snapshots and backups, zone import (default false; not together with read_only)")),
			mcp.WithString("protected_resources",
				mcp.Description("hetzner-cloud: resources never changed, acted on or deleted through the connection — a list of strings or one per line, \"name\", \"kind:name\" or a pattern with *, e.g. server:prod-*")),
			mcp.WithString("grant_id",
				mcp.Description("nylas: id of the connected mailbox (grant). Alternatively set user to the mailbox address and mux looks the grant up. Both empty: application mode — the key serves every grant of the application, the mail tools take a mailbox argument, and the administration tools (grants, connectors, webhooks, api_get/api_request) appear."),
			),
			mcp.WithString("project_ref",
				mcp.Description("supabase: the project's reference (20 lowercase letters, the id in the dashboard URL). Store the access token with secret_set as {name}-token; url defaults to https://api.supabase.com."),
			),
		),
		Handler: ct.handleConnectionAdd,
		Access:  AccessWrite,
	}
}

func (ct *ConfigTools) connectionDeleteTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("connection_delete",
			mcp.WithDescription("Delete a local connection together with the secrets stored for it (password, token, ssh key, OAuth tokens and client). Refused while the vault is locked. Provisioned connections cannot be deleted."),
			mcp.WithString("name", mcp.Required(),
				mcp.Description("Connection name to delete."),
			),
		),
		Handler: ct.handleConnectionDelete,
		Access:  AccessWrite,
	}
}

func (ct *ConfigTools) tunnelAddTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("tunnel_add",
			mcp.WithDescription("Add a new tunnel (WireGuard or SSH). After creating, use secret_set to store the private key (tunnel-{name}-private-key) and optionally the preshared key (tunnel-{name}-preshared-key)."),
			mcp.WithString("name", mcp.Required(),
				mcp.Description("Tunnel name (lowercase, hyphens allowed, e.g. 'office-vpn')."),
			),
			mcp.WithString("type",
				mcp.Description("Tunnel type: 'wireguard' (default) or 'ssh'."),
			),
			// WireGuard fields
			mcp.WithString("peer_public_key",
				mcp.Description("WireGuard peer public key (base64)."),
			),
			mcp.WithString("peer_endpoint",
				mcp.Description("WireGuard peer endpoint (host:port)."),
			),
			mcp.WithString("allowed_ips",
				mcp.Description("WireGuard allowed IPs (CIDR, e.g. '10.100.0.0/16')."),
			),
			mcp.WithString("tunnel_address",
				mcp.Description("WireGuard local tunnel IP (CIDR, e.g. '10.100.0.42/32')."),
			),
			mcp.WithString("dns",
				mcp.Description("WireGuard DNS server (optional)."),
			),
			// SSH fields
			mcp.WithString("host",
				mcp.Description("SSH host (for ssh type)."),
			),
			mcp.WithNumber("port",
				mcp.Description("SSH port (default: 22)."),
			),
			mcp.WithString("user",
				mcp.Description("SSH user (for ssh type)."),
			),
			mcp.WithString("key_file",
				mcp.Description("Path to SSH private key file (optional, alternative to keychain)."),
			),
			mcp.WithString("auth",
				mcp.Description("SSH key source: 'key' (default — stored key or key_file) or 'agent' (the ssh-agent of the user running mux)."),
			),
		),
		Handler: ct.handleTunnelAdd,
		Access:  AccessWrite,
	}
}

func (ct *ConfigTools) tunnelDeleteTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("tunnel_delete",
			mcp.WithDescription("Delete a local tunnel. Provisioned tunnels cannot be deleted."),
			mcp.WithString("name", mcp.Required(),
				mcp.Description("Tunnel name to delete."),
			),
		),
		Handler: ct.handleTunnelDelete,
		Access:  AccessWrite,
	}
}

func (ct *ConfigTools) secretSetTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("secret_set",
			mcp.WithDescription("Store a secret securely (OS keychain with file fallback). Write-only — the value can never be read back. A token its connection cannot use is refused and not stored. Use '{connection-name}-token' for API keys, '{connection-name}-password' for database passwords, '{connection-name}-private-key' (and '-private-key-passphrase') for ssh connections, 'tunnel-{name}-private-key' (and '-private-key-passphrase') for tunnels."),
			mcp.WithString("key", mcp.Required(),
				mcp.Description("Keychain key, e.g. 'my-firecrawl-token', 'production-password', 'web01-private-key', 'provisioning-token', 'telemetry-headers' (the headers of the OpenTelemetry collector, as name=value pairs)."),
			),
			mcp.WithString("value", mcp.Required(),
				mcp.Description("Secret value to store."),
			),
		),
		Handler: ct.handleSecretSet,
		Access:  AccessWrite,
		Secret:  []string{"value"},
	}
}

func (ct *ConfigTools) secretCheckTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("secret_check",
			mcp.WithDescription("Check which secrets are set (OS keychain with file fallback). Returns true/false per key — never the actual values."),
			mcp.WithString("connection",
				mcp.Description("Check secrets for a specific connection name. If omitted, checks all."),
			),
		),
		Handler: ct.handleSecretCheck,
		Access:  AccessRead,
	}
}

func (ct *ConfigTools) provisioningSetTool() ToolDef {
	return ToolDef{
		Tool: mcp.NewTool("provisioning_set",
			mcp.WithDescription("Set or add a remote provisioning endpoint. Multiple endpoints can be configured — use 'name' to distinguish them. The token is stored separately via secret_set (key 'provisioning-token' for the default/unnamed endpoint, or 'provisioning-<name>-token' for named endpoints). After setting both, mux fetches tunnels and connections from the endpoint on next startup."),
			mcp.WithString("endpoint", mcp.Required(),
				mcp.Description("Provisioning API URL (e.g. 'https://api.example.com/api/mux/provision')."),
			),
			mcp.WithString("name",
				mcp.Description("Optional name to identify this endpoint (required when configuring multiple endpoints). Leave empty for a single/default endpoint."),
			),
		),
		Handler: ct.handleProvisioningSet,
		Access:  AccessWrite,
	}
}

// --- Handlers ---

func (ct *ConfigTools) handleTypeList(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var types []map[string]any
	for _, td := range config.AllTypes {
		fields := make([]string, len(td.Fields))
		for i, f := range td.Fields {
			fields[i] = f.Key
		}
		types = append(types, map[string]any{
			"type":   td.Type,
			"label":  td.Label,
			"fields": fields,
		})
	}
	return jsonResult(types)
}

func (ct *ConfigTools) handleConnectionList(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	result := make(map[string]any)

	// Connections
	var conns []map[string]any
	for _, c := range ct.cfg.AllConnections() {
		entry := map[string]any{
			"name":   c.Name,
			"type":   c.Type,
			"source": c.Source,
		}
		if c.Host != "" {
			entry["host"] = c.Host
		}
		if c.Port != 0 {
			entry["port"] = c.Port
		}
		if c.User != "" {
			entry["user"] = c.User
		}
		if c.Database != "" {
			entry["database"] = c.Database
		}
		if c.URL != "" {
			entry["url"] = c.URL
		}
		if c.ReadOnly {
			entry["read_only"] = true
		}
		if c.Tunnel != "" {
			entry["tunnel"] = c.Tunnel
		}
		if c.Instructions != "" {
			entry["instructions"] = c.Instructions
		}
		if c.TokenScheme != "" {
			entry["token_scheme"] = c.TokenScheme
		}
		if c.Scopes != "" {
			entry["scopes"] = c.Scopes
		}
		if c.InsecureSkipVerify {
			entry["insecure_skip_verify"] = true
		}
		if len(c.ProtectedFields) > 0 {
			entry["protected_fields"] = c.ProtectedFields
		}
		if len(c.SetOnceFields) > 0 {
			entry["set_once_fields"] = c.SetOnceFields
		}
		secrets := map[string]bool{
			"password": c.Password != "",
			"token":    c.Token != "",
		}
		if c.Type == config.TypeSSH {
			if c.Auth != "" {
				entry["auth"] = c.Auth
			}
			if c.KeyFile != "" {
				entry["key_file"] = c.KeyFile
			}
			if c.HostKey != "" {
				entry["host_key"] = c.HostKey
			}
			if len(c.AllowCommands) > 0 {
				entry["allow_commands"] = c.AllowCommands
			}
			if len(c.DenyCommands) > 0 {
				entry["deny_commands"] = c.DenyCommands
			}
			secrets["private_key"] = c.PrivateKey != ""
			secrets["private_key_passphrase"] = c.Passphrase != ""
		}
		if c.Type == config.TypeIMAP {
			if c.SMTPHost != "" {
				entry["smtp_host"] = c.SMTPHost
				entry["smtp_port"] = c.SMTPPort
			}
			if c.AllowSend {
				entry["allow_send"] = true
			}
			if c.SMTPSavesSent {
				entry["smtp_saves_sent"] = true
			}
			if c.FromName != "" {
				entry["from_name"] = c.FromName
			}
		}
		if c.Type == config.TypeSupabase && c.ProjectRef != "" {
			entry["project_ref"] = c.ProjectRef
		}
		if c.Type == config.TypeHetznerCloud {
			if c.AllowLifecycle {
				entry["allow_lifecycle"] = true
			}
			if len(c.ProtectedResources) > 0 {
				entry["protected_resources"] = c.ProtectedResources
			}
		}
		if c.Type == config.TypeBunq {
			if config.BunqSandbox(c) {
				entry["sandbox"] = true
			}
			secrets["private_key"] = c.PrivateKey != "" // the RSA key mux generated (or was given)
		}
		if c.Type == config.TypeNylas {
			entry["region"] = c.Region
			if c.GrantID != "" {
				entry["grant_id"] = c.GrantID
			}
			if config.NylasApplicationMode(c) {
				entry["mode"] = "application" // the key serves every grant; mail tools take mailbox
			} else {
				entry["mode"] = "grant"
			}
			if c.AllowSend {
				entry["allow_send"] = true
			}
			if c.FromName != "" {
				entry["from_name"] = c.FromName
			}
		}
		entry["secrets_set"] = secrets
		conns = append(conns, entry)
	}
	if conns == nil {
		conns = []map[string]any{}
	}
	result["connections"] = conns

	// Tunnels
	var tunnels []map[string]any
	for _, t := range ct.cfg.AllTunnels() {
		entry := map[string]any{
			"name":   t.Name,
			"source": t.Source,
		}
		if t.IsSSH() {
			entry["type"] = config.TunnelTypeSSH
			entry["host"] = t.Host
			entry["port"] = t.Port
			entry["user"] = t.User
			if t.Auth != "" {
				entry["auth"] = t.Auth
			}
			if t.KeyFile != "" {
				entry["key_file"] = t.KeyFile
			}
			entry["private_key_set"] = t.PrivateKey != ""
			entry["private_key_passphrase_set"] = t.Passphrase != ""
		} else {
			entry["type"] = config.TunnelTypeWireGuard
			entry["peer_endpoint"] = t.PeerEndpoint
			entry["tunnel_address"] = t.TunnelAddress
			if t.AllowedIPs != "" {
				entry["allowed_ips"] = t.AllowedIPs
			}
			entry["private_key_set"] = t.PrivateKey != ""
			entry["preshared_key_set"] = t.PresharedKey != ""
		}
		tunnels = append(tunnels, entry)
	}
	if tunnels == nil {
		tunnels = []map[string]any{}
	}
	result["tunnels"] = tunnels

	data, _ := json.MarshalIndent(result, "", "  ")
	return mcp.NewToolResultText(string(data)), nil
}

func (ct *ConfigTools) handleConnectionAdd(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: name"), nil
	}
	typ, err := req.RequireString("type")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: type"), nil
	}

	// Validate type
	if !config.ValidType(typ) {
		return mcp.NewToolResultError(fmt.Sprintf("unknown connection type: %s", typ)), nil
	}

	// Validate name
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return mcp.NewToolResultError("name cannot be empty"), nil
	}

	// Check duplicate — against provisioned connections too, so a local
	// entry cannot shadow one the server delivers.
	if ct.cfg.FindAnyConnection(name) != nil {
		return mcp.NewToolResultError(fmt.Sprintf("connection %q already exists", name)), nil
	}

	conn := config.Connection{
		Name:   name,
		Type:   typ,
		Source: config.SourceLocal,
	}

	// Optional fields
	if v := req.GetString("url", ""); v != "" {
		conn.URL = v
	}
	if v := req.GetString("host", ""); v != "" {
		conn.Host = v
	}
	if v, ok := req.GetArguments()["port"].(float64); ok && v > 0 {
		conn.Port = int(v)
	}
	if v := req.GetString("user", ""); v != "" {
		conn.User = v
	}
	if v := req.GetString("database", ""); v != "" {
		conn.Database = v
	}
	if v := req.GetString("tunnel", ""); v != "" {
		conn.Tunnel = v
	}
	if v := req.GetString("instructions", ""); v != "" {
		conn.Instructions = v
	}
	if v := req.GetString("token_header", ""); v != "" {
		if !config.ValidHeaderName(v) {
			return mcp.NewToolResultError(fmt.Sprintf("invalid token_header %q: must be a valid HTTP header name (e.g. 'x-goog-api-key')", v)), nil
		}
		conn.TokenHeader = v
	}
	if v := strings.ToLower(strings.TrimSpace(req.GetString("token_scheme", ""))); v != "" {
		if !config.ReadsTokenScheme(typ) {
			return mcp.NewToolResultError(fmt.Sprintf("token_scheme applies to type %q and the proxy types only, not %q", config.TypeHTTP, typ)), nil
		}
		if v == config.TokenSchemeBasic && conn.TokenHeader != "" {
			return mcp.NewToolResultError("token_scheme=basic ignores token_header (Basic always uses the Authorization header) — set only one"), nil
		}
		conn.TokenScheme = v
	}
	if v := req.GetString("basic_suffix", ""); v != "" {
		conn.BasicSuffix = v
	}
	if v := strings.TrimSpace(req.GetString("scopes", "")); v != "" {
		if !config.ReadsScopes(typ) {
			return mcp.NewToolResultError(fmt.Sprintf("scopes applies to types %q, %q and the proxy types only, not %q", config.TypeHTTP, config.TypeMicrosoftGraph, typ)), nil
		}
		conn.Scopes = v
	}
	if v := req.GetString("headers", ""); v != "" {
		headers, err := config.ParseHeaderLines(v)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid headers: %v", err)), nil
		}
		conn.Headers = headers
	}
	if _, ok := req.GetArguments()["read_only"]; ok {
		conn.ReadOnly = req.GetBool("read_only", false)
	}
	if v := req.GetString("protected_fields", ""); v != "" {
		conn.ProtectedFields = config.ParseLines(v)
		if err := config.ValidateFieldGuards(conn.ProtectedFields); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid protected_fields: %v", err)), nil
		}
	}
	if v := req.GetString("set_once_fields", ""); v != "" {
		conn.SetOnceFields = config.ParseLines(v)
		if err := config.ValidateFieldGuards(conn.SetOnceFields); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid set_once_fields: %v", err)), nil
		}
	}
	// ssh-only fields: on another type they would be written to config.toml
	// and never read, which hides a typo in the type.
	for _, key := range []string{"auth", "key_file", "host_key", "allow_commands", "deny_commands"} {
		if v := req.GetString(key, ""); v != "" && typ != config.TypeSSH {
			return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeSSH, typ)), nil
		}
	}
	if v := req.GetString("auth", ""); v != "" {
		if !sshclient.ValidAuth(v) {
			return mcp.NewToolResultError(fmt.Sprintf("invalid auth %q: must be %q or %q", v, sshclient.AuthKey, sshclient.AuthAgent)), nil
		}
		conn.Auth = v
	}
	if v := req.GetString("key_file", ""); v != "" {
		conn.KeyFile = v
	}
	if v := req.GetString("host_key", ""); v != "" {
		if _, err := sshclient.ParsePublicKey(v); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid host_key: %v", err)), nil
		}
		conn.HostKey = strings.TrimSpace(v)
	}
	if v := req.GetString("allow_commands", ""); v != "" {
		conn.AllowCommands = config.ParseLines(v)
		if err := config.ValidateCommandPatterns(conn.AllowCommands); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid allow_commands: %v", err)), nil
		}
	}
	if v := req.GetString("deny_commands", ""); v != "" {
		conn.DenyCommands = config.ParseLines(v)
		if err := config.ValidateCommandPatterns(conn.DenyCommands); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid deny_commands: %v", err)), nil
		}
	}

	// Mail fields: on another type their mere presence is an error (a
	// boolean switch has no empty value to ignore), stricter than the ssh
	// check above. smtp_* belong to imap alone, allow_send and from_name to
	// the types that send (imap, nylas), region and grant_id to nylas.
	args := req.GetArguments()
	if typ != config.TypeIMAP {
		for _, key := range config.IMAPOnlyFields {
			if _, ok := args[key]; ok {
				return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeIMAP, typ)), nil
			}
		}
	}
	if !config.ReadsMailSendFields(typ) {
		for _, key := range config.MailSendFields {
			if _, ok := args[key]; ok {
				return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q or %q only, not %q", key, config.TypeIMAP, config.TypeNylas, typ)), nil
			}
		}
	}
	if typ != config.TypeNylas {
		for _, key := range config.NylasFields {
			if _, ok := args[key]; ok {
				return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeNylas, typ)), nil
			}
		}
	}
	if v := strings.TrimSpace(req.GetString("smtp_host", "")); v != "" {
		conn.SMTPHost = v
	}
	if v, ok := args["smtp_port"].(float64); ok && v > 0 {
		conn.SMTPPort = int(v)
	}
	if _, ok := args["allow_send"]; ok {
		conn.AllowSend = req.GetBool("allow_send", false)
	}
	if _, ok := args["smtp_saves_sent"]; ok {
		conn.SMTPSavesSent = req.GetBool("smtp_saves_sent", false)
	}
	if v := strings.TrimSpace(req.GetString("from_name", "")); v != "" {
		conn.FromName = v
	}
	if err := config.ValidateIMAPSending(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// supabase-only fields, same rule as the ssh fields above.
	for _, key := range config.SupabaseFields {
		if v := req.GetString(key, ""); v != "" && typ != config.TypeSupabase {
			return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeSupabase, typ)), nil
		}
	}
	if v := strings.TrimSpace(req.GetString("project_ref", "")); v != "" {
		conn.ProjectRef = v
	}
	if err := config.ValidateSupabase(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if v := strings.ToLower(strings.TrimSpace(req.GetString("region", ""))); v != "" {
		conn.Region = v
	}
	if v := strings.TrimSpace(req.GetString("grant_id", "")); v != "" {
		conn.GrantID = v
	}
	if err := config.ValidateNylas(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if err := config.ValidateBunq(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// hetzner-cloud-only fields: a boolean switch has no empty value to
	// ignore, so its mere presence on another type is an error (same rule
	// as the mail fields above).
	for _, key := range config.HetznerCloudFields {
		if _, ok := args[key]; ok && typ != config.TypeHetznerCloud {
			return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeHetznerCloud, typ)), nil
		}
	}
	if _, ok := args["allow_lifecycle"]; ok {
		conn.AllowLifecycle = req.GetBool("allow_lifecycle", false)
	}
	if v, ok := args["protected_resources"]; ok && v != nil {
		list, err := config.ParseLinesOrList(v)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid protected_resources: %v", err)), nil
		}
		conn.ProtectedResources = list
	}
	if err := config.ValidateHetznerCloud(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// http-only fields, same rule again.
	for _, key := range config.HTTPOnlyFields {
		if _, ok := args[key]; ok && typ != config.TypeHTTP {
			return mcp.NewToolResultError(fmt.Sprintf("%s applies to type %q only, not %q", key, config.TypeHTTP, typ)), nil
		}
	}
	if _, ok := args["insecure_skip_verify"]; ok {
		conn.InsecureSkipVerify = req.GetBool("insecure_skip_verify", false)
	}

	config.ApplyConnectionDefaults(&conn)
	// A key stored before the connection was added (secret_set first,
	// connection_add second) must be found now, not at the next restart.
	config.LoadConnectionSecrets(&conn)
	// With the secret loaded: the check looks at the token as well.
	if err := config.ValidateTokenAuth(conn); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	ct.cfg.Connections = append(ct.cfg.Connections, conn)

	if err := ct.cfg.Save(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save config: %v", err)), nil
	}

	if ct.reloader != nil {
		ct.reloader.ReloadConnection(conn)
	}

	msg := fmt.Sprintf("connection %q (%s) created", name, typ)
	if typ == config.TypeSupabase && conn.Token == "" {
		msg += fmt.Sprintf(". Next: store the access token with secret_set %q; the connection registers once the token is there.", name+"-token")
	}
	if conn.TokenScheme == config.TokenSchemeGoogleServiceAccount && conn.Token == "" {
		msg += fmt.Sprintf(". Next: the owner stores the contents of the service account's JSON key file as the secret %q; the connection registers once the key is there.", name+"-token")
	}
	if typ == config.TypeHetznerCloud && conn.Token == "" {
		msg += fmt.Sprintf(". Next: store the project's API token with secret_set %q; the connection registers once the token is there.", name+"-token")
	}
	if typ == config.TypeBunq && conn.Token == "" {
		msg += fmt.Sprintf(". Next: store the API key with secret_set %q; the connection registers once the key is there and does bunq's installation, device and session itself on first use (the RSA key and the API context land in the secret store as %q and %q).", name+"-token", name+"-private-key", name+"-api-context")
	}
	if typ == config.TypeSSH && conn.Auth != sshclient.AuthAgent && conn.KeyFile == "" {
		if conn.PrivateKey != "" {
			msg += fmt.Sprintf(" with the stored key %q", name+"-private-key")
		} else {
			msg += fmt.Sprintf(". Next: store the private key with secret_set %q (and its passphrase as %q if it has one); the connection registers once the key is there.",
				name+"-private-key", name+"-private-key-passphrase")
		}
	}
	return mcp.NewToolResultText(msg), nil
}

func (ct *ConfigTools) handleConnectionDelete(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: name"), nil
	}
	// Before anything changes: a connection deleted while its secrets
	// cannot be would leave them for the next connection of that name.
	if err := config.ConnectionSecretsDeletable(); err != nil {
		return telemetry.Refuse(ctx, telemetry.RefusedLocked, fmt.Sprintf("connection %q not deleted: %v", name, err)), nil
	}

	found := false
	var deleted config.Connection
	var newConns []config.Connection
	for _, c := range ct.cfg.Connections {
		if c.Name == name {
			if c.Source == config.SourceProvisioning {
				return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("connection %q is provisioned and cannot be deleted", name)), nil
			}
			found = true
			deleted = c
			continue
		}
		newConns = append(newConns, c)
	}

	if !found {
		return mcp.NewToolResultError(fmt.Sprintf("connection %q not found", name)), nil
	}

	ct.cfg.Connections = newConns

	if err := ct.cfg.Save(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save config: %v", err)), nil
	}

	if ct.reloader != nil {
		ct.reloader.UnloadConnection(name)
	}

	msg := fmt.Sprintf("connection %q deleted", name)
	keys, err := config.DeleteConnectionSecrets(deleted.Name, ct.cfg.AllConnections())
	if err != nil {
		// Checked before the delete; the vault locked itself in between.
		return mcp.NewToolResultError(msg + ", but its secrets were kept: " + err.Error()), nil
	}
	if len(keys) > 0 {
		msg += " together with its stored secrets (" + strings.Join(keys, ", ") + ")"
	}
	return mcp.NewToolResultText(msg), nil
}

func (ct *ConfigTools) handleTunnelAdd(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: name"), nil
	}

	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return mcp.NewToolResultError("name cannot be empty"), nil
	}

	if ct.cfg.FindAnyTunnel(name) != nil {
		return mcp.NewToolResultError(fmt.Sprintf("tunnel %q already exists", name)), nil
	}

	typ := req.GetString("type", config.TunnelTypeWireGuard)
	if typ != config.TunnelTypeWireGuard && typ != config.TunnelTypeSSH {
		return mcp.NewToolResultError("type must be 'wireguard' or 'ssh'"), nil
	}

	t := config.TunnelConfig{
		Name:   name,
		Type:   typ,
		Source: config.SourceLocal,
	}

	if typ == config.TunnelTypeSSH {
		t.Host = req.GetString("host", "")
		if v, ok := req.GetArguments()["port"].(float64); ok && v > 0 {
			t.Port = int(v)
		}
		if t.Port == 0 {
			t.Port = 22
		}
		t.User = req.GetString("user", "")
		t.KeyFile = req.GetString("key_file", "")
		if v := req.GetString("auth", ""); v != "" {
			if !sshclient.ValidAuth(v) {
				return mcp.NewToolResultError(fmt.Sprintf("invalid auth %q: must be %q or %q", v, sshclient.AuthKey, sshclient.AuthAgent)), nil
			}
			t.Auth = v
		}
	} else {
		t.PeerPublicKey = req.GetString("peer_public_key", "")
		t.PeerEndpoint = req.GetString("peer_endpoint", "")
		t.AllowedIPs = req.GetString("allowed_ips", "")
		t.TunnelAddress = req.GetString("tunnel_address", "")
		t.DNS = req.GetString("dns", "")
		t.MTU = 1420
		t.KeepAlive = 25
	}

	ct.cfg.Tunnels = append(ct.cfg.Tunnels, t)

	if err := ct.cfg.Save(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save config: %v", err)), nil
	}

	hint := fmt.Sprintf("tunnel %q (%s) created", name, typ)
	if typ == config.TunnelTypeSSH {
		hint += ". Use secret_set with key 'tunnel-" + name + "-private-key' to store the SSH private key (or set key_file); a passphrase-protected key needs 'tunnel-" + name + "-private-key-passphrase' as well."
	} else {
		hint += ". Use secret_set with key 'tunnel-" + name + "-private-key' to store the WireGuard private key."
	}
	return mcp.NewToolResultText(hint), nil
}

func (ct *ConfigTools) handleTunnelDelete(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: name"), nil
	}

	found := false
	var newTunnels []config.TunnelConfig
	for _, t := range ct.cfg.Tunnels {
		if t.Name == name {
			if t.Source == config.SourceProvisioning {
				return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("tunnel %q is provisioned and cannot be deleted", name)), nil
			}
			found = true
			continue
		}
		newTunnels = append(newTunnels, t)
	}

	if !found {
		return mcp.NewToolResultError(fmt.Sprintf("tunnel %q not found", name)), nil
	}

	ct.cfg.Tunnels = newTunnels

	if err := ct.cfg.Save(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save config: %v", err)), nil
	}

	// Best-effort cleanup of orphaned secrets
	config.DeleteSecret("tunnel-" + name + "-private-key")
	config.DeleteSecret("tunnel-" + name + "-private-key-passphrase")
	config.DeleteSecret("tunnel-" + name + "-preshared-key")

	// Warn about connections that still reference this tunnel
	var refs []string
	for _, c := range ct.cfg.AllConnections() {
		if c.Tunnel == name {
			refs = append(refs, c.Name)
		}
	}
	msg := fmt.Sprintf("tunnel %q deleted", name)
	if len(refs) > 0 {
		msg += fmt.Sprintf(". Warning: connections still referencing this tunnel (will be skipped): %s", strings.Join(refs, ", "))
	}

	return mcp.NewToolResultText(msg), nil
}

func (ct *ConfigTools) handleSecretSet(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	key, err := req.RequireString("key")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: key"), nil
	}
	value, err := req.RequireString("value")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: value"), nil
	}

	if !config.ValidSecretKey(key) {
		return mcp.NewToolResultError("invalid key: must match '{name}-password', '{name}-token', '{name}-private-key', '{name}-private-key-passphrase', '{name}-api-context' (bunq, written by mux), 'provisioning-token', 'telemetry-headers', 'tunnel-{name}-private-key', 'tunnel-{name}-private-key-passphrase', or 'tunnel-{name}-preshared-key'"), nil
	}

	if err := ct.checkToken(key, value); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("secret %q not stored: %v", key, err)), nil
	}

	if err := config.SaveSecret(key, value); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save secret: %v", err)), nil
	}

	// Update in-memory config
	ct.updateInMemorySecret(key, value)

	return mcp.NewToolResultText(fmt.Sprintf("secret %q stored", key)), nil
}

// checkToken refuses a {name}-token its connection must not or cannot use,
// before it is stored: a private key that would be sent to the server (a
// mounted proxy takes a new token at once, see updateInMemorySecret), and a
// service account key mux cannot read. A token whose connection does not exist
// yet is checked when that is added.
func (ct *ConfigTools) checkToken(key, value string) error {
	name, ok := strings.CutSuffix(key, "-token")
	if !ok || strings.HasPrefix(key, "provisioning-") {
		return nil
	}
	c := ct.cfg.FindAnyConnection(name)
	if c == nil {
		return nil
	}
	next := *c
	next.Token = value
	if err := config.ValidateTokenAuth(next); err != nil {
		return err
	}
	if next.Type == config.TypeGoogleTagManager || next.TokenScheme == config.TokenSchemeGoogleServiceAccount {
		_, err := newGoogleTokenSource(name, value, next.Scopes, &http.Client{})
		return err
	}
	return nil
}

func (ct *ConfigTools) updateInMemorySecret(key, value string) {
	// SSH keys: a connection's {name}-private-key[-passphrase] reloads the
	// connection; a tunnel's tunnel-{name}-… is picked up at the next start
	// (tunnels do not hot-reload). Checked first because "-private-key" would
	// otherwise fall through to no branch.
	if strings.HasSuffix(key, "-private-key-passphrase") || strings.HasSuffix(key, "-private-key") {
		if strings.HasPrefix(key, "tunnel-") {
			return
		}
		passphrase := strings.HasSuffix(key, "-private-key-passphrase")
		name := strings.TrimSuffix(strings.TrimSuffix(key, "-passphrase"), "-private-key")
		if c := ct.cfg.FindAnyConnection(name); c != nil && (c.Type == config.TypeSSH || c.Type == config.TypeBunq) {
			if passphrase {
				c.Passphrase = value
			} else {
				c.PrivateKey = value
			}
			if ct.reloader != nil {
				ct.reloader.ReloadConnection(*c)
			}
		}
		return
	}
	if strings.HasSuffix(key, "-api-context") {
		// The bunq type reads its context from the store on first use; a
		// reload makes the next call start from the stored one.
		name := strings.TrimSuffix(key, "-api-context")
		if c := ct.cfg.FindAnyConnection(name); c != nil && ct.reloader != nil {
			ct.reloader.ReloadConnection(*c)
		}
		return
	}
	if strings.HasSuffix(key, "-password") {
		name := strings.TrimSuffix(key, "-password")
		if c := ct.cfg.FindAnyConnection(name); c != nil {
			c.Password = value
			if ct.reloader != nil {
				ct.reloader.ReloadConnection(*c)
			}
		}
	} else if strings.HasPrefix(key, "provisioning-") && strings.HasSuffix(key, "-token") {
		// Provisioning-endpoint token: either legacy "provisioning-token"
		// (unnamed/default endpoint) or named "provisioning-<name>-token".
		name := strings.TrimSuffix(strings.TrimPrefix(key, "provisioning-"), "-token")
		if p := ct.cfg.FindProvisioning(name); p != nil {
			p.Token = value
		} else if name == "" {
			// Legacy "provisioning-token" with no default endpoint configured.
			// If any endpoints exist, prefer writing to the first one (the
			// intuitive "default"); otherwise create a new default.
			if len(ct.cfg.Provisioning) > 0 {
				ct.cfg.Provisioning[0].Token = value
			} else {
				ct.cfg.Provisioning = []config.ProvisioningConfig{{Token: value}}
			}
		}
		// If name != "" and the named endpoint doesn't exist, silently drop —
		// the user needs to add the endpoint first via provisioning_set.
	} else if strings.HasSuffix(key, "-token") {
		name := strings.TrimSuffix(key, "-token")
		if c := ct.cfg.FindAnyConnection(name); c != nil {
			c.Token = value
			// Hot-reload: update the proxy's in-flight token
			if tp := proxy.GetTokenProvider(name); tp != nil {
				tp.Set(value)
			}
			if ct.reloader != nil {
				ct.reloader.ReloadConnection(*c)
			}
		}
	} else if strings.HasSuffix(key, "-oauth-client-id") || strings.HasSuffix(key, "-oauth-client-secret") {
		// OAuth client credentials changed — reload the connection so the proxy picks them up
		var name string
		if strings.HasSuffix(key, "-oauth-client-id") {
			name = strings.TrimSuffix(key, "-oauth-client-id")
		} else {
			name = strings.TrimSuffix(key, "-oauth-client-secret")
		}
		if c := ct.cfg.FindAnyConnection(name); c != nil && ct.reloader != nil {
			ct.reloader.ReloadConnection(*c)
		}
	}
}

func (ct *ConfigTools) handleSecretCheck(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	connFilter := req.GetString("connection", "")

	secrets := make(map[string]bool)

	if connFilter == "" {
		_, err := config.GetSecret("provisioning-token")
		secrets["provisioning-token"] = err == nil
	}

	for _, c := range ct.cfg.AllConnections() {
		if connFilter != "" && c.Name != connFilter {
			continue
		}
		_, err := config.GetSecret(c.Name + "-password")
		secrets[c.Name+"-password"] = err == nil

		_, err = config.GetSecret(c.Name + "-token")
		secrets[c.Name+"-token"] = err == nil

		if c.OAuth {
			_, err = config.GetSecret(c.Name + "-oauth-token")
			secrets[c.Name+"-oauth-token"] = err == nil
		}
		if c.Type == config.TypeMicrosoftGraph {
			_, err = config.GetSecret(c.Name + "-oauth-refresh-token")
			secrets[c.Name+"-oauth-refresh-token"] = err == nil
		}
		if c.Type == config.TypeSSH {
			_, err = config.GetSecret(c.Name + "-private-key")
			secrets[c.Name+"-private-key"] = err == nil
			_, err = config.GetSecret(c.Name + "-private-key-passphrase")
			secrets[c.Name+"-private-key-passphrase"] = err == nil
		}
	}

	if connFilter == "" {
		for _, t := range ct.cfg.AllTunnels() {
			_, err := config.GetSecret("tunnel-" + t.Name + "-private-key")
			secrets["tunnel-"+t.Name+"-private-key"] = err == nil

			if t.IsSSH() {
				_, err = config.GetSecret("tunnel-" + t.Name + "-private-key-passphrase")
				secrets["tunnel-"+t.Name+"-private-key-passphrase"] = err == nil
			} else {
				_, err = config.GetSecret("tunnel-" + t.Name + "-preshared-key")
				secrets["tunnel-"+t.Name+"-preshared-key"] = err == nil
			}
		}
	}

	data, _ := json.MarshalIndent(secrets, "", "  ")
	return mcp.NewToolResultText(string(data)), nil
}

func (ct *ConfigTools) handleProvisioningSet(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	endpoint, err := req.RequireString("endpoint")
	if err != nil {
		return mcp.NewToolResultError("missing required parameter: endpoint"), nil
	}

	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return mcp.NewToolResultError("endpoint cannot be empty"), nil
	}

	name := strings.TrimSpace(req.GetString("name", ""))

	// Update existing entry with this name, or append new one.
	if p := ct.cfg.FindProvisioning(name); p != nil {
		p.Endpoint = endpoint
	} else {
		ct.cfg.Provisioning = append(ct.cfg.Provisioning, config.ProvisioningConfig{
			Name:     name,
			Endpoint: endpoint,
		})
	}

	if err := ct.cfg.Save(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to save config: %v", err)), nil
	}

	p := ct.cfg.FindProvisioning(name)
	hasToken := p != nil && p.Token != ""

	label := "default (unnamed)"
	if name != "" {
		label = fmt.Sprintf("%q", name)
	}
	msg := fmt.Sprintf("provisioning endpoint %s set to %q", label, endpoint)
	if !hasToken {
		secretKey := "provisioning-token"
		if name != "" {
			secretKey = "provisioning-" + name + "-token"
		}
		msg += fmt.Sprintf(". Next: use secret_set with key %q to store the token. Provisioning will activate on next mux restart once both are set.", secretKey)
	} else {
		msg += ". Token is already set — provisioning will activate on next mux restart."
	}
	return mcp.NewToolResultText(msg), nil
}

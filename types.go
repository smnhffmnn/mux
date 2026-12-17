//go:build !notray

package main

// Shared data types for Wails bindings.
// All types use json tags for automatic serialization to the Svelte frontend.

// PageData is the top-level structure returned by GetPageData().
type PageData struct {
	Server       ServerInfo       `json:"server"`
	Provisioning ProvisioningInfo `json:"provisioning"`
	Tunnels      []TunnelInfo     `json:"tunnels"`
	Connections  []ConnInfo       `json:"connections"`
	Types        []TypeListEntry  `json:"types"`
}

// ServerInfo contains version/uptime metadata shown in the header.
type ServerInfo struct {
	Version       string `json:"version"`
	Uptime        string `json:"uptime"`
	Port          int    `json:"port"`
	BuildTime     string `json:"buildTime"`
	CanSelfUpdate bool   `json:"canSelfUpdate"`
	LogPath       string `json:"logPath"` // empty when file logging is unavailable
}

// ProvisioningInfo describes the aggregate provisioning status across all endpoints
// and lists each configured endpoint individually.
type ProvisioningInfo struct {
	Configured    bool                       `json:"configured"` // true if at least one endpoint has endpoint+token
	Endpoints     []ProvisioningEndpointInfo `json:"endpoints"`
	Tunnels       int                        `json:"tunnels"`     // aggregate count
	Connections   int                        `json:"connections"` // aggregate count
	ResultMessage string                     `json:"resultMessage,omitempty"`
	ResultSuccess bool                       `json:"resultSuccess,omitempty"`
}

// ProvisioningEndpointInfo describes a single provisioning endpoint.
type ProvisioningEndpointInfo struct {
	Name        string `json:"name"` // empty for the legacy default endpoint
	Endpoint    string `json:"endpoint"`
	TokenSet    bool   `json:"tokenSet"`
	Tunnels     int    `json:"tunnels"`     // count delivered by this endpoint
	Connections int    `json:"connections"` // count delivered by this endpoint
}

// TunnelInfo describes a WireGuard or SSH tunnel.
type TunnelInfo struct {
	Name            string `json:"name"`
	Type            string `json:"type"`                      // "wireguard" or "ssh"
	PeerEndpoint    string `json:"peerEndpoint,omitempty"`    // WireGuard
	TunnelAddress   string `json:"tunnelAddress,omitempty"`   // WireGuard
	PeerPublicKey   string `json:"peerPublicKey,omitempty"`   // WireGuard (display only, not secret)
	AllowedIPs      string `json:"allowedIPs,omitempty"`      // WireGuard
	DNS             string `json:"dns,omitempty"`             // WireGuard
	MTU             int    `json:"mtu,omitempty"`             // WireGuard
	KeepAlive       int    `json:"keepAlive,omitempty"`       // WireGuard
	Host            string `json:"host,omitempty"`            // SSH
	Port            int    `json:"port,omitempty"`            // SSH
	User            string `json:"user,omitempty"`            // SSH
	Auth            string `json:"auth,omitempty"`            // SSH: "key" or "agent"
	KeyFile         string `json:"keyFile,omitempty"`         // SSH
	InsecureHostKey bool   `json:"insecureHostKey,omitempty"` // SSH
	Source          string `json:"source"`
	Connected       bool   `json:"connected"`
	PrivateKeySet   bool   `json:"privateKeySet"`             // whether a private key is stored
	PassphraseSet   bool   `json:"passphraseSet,omitempty"`   // SSH: whether a key passphrase is stored
	PresharedKeySet bool   `json:"presharedKeySet,omitempty"` // WireGuard: whether a preshared key is stored
}

// ConnInfo describes a connection with its current field values.
type ConnInfo struct {
	Name          string      `json:"name"`
	Type          string      `json:"type"`
	TypeLabel     string      `json:"typeLabel"`
	Configured    bool        `json:"configured"`
	Source        string      `json:"source"`
	Tunnel        string      `json:"tunnel"`
	Summary       string      `json:"summary"`
	IsProxy       bool        `json:"isProxy"`
	IsOAuth       bool        `json:"isOAuth"`
	OAuthOK       bool        `json:"oauthOK"`
	IsProvisioned bool        `json:"isProvisioned"`
	IsDeviceAuth  bool        `json:"isDeviceAuth"`
	DeviceAuthOK  bool        `json:"deviceAuthOK"`
	ReadOnly      bool        `json:"readOnly"`
	Instructions  string      `json:"instructions"`
	Fields        []FieldInfo `json:"fields"`
}

// FieldInfo describes a single form field for a connection.
type FieldInfo struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	Value        string `json:"value"`
	Placeholder  string `json:"placeholder"`
	Secret       bool   `json:"secret"`
	Small        bool   `json:"small"`
	Multiline    bool   `json:"multiline"`
	Checkbox     bool   `json:"checkbox"`
	SecretStored bool   `json:"secretStored"`
}

// TypeListEntry is a single entry in the connection type picker.
type TypeListEntry struct {
	Type  string `json:"type"`
	Label string `json:"label"`
}

// TestResult is returned by TestConnection().
type TestResult struct {
	Connection string `json:"connection"`
	Connected  bool   `json:"connected"`
	Message    string `json:"message"`
	Latency    string `json:"latency,omitempty"`
}

// UpdateResult is returned by SelfUpdate().
type UpdateResult struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// OAuthStartResult is returned by StartOAuth().
type OAuthStartResult struct {
	AuthURL string `json:"authURL"`
}

// OAuthStatus is returned by GetOAuthStatus().
type OAuthStatus struct {
	Authorized bool   `json:"authorized"`
	Message    string `json:"message"`
}

// DeviceAuthStart is returned by StartDeviceAuth().
type DeviceAuthStart struct {
	UserCode        string `json:"userCode"`
	VerificationURI string `json:"verificationURI"`
}

// DeviceAuthStatus is returned by GetDeviceAuthStatus().
type DeviceAuthStatus struct {
	Completed bool   `json:"completed"`
	Message   string `json:"message"`
}

// SaveTunnelRequest contains the fields to save for a tunnel.
type SaveTunnelRequest struct {
	// WireGuard fields
	PeerPublicKey string `json:"peerPublicKey,omitempty"`
	PeerEndpoint  string `json:"peerEndpoint,omitempty"`
	AllowedIPs    string `json:"allowedIPs,omitempty"`
	TunnelAddress string `json:"tunnelAddress,omitempty"`
	DNS           string `json:"dns,omitempty"`
	MTU           string `json:"mtu,omitempty"`
	KeepAlive     string `json:"keepAlive,omitempty"`
	PrivateKey    string `json:"privateKey,omitempty"`
	PresharedKey  string `json:"presharedKey,omitempty"`

	// SSH fields
	Host            string `json:"host,omitempty"`
	Port            string `json:"port,omitempty"`
	User            string `json:"user,omitempty"`
	Auth            string `json:"auth,omitempty"` // "key" or "agent"
	KeyFile         string `json:"keyFile,omitempty"`
	Passphrase      string `json:"passphrase,omitempty"`      // of the private key; a secret
	InsecureHostKey *bool  `json:"insecureHostKey,omitempty"` // pointer to distinguish unset from false
}

// SaveConnectionRequest contains the fields to save for a connection.
type SaveConnectionRequest struct {
	Host         string `json:"host,omitempty"`
	Port         string `json:"port,omitempty"`
	User         string `json:"user,omitempty"`
	Password     string `json:"password,omitempty"`
	Database     string `json:"database,omitempty"`
	URL          string `json:"url,omitempty"`
	Token        string `json:"token,omitempty"`
	ClientID     string `json:"clientId,omitempty"`
	Scopes       string `json:"scopes,omitempty"`
	Tunnel       string `json:"tunnel,omitempty"`
	Instructions string `json:"instructions,omitempty"`
	TokenHeader  string `json:"tokenHeader,omitempty"`
	TokenScheme  string `json:"tokenScheme,omitempty"`
	BasicSuffix  string `json:"basicSuffix,omitempty"`
	Headers      string `json:"headers,omitempty"` // newline-separated "Name: Value" lines

	// http connection type. The checkbox is always sent by the form, so false
	// switches certificate verification back on.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`

	// youtrack-rest write guards, newline-separated "Project:Field" entries.
	ProtectedFields string `json:"protectedFields,omitempty"`
	SetOnceFields   string `json:"setOnceFields,omitempty"`

	// ssh connection type. PrivateKey and Passphrase are secrets (stored, never
	// echoed back); AllowCommands and DenyCommands are newline-separated.
	Auth          string `json:"auth,omitempty"`
	KeyFile       string `json:"keyFile,omitempty"`
	HostKey       string `json:"hostKey,omitempty"`
	AllowCommands string `json:"allowCommands,omitempty"`
	DenyCommands  string `json:"denyCommands,omitempty"`
	PrivateKey    string `json:"privateKey,omitempty"`
	Passphrase    string `json:"passphrase,omitempty"`

	// imap connection type: sending over SMTP. The checkboxes are always sent
	// by the form, so false switches them off.
	SMTPHost      string `json:"smtpHost,omitempty"`
	SMTPPort      string `json:"smtpPort,omitempty"`
	FromName      string `json:"fromName,omitempty"`
	AllowSend     bool   `json:"allowSend,omitempty"`
	SMTPSavesSent bool   `json:"smtpSavesSent,omitempty"`

	// supabase connection type.
	ProjectRef string `json:"projectRef,omitempty"`

	// nylas connection type. FromName and AllowSend above are shared with imap.
	Region  string `json:"region,omitempty"`
	GrantID string `json:"grantId,omitempty"`

	// hetzner-cloud connection type. The checkbox is always sent by the
	// form; ProtectedResources is newline-separated.
	AllowLifecycle     bool   `json:"allowLifecycle,omitempty"`
	ProtectedResources string `json:"protectedResources,omitempty"`
}

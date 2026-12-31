package tools

import (
	"context"
	"fmt"
	"io"
	"net"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// registryLog reports what is registered on the MCP server.
var registryLog = logging.For("mux")

// Dialer is the interface for custom network dialers (e.g. WireGuard tunnels).
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// ToolDef pairs a tool definition with its handler and with what mux needs to
// know about the tool to record its calls.
type ToolDef struct {
	Tool    mcp.Tool
	Handler server.ToolHandlerFunc

	// Access says whether the tool only reads (AccessRead) or may change
	// something (AccessWrite): something that outlasts the call — a
	// record, a message, a file, a job that keeps running, a session. That
	// a call costs money does not make it a write. Every tool declares it;
	// it is what "show me what the agent changed" filters by. A tool whose
	// calls differ (a generic request, a command) declares AccessWrite and
	// narrows the single call with telemetry.SetAccess.
	//
	// A reading tool that takes output_file or output_dir writes a file on
	// the machine mux runs on when a path is passed. Such a call is
	// recorded as a write (see Declare), and the tool is not announced to
	// the client as read-only: the content of that file is chosen by the
	// far side, and its place by the agent.
	Access string
	// Secret names the arguments whose value is never recorded, in
	// addition to those the recorder recognizes by name (password, token,
	// …): the value of secret_set, for one.
	Secret []string
}

// Access classes of a tool, for ToolDef.Access.
const (
	AccessRead  = activity.AccessRead
	AccessWrite = activity.AccessWrite
)

// fileArguments are the arguments with which a tool is told where on this
// machine to put what it fetched.
var fileArguments = []string{"output_file", "output_dir"}

// Declare makes a tool known to the recorder of calls and sets the tool's
// readOnlyHint: true for a tool that declares AccessRead and can write no
// file here, false for every other. It returns the tool to register. conn
// and typ are empty for the tools mux provides itself.
func (t ToolDef) Declare(name, conn, typ string) mcp.Tool {
	tool := t.Tool
	tool.Name = name
	var files []string
	for _, arg := range fileArguments {
		if _, ok := tool.InputSchema.Properties[arg]; ok {
			files = append(files, arg)
		}
	}
	switch t.Access {
	case AccessRead:
		tool.Annotations.ReadOnlyHint = mcp.ToBoolPtr(len(files) == 0)
	case AccessWrite:
		tool.Annotations.ReadOnlyHint = mcp.ToBoolPtr(false)
	}
	telemetry.DeclareTool(name, telemetry.ToolInfo{
		Connection:      conn,
		Type:            typ,
		Access:          t.Access,
		SecretArguments: t.Secret,
		FileArguments:   files,
	})
	return tool
}

// RegisterConnection creates and registers tools for a connection on the MCP server.
// Returns the tool names registered, an optional io.Closer for resource cleanup
// (non-nil for database types with connection pools), or an error.
// The dialer parameter is optional (nil = direct TCP connection).
//
// Known connection types are defined in config.AllTypes (internal/config/types.go),
// which is the single source of truth. This switch handles the implementation-specific
// creation of tool handlers for each type.
func RegisterConnection(s *server.MCPServer, conn config.Connection, dialer Dialer) ([]string, io.Closer, error) {
	if !conn.Enabled() {
		return nil, nil, fmt.Errorf("connection %q not configured", conn.Name)
	}

	// Validate against the canonical type registry before attempting handler creation.
	if !config.ValidType(conn.Type) {
		return nil, nil, fmt.Errorf("unknown connection type %q", conn.Type)
	}

	var toolDefs []ToolDef
	var closer io.Closer
	var err error

	switch conn.Type {
	case config.TypeMariaDB:
		var mdb *MariaDB
		mdb, err = NewMariaDB(conn, dialer)
		if err == nil {
			toolDefs = mdb.Tools()
			closer = mdb
		}
	case config.TypeClickHouse:
		var ch *ClickHouse
		ch, err = NewClickHouse(conn, dialer)
		if err == nil {
			toolDefs = ch.Tools()
			closer = ch
		}
	case config.TypePostgreSQL:
		var pg *PostgreSQL
		pg, err = NewPostgreSQL(conn, dialer)
		if err == nil {
			toolDefs = pg.Tools()
			closer = pg
		}
	case config.TypeHTTP:
		var h *HTTP
		h, err = NewHTTP(conn, dialer)
		if err == nil {
			toolDefs = h.Tools()
		}
	case config.TypeFirecrawl:
		var fc *Firecrawl
		fc, err = NewFirecrawl(conn, dialer)
		if err == nil {
			toolDefs = fc.Tools()
		}
	case config.TypeBrave:
		var br *Brave
		br, err = NewBrave(conn, dialer)
		if err == nil {
			toolDefs = br.Tools()
		}
	case config.TypeOpenAI:
		var oa *OpenAI
		oa, err = NewOpenAI(conn, dialer)
		if err == nil {
			toolDefs = oa.Tools()
		}
	case config.TypeElevenLabs:
		var el *ElevenLabs
		el, err = NewElevenLabs(conn, dialer)
		if err == nil {
			toolDefs = el.Tools()
		}
	case config.TypeRecraft:
		var rc *Recraft
		rc, err = NewRecraft(conn, dialer)
		if err == nil {
			toolDefs = rc.Tools()
		}
	case config.TypeIdeogram:
		var ig *Ideogram
		ig, err = NewIdeogram(conn, dialer)
		if err == nil {
			toolDefs = ig.Tools()
		}
	case config.TypeGemini:
		var gm *Gemini
		gm, err = NewGemini(conn, dialer)
		if err == nil {
			toolDefs = gm.Tools()
		}
	case config.TypeFalAI:
		var fa *FalAI
		fa, err = NewFalAI(conn, dialer)
		if err == nil {
			toolDefs = fa.Tools()
		}
	case config.TypeMicrosoftGraph:
		var mg *MicrosoftGraph
		mg, err = NewMicrosoftGraph(conn, dialer)
		if err == nil {
			toolDefs = mg.Tools()
		}
	case config.TypeGoogleTagManager:
		var gtm *GoogleTagManager
		gtm, err = NewGoogleTagManager(conn, dialer)
		if err == nil {
			toolDefs = gtm.Tools()
		}
	case config.TypeAsana:
		var a *Asana
		a, err = NewAsana(conn, dialer)
		if err == nil {
			toolDefs = a.Tools()
		}
	case config.TypeIMAP:
		// The send tools depend on the configuration. Remove them before every
		// registration, so switching sending off takes effect even where the
		// caller kept no list of the names (connections registered at startup)
		// and even when the new configuration fails to register.
		s.DeleteTools(imapSendToolNames(conn.Name)...)
		var im *IMAP
		im, err = NewIMAP(conn, dialer)
		if err == nil {
			toolDefs = im.Tools()
		}
	case config.TypeNylas:
		// Same rule as imap, wider: the send tools, the tools that change a
		// mailbox and the administration tools all depend on the
		// configuration, so they are removed before every registration.
		s.DeleteTools(nylasConditionalToolNames(conn.Name)...)
		var ny *Nylas
		ny, err = NewNylas(conn, dialer)
		if err == nil {
			toolDefs = ny.Tools()
		}
	case config.TypeMeilisearch:
		var ms *Meilisearch
		ms, err = NewMeilisearch(conn, dialer)
		if err == nil {
			toolDefs = ms.Tools()
		}
	case config.TypeYouTrackAgile:
		var ya *YouTrackAgile
		ya, err = NewYouTrackAgile(conn, dialer)
		if err == nil {
			toolDefs = ya.Tools()
		}
	case config.TypeYouTrackREST:
		var yr *YouTrackREST
		yr, err = NewYouTrackREST(conn, dialer)
		if err == nil {
			toolDefs = yr.Tools()
		}
	case config.TypeHyperbrowser:
		var hb *Hyperbrowser
		hb, err = NewHyperbrowser(conn, dialer)
		if err == nil {
			toolDefs = hb.Tools()
		}
	case config.TypeSSH:
		var sh *SSH
		sh, err = NewSSH(conn, dialer)
		if err == nil {
			toolDefs = sh.Tools()
			closer = sh
		}
	case config.TypeSupabase:
		var sb *Supabase
		sb, err = NewSupabase(conn, dialer)
		if err == nil {
			toolDefs = sb.Tools()
		}
	case config.TypeBunq:
		// The write tools depend on read_only, so they are removed before
		// every registration (same rule as nylas).
		s.DeleteTools(bunqConditionalToolNames(conn.Name)...)
		var bq *Bunq
		bq, err = NewBunq(conn, dialer)
		if err == nil {
			toolDefs = bq.Tools()
		}
	case config.TypeHetznerCloud:
		// The write tools depend on read_only, so they are removed before
		// every registration (same rule as bunq).
		s.DeleteTools(hetznerCloudConditionalToolNames(conn.Name)...)
		var hc *HetznerCloud
		hc, err = NewHetznerCloud(conn, dialer)
		if err == nil {
			toolDefs = hc.Tools()
		}
	case config.TypeGit:
		// Passive connection type — no MCP tools.
		// Used by the git credential helper (mux git-credential) to look up
		// PATs from the vault. Visible in connection_list for discoverability.
		registryLog.Info("git credential registered", "connection", conn.Name, "host", conn.Host)
		return nil, nil, nil
	default:
		if config.IsProxyType(conn.Type) {
			return nil, nil, fmt.Errorf("proxy connections must be registered via the proxy package")
		}
		return nil, nil, fmt.Errorf("unknown connection type %q", conn.Type)
	}

	if err != nil {
		return nil, nil, err
	}

	var names []string
	for _, t := range toolDefs {
		// Prefix tool name with connection name. Connection names are
		// human-readable display names — sanitize so the result satisfies
		// the strictest MCP client pattern (^[a-zA-Z0-9_-]{1,64}$).
		prefixedName := config.SanitizeToolName(conn.Name + "_" + t.Tool.Name)
		s.AddTool(t.Declare(prefixedName, conn.Name, conn.Type), t.Handler)
		registryLog.Debug("tool registered", "tool", prefixedName, "connection", conn.Name)
		names = append(names, prefixedName)
	}
	registryLog.Info("connection registered", "connection", conn.Name, "type", conn.Type, "tools", len(names))
	return names, closer, nil
}

// RegisterBuiltin registers tools that belong to no connection: the vault,
// the configuration, the clock.
func RegisterBuiltin(s *server.MCPServer, defs ...ToolDef) {
	for _, t := range defs {
		s.AddTool(t.Declare(t.Tool.Name, "", ""), t.Handler)
		registryLog.Debug("tool registered", "tool", t.Tool.Name)
	}
}

// DefaultInstructions returns built-in instructions for connection types that have them.
// Returns empty string for types without default instructions. The connection
// is passed, not just its type, because some instructions depend on its
// configuration (an imap connection that may send says so).
func DefaultInstructions(conn config.Connection) string {
	switch conn.Type {
	case config.TypeOpenAI:
		return DefaultOpenAIInstructions
	case config.TypeElevenLabs:
		return DefaultElevenLabsInstructions
	case config.TypeRecraft:
		return DefaultRecraftInstructions
	case config.TypeIdeogram:
		return DefaultIdeogramInstructions
	case config.TypeAsana:
		return DefaultAsanaInstructions
	case config.TypeAsanaMCP:
		return DefaultAsanaMCPInstructions
	case config.TypeGemini:
		return DefaultGeminiInstructions
	case config.TypeIMAP:
		if conn.SendEnabled() {
			return DefaultIMAPInstructions + "\n" + IMAPSendInstructions
		}
		return DefaultIMAPInstructions
	case config.TypeNylas:
		return NylasInstructions(conn)
	case config.TypeGoogleWorkspace:
		return DefaultGoogleWorkspaceInstructions
	case config.TypeHyperbrowser:
		return DefaultHyperbrowserInstructions
	case config.TypeYouTrackREST:
		return DefaultYouTrackRESTInstructions
	case config.TypeSSH:
		return DefaultSSHInstructions
	case config.TypeSupabase:
		return DefaultSupabaseInstructions
	case config.TypeBunq:
		return BunqInstructions(conn)
	case config.TypeHetznerCloud:
		return HetznerCloudInstructions(conn)
	default:
		return ""
	}
}

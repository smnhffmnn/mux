package telemetry

// Attribute and event names.
//
// Everything that has an OpenTelemetry semantic convention uses it. The
// conventions for HTTP, databases, network and errors are stable. Those for
// MCP and tool calls (mcp.*, gen_ai.*) are in Development and follow
// semantic-conventions-genai v0.1.0; when they are renamed, this file is
// where mux moves with them. The activity journal does not use these names —
// internal/telemetry/processor.go maps them to its own fields — so a rename
// here never reaches a reader of the journal.
const (
	// Tool call (span kind server).
	attrMCPMethod     = "mcp.method.name"
	attrMCPSession    = "mcp.session.id"
	attrMCPProtocol   = "mcp.protocol.version"
	attrToolName      = "gen_ai.tool.name"
	attrOperationName = "gen_ai.operation.name"
	attrNetTransport  = "network.transport"
	attrErrorType     = "error.type"
	attrRPCStatus     = "rpc.status_code"
	valueExecuteTool  = "execute_tool"
	valueToolsCall    = "tools/call"
	// valueErrorToolError is the error.type of a call whose tool answered
	// with an error result. v0.1.0 of the convention names it so; its main
	// branch has moved to "_OTHER".
	valueErrorToolError = "tool_error"

	// HTTP request (span kind client).
	attrHTTPMethod   = "http.request.method"
	attrHTTPStatus   = "http.response.status_code"
	attrHTTPBodySize = "http.response.body.size"
	attrURLFull      = "url.full"
	attrServerAddr   = "server.address"
	attrServerPort   = "server.port"

	// SQL statement (span kind client).
	attrDBSystem    = "db.system.name"
	attrDBNamespace = "db.namespace"
	attrDBOperation = "db.operation.name"
	attrDBQuery     = "db.query.text" // sanitized: literals replaced
	attrDBReturned  = "db.response.returned_rows"

	// Other operations.
	attrNetProtocol = "network.protocol.name"
	attrExitCode    = "process.exit.code"

	// What has no convention.
	attrConnection      = "mux.connection.name"
	attrConnectionType  = "mux.connection.type"
	attrAccess          = "mux.tool.access"
	attrOutcome         = "mux.outcome"
	attrClientName      = "mux.client.name"
	attrClientVersion   = "mux.client.version"
	attrResultSize      = "mux.result.size"
	attrResultTruncated = "mux.result.truncated"
	attrOperationKind   = "mux.operation.kind"
	attrOperationBytes  = "mux.operation.bytes"
	attrDBAffected      = "mux.db.affected_rows"
	attrSSHUser         = "mux.ssh.user"
	attrSSHStderrBytes  = "mux.ssh.stderr_bytes"
	attrRefusalReason   = "mux.refusal.reason" // one of the Refused… codes

	// Content attributes: what an agent passed in, and what was said back
	// when something failed. They feed the journal on this machine. The
	// exporter passes only the attributes on its list (exported in
	// export.go), and these are on it only when export of content is
	// switched on.
	attrArguments     = "mux.tool.arguments"
	attrSSHCommand    = "mux.ssh.command"
	attrRefusalDetail = "mux.refusal.detail"
	attrNoteText      = "mux.note.text"
	// attrEventsDropped counts the events a call did not keep because it
	// had reached its limit.
	attrEventsDropped = "mux.events.dropped"
	attrFilePath      = "file.path"
	attrFileSize      = "file.size"

	eventFileWrite = "mux.file.write"
	eventRefusal   = "mux.refusal"
	eventNote      = "mux.note"
)

// scopeName is the instrumentation scope of every span and log record mux
// produces.
const scopeName = "github.com/smnhffmnn/mux"

// Limits of recorded text.
const (
	maxErrorText = 300
	maxDetail    = 300
)

// A call to a tool that is not registered: what is exported in place of the
// name the client sent, and the attribute the journal reads that name from.
const (
	valueUnregistered = "(unregistered)"
	attrToolRequested = "mux.tool.requested"
	// attrEndGiven marks a span whose end was given, not measured: an
	// operation recorded after the fact. Not exported, not in the journal.
	attrEndGiven = "mux.end.given"
)

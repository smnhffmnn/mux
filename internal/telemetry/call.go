package telemetry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/redact"
)

// ToolInfo is what mux knows about a tool beyond its name. It is declared
// where the tool is registered and read by the middleware on every call.
type ToolInfo struct {
	// Connection and Type name the connection the tool belongs to. Both are
	// empty for the tools mux provides itself (vault, configuration).
	Connection string
	Type       string
	// Access is activity.AccessRead or AccessWrite; empty means the tool
	// did not say, which is recorded as AccessUnknown. A tool whose calls
	// differ — a generic request, a SQL statement — declares the class
	// that fits its strongest call and narrows it per call with SetAccess.
	Access string
	// SecretArguments are arguments whose value is never recorded, in
	// addition to those recognized by name.
	SecretArguments []string
	// FileArguments are arguments that make a call write a file on the
	// machine mux runs on, at a path the agent chooses: output_file,
	// output_dir. A call of a reading tool that passes one is a write.
	FileArguments []string
}

// BlobTarget is the value of a file argument that asks for a blob instead of
// a path. A blob lies in mux's own store and is fetched from there; nothing
// is written where the agent says.
const BlobTarget = "blob"

// writesFile reports whether the arguments of a call name a path for one of
// the tool's file arguments.
func (info ToolInfo) writesFile(args map[string]any) bool {
	for _, name := range info.FileArguments {
		// As the tools read it: any case, blanks around it ignored.
		if v, _ := args[name].(string); strings.TrimSpace(v) != "" && !strings.EqualFold(strings.TrimSpace(v), BlobTarget) {
			return true
		}
	}
	return false
}

// tools maps a registered tool name to its ToolInfo.
var tools sync.Map

// DeclareTool records what mux knows about a tool. A later declaration under
// the same name replaces the earlier one, which is what a reload does.
func DeclareTool(name string, info ToolInfo) {
	if info.Access == "" {
		info.Access = activity.AccessUnknown
	}
	tools.Store(name, info)
}

// AccessOfProxied derives the access class of a tool of an upstream MCP
// server from the annotation that server sent. Only for proxied tools: a tool
// built with mcp-go's NewTool carries readOnlyHint=false whether or not its
// author thought about it, so mux's own tools declare their access.
func AccessOfProxied(t mcp.Tool) string {
	hint := t.Annotations.ReadOnlyHint
	switch {
	case hint == nil:
		return activity.AccessUnknown
	case *hint:
		return activity.AccessRead
	default:
		return activity.AccessWrite
	}
}

func toolInfo(name string) ToolInfo {
	if v, ok := tools.Load(name); ok {
		return v.(ToolInfo)
	}
	return ToolInfo{Access: activity.AccessUnknown}
}

// callState is what the helpers of this package need to reach the tool call
// they run under: its span, for events that belong to the call rather than to
// one of its operations, and what the handler reported about itself.
type callState struct {
	span trace.Span
	// quotesData is set for the tools of a database connection, whose
	// error texts quote the values of the statement that failed.
	quotesData bool

	// secrets are the values of the secret arguments of the call, for
	// keeping them out of the texts recorded with it.
	secrets []string
	// declared is the access class the call began with.
	declared string

	mu        sync.Mutex // guards the fields below
	refusal   string
	truncated bool
	access    string
	// events counts the events added to the call, eventsDropped those that
	// were not because the call had reached maxCallEvents.
	events, eventsDropped int
}

// maxCallEvents is how many events one call keeps: more than a record holds
// (activity.MaxOperations notes and MaxAuditOperations files), so the limits
// of the record decide, and few enough that a handler in a loop cannot grow
// a span without bound. The first ones stay.
const maxCallEvents = activity.MaxOperations + activity.MaxAuditOperations

// addEvent adds an event to the span of the call, unless the call is full.
func (c *callState) addEvent(name string, attrs ...attribute.KeyValue) {
	c.mu.Lock()
	full := c.events >= maxCallEvents
	if full {
		c.eventsDropped++
	} else {
		c.events++
	}
	c.mu.Unlock()
	if !full {
		c.span.AddEvent(name, trace.WithAttributes(attrs...))
	}
}

type callKey struct{}

func callFrom(ctx context.Context) *callState {
	c, _ := ctx.Value(callKey{}).(*callState)
	return c
}

// clientInfoMetaKey is where an MCP client names itself on a request that
// belongs to no session (MCP 2026-07-28). The stdio bridge uses the same key
// to pass on who is behind it.
const clientInfoMetaKey = "io.modelcontextprotocol/clientInfo"

// WithClientInfo returns the _meta of a request with the name of the client
// added, unless the request names one already. The bridge calls it: the
// instance that serves the call would otherwise see the bridge as its client.
func WithClientInfo(meta *mcp.Meta, name, version string) *mcp.Meta {
	if name == "" {
		return meta
	}
	if meta == nil {
		meta = &mcp.Meta{}
	}
	if meta.AdditionalFields == nil {
		meta.AdditionalFields = make(map[string]any)
	}
	if _, set := meta.AdditionalFields[clientInfoMetaKey]; !set {
		meta.AdditionalFields[clientInfoMetaKey] = map[string]any{"name": name, "version": version}
	}
	return meta
}

var callLog = logging.For("activity")

// ToolMiddleware records every tool call as a span. It is the outermost
// middleware of the server, and it recovers a panicking handler itself: the
// stack belongs in the log, and the call belongs in the journal as failed.
func ToolMiddleware() server.ToolHandlerMiddleware {
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (res *mcp.CallToolResult, err error) {
			name := req.Params.Name
			info := toolInfo(name)

			access := info.Access
			if access == activity.AccessRead && info.writesFile(req.GetArguments()) {
				// The tool reads the far side; this call also writes a
				// file here.
				access = activity.AccessWrite
			}
			attrs := append(callAttributes(ctx, req, name),
				attribute.String(attrAccess, access))
			if info.Connection != "" {
				attrs = append(attrs,
					attribute.String(attrConnection, info.Connection),
					attribute.String(attrConnectionType, info.Type))
			}
			args, secrets := summarizeArguments(req.GetRawArguments(), info)
			if args != "" {
				attrs = append(attrs, attribute.String(attrArguments, args))
			}

			parent, links := remoteParent(ctx, req)
			ctx, span := tracer().Start(parent, valueToolsCall+" "+name,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(attrs...),
				trace.WithLinks(links...))
			state := &callState{span: span, quotesData: isDatabase(info.Type, name), secrets: secrets, declared: access}
			ctx = context.WithValue(ctx, callKey{}, state)

			defer func() {
				if p := recover(); p != nil {
					callLog.ErrorContext(ctx, "tool handler panicked",
						"tool", name, "panic", redact.Text(fmt.Sprint(p), 300), "stack", string(debug.Stack()))
					res, err = nil, fmt.Errorf("tool %s failed with an internal error", name)
				}
				finishCall(span, state, res, err)
			}()
			return next(ctx, req)
		}
	}
}

// callAttributes are the attributes every tool call span starts with.
func callAttributes(ctx context.Context, req mcp.CallToolRequest, tool string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(attrMCPMethod, valueToolsCall),
		attribute.String(attrToolName, tool),
		attribute.String(attrOperationName, valueExecuteTool),
		attribute.String(attrNetTransport, transportOf(req)),
	}
	if v := req.Header.Get("Mcp-Protocol-Version"); v != "" {
		attrs = append(attrs, attribute.String(attrMCPProtocol, clean(v, 20)))
	}
	clientName, clientVersion, session := clientOf(ctx, req)
	if clientName != "" {
		attrs = append(attrs, attribute.String(attrClientName, clientName))
		if clientVersion != "" {
			attrs = append(attrs, attribute.String(attrClientVersion, clientVersion))
		}
	}
	if session != "" {
		attrs = append(attrs, attribute.String(attrMCPSession, session))
	}
	return attrs
}

// finishCall sets the outcome of a tool call on its span and ends it.
func finishCall(span trace.Span, state *callState, res *mcp.CallToolResult, err error) {
	defer span.End()

	state.mu.Lock()
	refusal, truncated, access := state.refusal, state.truncated, state.access
	eventsDropped := state.eventsDropped
	state.mu.Unlock()

	if access != "" {
		span.SetAttributes(attribute.String(attrAccess, access))
	}
	if eventsDropped > 0 {
		span.SetAttributes(attribute.Int(attrEventsDropped, eventsDropped))
	}
	if res != nil {
		span.SetAttributes(attribute.Int64(attrResultSize, resultSize(res)))
		if truncated {
			span.SetAttributes(attribute.Bool(attrResultTruncated, true))
		}
	}

	switch {
	case err != nil:
		span.SetAttributes(
			attribute.String(attrOutcome, activity.OutcomeError),
			attribute.String(attrErrorType, errorType(err)))
		span.SetStatus(codes.Error, state.errorText(err.Error()))
	case refusal != "":
		// To the agent a refusal is an error result, and the span says so
		// in the terms of the conventions. That mux stopped the call — as
		// it was configured to — is what the outcome adds.
		span.SetAttributes(
			attribute.String(attrOutcome, activity.OutcomeRefused),
			attribute.String(attrRefusalReason, refusal),
			attribute.String(attrErrorType, valueErrorToolError))
		span.SetStatus(codes.Error, "")
	case res != nil && res.IsError:
		span.SetAttributes(
			attribute.String(attrOutcome, activity.OutcomeError),
			attribute.String(attrErrorType, valueErrorToolError))
		span.SetStatus(codes.Error, state.errorText(resultText(res)))
	default:
		span.SetAttributes(attribute.String(attrOutcome, activity.OutcomeOK))
	}
}

// errorText is what the record keeps of the error the call ended with.
func (c *callState) errorText(text string) string {
	return errorText(text, c.quotesData, c.secrets)
}

// isDatabase reports whether a tool speaks SQL: its errors quote the values
// of the statement.
func isDatabase(connectionType, tool string) bool {
	switch connectionType {
	case "mariadb", "postgresql", "clickhouse":
		return true
	case "supabase":
		// The tools that send SQL through the management API.
		for _, suffix := range []string{"sql_query", "logs", "migrations_apply"} {
			if strings.HasSuffix(tool, suffix) {
				return true
			}
		}
	}
	return false
}

// unregisteredNote is the error of a call to a tool that is not registered.
const unregisteredNote = "tool is not registered"

// UnknownToolHook returns the server hook that records a call to a tool that
// is not registered. Such a call never reaches the middleware: the server
// answers it itself. It still belongs in the journal — an agent that keeps
// calling a tool its connection does not offer is worth seeing.
func UnknownToolHook() server.OnErrorHookFunc {
	return func(ctx context.Context, _ any, method mcp.MCPMethod, message any, err error) {
		if method != mcp.MethodToolsCall || !errors.Is(err, server.ErrToolNotFound) {
			return
		}
		req, ok := message.(*mcp.CallToolRequest)
		if !ok || req == nil {
			return
		}
		// The name is whatever the client sent: it goes into an attribute,
		// bounded, and stays out of the span name.
		// The name is whatever the client sent — free text. The journal
		// keeps it; what is exported names the tool by what it is, a tool
		// mux does not have.
		name := clean(req.Params.Name, 128)
		attrs := append(callAttributes(ctx, *req, valueUnregistered),
			attribute.String(attrToolRequested, name),
			attribute.String(attrAccess, activity.AccessUnknown),
			attribute.String(attrOutcome, activity.OutcomeError),
			attribute.Int(attrRPCStatus, mcp.INVALID_PARAMS))
		// What the agent tried to do with it is the interesting part: by
		// the general rules, since nothing is known about the tool.
		if args, _ := summarizeArguments(req.GetRawArguments(), ToolInfo{}); args != "" {
			attrs = append(attrs, attribute.String(attrArguments, args))
		}
		parent, links := remoteParent(ctx, *req)
		_, span := tracer().Start(parent, valueToolsCall,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attrs...),
			trace.WithLinks(links...))
		// The conventions do not count an invalid request as an error of
		// the server; the journal shows it as one through the outcome.
		span.SetAttributes(attribute.String(attrNoteText, unregisteredNote))
		span.End()
	}
}

// Reasons a call is refused for. The code is what a record is filtered by and
// what an exported span carries; the wording for the agent is the detail.
const (
	// RefusedReadOnly: the connection is read-only and the call would
	// change something.
	RefusedReadOnly = "read_only"
	// RefusedPolicy: a rule of the connection names what may be done — an
	// allow or deny list of commands, of paths, of request methods — and
	// the call is outside it.
	RefusedPolicy = "policy"
	// RefusedProtected: the call would change something the connection
	// marks as protected: a field, a resource, a set-once value.
	RefusedProtected = "protected"
	// RefusedPath: the call names a file on the machine running mux that
	// tools may not read or write.
	RefusedPath = "path"
	// RefusedLocked: the secret the call needs is in a locked vault.
	RefusedLocked = "locked"
)

// Refuse reports that a rule of the connection forbids the call, and returns
// the error result for the agent. A guard uses it instead of building the
// error result itself:
//
//	return telemetry.Refuse(ctx, telemetry.RefusedReadOnly, "connection is read-only"), nil
//
// The call is then recorded with the outcome "refused", which is what tells
// "mux stopped this" apart from "this went wrong". reason is one of the
// Refused… codes; detail is the message the agent gets, kept in the journal
// and not exported.
func Refuse(ctx context.Context, reason, detail string) *mcp.CallToolResult {
	MarkRefused(ctx, reason, detail)
	return mcp.NewToolResultError(detail)
}

// MarkRefused is the half of Refuse for a guard that builds its own result.
func MarkRefused(ctx context.Context, reason, detail string) {
	c := callFrom(ctx)
	if c == nil {
		return
	}
	c.mu.Lock()
	first := c.refusal == ""
	if first {
		c.refusal = reason
	}
	c.mu.Unlock()
	if first {
		// Not through addEvent: the refusal is recorded however much the
		// call has noted before it.
		c.span.AddEvent(eventRefusal, trace.WithAttributes(
			attribute.String(attrRefusalReason, reason),
			attribute.String(attrRefusalDetail, said(unmaskSecrets(redact.Text(maskSecrets(detail, c.secrets), maxDetail), c.secrets)))))
	}
}

// SetAccess narrows the access class of the running call: a generic tool
// knows only from its arguments whether this call reads or writes.
func SetAccess(ctx context.Context, access string) {
	if c := callFrom(ctx); c != nil {
		c.mu.Lock()
		c.access = access
		c.mu.Unlock()
		// On the span at once, not only when the call ends: a call that is
		// interrupted is recorded with what it was known to be doing.
		c.span.SetAttributes(attribute.String(attrAccess, access))
	}
}

// Truncated reports that the result of the call was cut at a size limit —
// the agent got less than the remote system sent. what names what was cut
// and where ("response body at 512 KB").
func Truncated(ctx context.Context, what string) {
	c := callFrom(ctx)
	if c == nil {
		return
	}
	c.mu.Lock()
	c.truncated = true
	c.mu.Unlock()
	c.addEvent(eventNote, attribute.String(attrNoteText, said("cut: "+redact.Text(what, maxDetail))))
}

// transportOf names how the request reached mux, in the terms of the
// network.transport attribute.
func transportOf(req mcp.CallToolRequest) string {
	if req.Header != nil {
		return "tcp"
	}
	return "pipe"
}

// clientOf returns who made the call. A client names itself in the _meta of
// the request or, with a session, at its start; the session is empty for a
// request that belongs to none. All three are the client's own words.
func clientOf(ctx context.Context, req mcp.CallToolRequest) (name, version, session string) {
	if s := server.ClientSessionFromContext(ctx); s != nil {
		session = sessionRef(s.SessionID())
		if ci, ok := s.(server.SessionWithClientInfo); ok {
			info := ci.GetClientInfo()
			name, version = info.Name, info.Version
		}
	}
	if m := req.Params.Meta; m != nil {
		if raw, ok := m.AdditionalFields[clientInfoMetaKey].(map[string]any); ok {
			if n, _ := raw["name"].(string); n != "" {
				name = n
				version, _ = raw["version"].(string)
			}
		}
	}
	return clean(name, 64), clean(version, 32), session
}

// sessionRef turns a session ID into a reference that tells sessions apart
// without being the ID. On the loopback listener the session ID is all a
// client needs to act as that session; a journal is no place for it.
//
// A process serving stdio has one session, and mcp-go gives it the same ID
// in every such process. The reference then stands for the process.
func sessionRef(id string) string {
	if id == "" {
		return ""
	}
	if id == stdioSessionID {
		id += processNonce()
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}

// stdioSessionID is the session ID of mcp-go's stdio server.
const stdioSessionID = "stdio"

// processNonce is a random value that lasts as long as the process.
var processNonce = sync.OnceValue(func() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprint(os.Getpid())
	}
	return hex.EncodeToString(b[:])
})

// clean bounds a value a client chose for itself before it is recorded, and
// removes what could mislead whoever reads it: control characters, and the
// characters that reorder or hide text.
func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if redact.Unprintable(r) {
			return -1
		}
		return r
	}, s)
	return activity.CutText(s, max)
}

// traceContext carries a trace across a process boundary as traceparent and
// tracestate. Baggage is deliberately left out: mux has no use for it, and
// what a client put there is not mux's to hand on.
var traceContext = propagation.TraceContext{}

// remoteParent continues the trace of a client that sent W3C trace context:
// in the _meta of the request, which is where the MCP specification puts it,
// or else in the HTTP headers of the request. When both are there, _meta
// names the parent and the header context becomes a link.
func remoteParent(ctx context.Context, req mcp.CallToolRequest) (context.Context, []trace.Link) {
	var fromHeader trace.SpanContext
	if req.Header != nil {
		fromHeader = identity(trace.SpanContextFromContext(
			traceContext.Extract(context.Background(), propagation.HeaderCarrier(req.Header))))
	}
	if m := req.Params.Meta; m != nil {
		carrier := metaCarrier{m.AdditionalFields}
		if carrier.Get("traceparent") != "" {
			sc := identity(trace.SpanContextFromContext(traceContext.Extract(context.Background(), carrier)))
			if sc.IsValid() {
				parent := trace.ContextWithRemoteSpanContext(ctx, sc)
				if fromHeader.IsValid() && !fromHeader.Equal(sc) {
					return parent, []trace.Link{{SpanContext: fromHeader}}
				}
				return parent, nil
			}
		}
	}
	if fromHeader.IsValid() {
		return trace.ContextWithRemoteSpanContext(ctx, fromHeader), nil
	}
	return ctx, nil
}

// identity reduces the trace context a client sent to what mux takes from
// it: the IDs and the sampling flag. The tracestate is the client's own
// data; on a span or on a link it would travel on to the collector and to
// upstream servers.
func identity(sc trace.SpanContext) trace.SpanContext {
	if !sc.IsValid() {
		return sc
	}
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    sc.TraceID(),
		SpanID:     sc.SpanID(),
		TraceFlags: sc.TraceFlags(),
		Remote:     true,
	})
}

// CallContext returns ctx with the span of the tool call it belongs to in
// place of whatever span it carries. Inside an operation — a request, a
// statement — the context carries the span of that operation, and a log
// record written with it would be filed under the operation, where nobody
// asks: the records of a call are found by the ID of the call.
func CallContext(ctx context.Context) context.Context {
	if c := callFrom(ctx); c != nil {
		return trace.ContextWithSpan(ctx, c.span)
	}
	return ctx
}

// InjectMeta writes the trace context of ctx into the _meta of a request mux
// forwards to an upstream MCP server. It does so only for a span that is
// exported: a parent that exists nowhere would break the upstream's trace
// instead of extending it.
func InjectMeta(ctx context.Context, meta *mcp.Meta) *mcp.Meta {
	if sc := trace.SpanContextFromContext(ctx); !sc.IsValid() || !sc.IsSampled() || !tracesExported.Load() {
		return meta
	}
	if meta == nil {
		meta = &mcp.Meta{}
	}
	if meta.AdditionalFields == nil {
		meta.AdditionalFields = make(map[string]any)
	}
	traceContext.Inject(ctx, metaCarrier{meta.AdditionalFields})
	return meta
}

// metaCarrier reads and writes trace context in the _meta of an MCP request.
type metaCarrier struct{ fields map[string]any }

func (c metaCarrier) Get(key string) string {
	v, _ := c.fields[key].(string)
	if len(v) > 512 {
		// Longer than any trace context has reason to be.
		return ""
	}
	return v
}

func (c metaCarrier) Set(key, value string) { c.fields[key] = value }

func (c metaCarrier) Keys() []string {
	keys := make([]string, 0, len(c.fields))
	for k := range c.fields {
		keys = append(keys, k)
	}
	return keys
}

// resultSize is the size of what a call returned: the text and the encoded
// data of every content part, in bytes.
func resultSize(res *mcp.CallToolResult) int64 {
	var n int64
	for _, c := range res.Content {
		switch x := c.(type) {
		case mcp.TextContent:
			n += int64(len(x.Text))
		case mcp.ImageContent:
			n += int64(len(x.Data))
		case mcp.AudioContent:
			n += int64(len(x.Data))
		case mcp.EmbeddedResource:
			switch r := x.Resource.(type) {
			case mcp.TextResourceContents:
				n += int64(len(r.Text))
			case mcp.BlobResourceContents:
				n += int64(len(r.Blob))
			}
		}
	}
	return n
}

// resultText is the text of an error result.
func resultText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(mcp.TextContent); ok && t.Text != "" {
			return t.Text
		}
	}
	return "tool returned an error"
}

// errorType is the error.type of a Go error: a word for the well-known
// conditions, else the type of the innermost error that has one worth
// naming.
func errorType(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	for {
		next := errors.Unwrap(err)
		if next == nil {
			break
		}
		err = next
	}
	t := fmt.Sprintf("%T", err)
	if t == "*errors.errorString" || t == "*fmt.wrapError" || t == "*fmt.wrapErrors" {
		return "_OTHER"
	}
	return t
}

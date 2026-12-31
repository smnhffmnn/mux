// Package activity is the journal of what agents do through mux: one record
// per tool call, with the operations mux carried out for it.
//
// The records are derived from OpenTelemetry spans (internal/telemetry feeds
// them in) and kept in two places: a JSON Lines file in the state directory,
// shared by every mux process on the machine and bounded by rotation, and —
// for the calls that have not ended yet, and as a fallback when the file
// cannot be written — the memory of the process.
package activity

import (
	"encoding/json"
	"path"
	"strings"
	"time"
)

// FileName is the name of the journal inside the state directory.
const FileName = "activity.jsonl"

// SchemaVersion is the "v" of every record. It changes when a reader of
// version n could misread a record of version n+1, not when a field is added.
const SchemaVersion = 1

// Outcomes of a call.
const (
	OutcomeOK      = "ok"
	OutcomeError   = "error"
	OutcomeRefused = "refused"
	// OutcomeInterrupted is written for a call that was still running when
	// its process shut down.
	OutcomeInterrupted = "interrupted"
	// OutcomeUnfinished is never written. A reader gives it to a call whose
	// start is in the journal and whose end is not: the call is still
	// running in another process, or that process died before the call
	// ended.
	OutcomeUnfinished = "unfinished"
)

// EventStart marks the line written when a call starts. The record of the
// call follows when it ends; the two share their span ID.
const EventStart = "start"

// Access classes of a tool, from its own declaration.
const (
	AccessRead    = "read"
	AccessWrite   = "write"
	AccessUnknown = "unknown"
)

// OriginMux marks a record of something mux did on its own, outside any tool
// call, through a client that records its requests: a connection test, a
// token refreshed between two calls.
const OriginMux = "mux"

// Limits of a record.
const (
	// MaxOperations is how many requests, upstream calls and notes a record
	// keeps: the first ones. A crawl or a poller makes thousands, and the
	// two-hundredth says nothing the first did not.
	MaxOperations = 200
	// MaxAuditOperations is how many statements, commands, mail sessions,
	// files written and refusals a record keeps — what an audit asks for.
	// The limit is there to bound a record, not to be met.
	MaxAuditOperations = 2000
)

// Record is one entry of the journal.
type Record struct {
	V int `json:"v"`
	// Event is EventStart on the line written at the start of a call and
	// empty on the record of the call.
	Event string    `json:"event,omitempty"`
	Time  time.Time `json:"time"` // when the call started

	// SpanID identifies the call. TraceID ties it to what else happened in
	// the same trace: a client that sends trace context puts every call of
	// one piece of work into one trace.
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
	// ParentSpanID is set when the client sent trace context: the span on
	// the client's side that this call continues.
	ParentSpanID string `json:"parent_span_id,omitempty"`

	// Origin is OriginMux for a record without a tool call behind it.
	Origin string `json:"origin,omitempty"`
	// Name is the span name of such a record ("GET", "imap").
	Name string `json:"name,omitempty"`

	Tool           string  `json:"tool,omitempty"`
	Connection     string  `json:"connection,omitempty"`
	ConnectionType string  `json:"connection_type,omitempty"`
	Access         string  `json:"access,omitempty"`
	Client         *Client `json:"client,omitempty"`
	Session        string  `json:"session,omitempty"`

	// DurationMS and Outcome are absent on a start line: the call has
	// neither yet.
	DurationMS int64  `json:"duration_ms,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Error      string `json:"error,omitempty"`
	Refusal    string `json:"refusal,omitempty"`

	// Arguments is the summary of what the agent passed, as a JSON object.
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    *Result         `json:"result,omitempty"`

	// UpstreamErrors counts the operations that failed, whatever the tool
	// made of it: several tools hand an upstream "HTTP 404" back as text.
	UpstreamErrors    int         `json:"upstream_errors,omitempty"`
	Operations        []Operation `json:"operations,omitempty"`
	OperationsDropped int         `json:"operations_dropped,omitempty"`

	PID int `json:"pid"`
	// Run identifies the process that wrote the record across restarts: a
	// PID alone repeats, in a container it is always 1.
	Run string `json:"run,omitempty"`

	// Running is true for a call this process knows to be in progress. It
	// is set by the store for its answers and never written to the file.
	// DurationMS is then the time since the start.
	Running bool `json:"running,omitempty"`
}

// Client is who made the call, as the MCP client describes itself.
type Client struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// Result describes what a call returned without holding any of it.
type Result struct {
	Bytes     int64 `json:"bytes"`
	Truncated bool  `json:"truncated,omitempty"`
}

// Operation kinds.
const (
	KindHTTP    = "http"
	KindMCP     = "mcp"
	KindDB      = "db"
	KindSSH     = "ssh"
	KindMail    = "mail"
	KindFile    = "file"
	KindRefusal = "refusal"
	KindNote    = "note"
	// KindSpan is a span of an instrumentation mux does not know.
	KindSpan = "span"
)

// Operation is one thing mux did to carry a call out.
type Operation struct {
	Kind string `json:"kind"`
	// Name is the verb: the HTTP method, the SQL operation, the SSH tool,
	// the upstream tool name.
	Name string `json:"name,omitempty"`
	// Target is where it went: a host, a database, a path on this machine.
	Target string `json:"target,omitempty"`
	// OffsetMS is the time between the start of the call and the start of
	// the operation.
	OffsetMS   int64 `json:"offset_ms"`
	DurationMS int64 `json:"duration_ms,omitempty"`
	// Status is the HTTP status code.
	Status   int   `json:"status,omitempty"`
	ExitCode *int  `json:"exit_code,omitempty"`
	Bytes    int64 `json:"bytes,omitempty"`
	// StderrBytes is what a remote command wrote to stderr.
	StderrBytes int64 `json:"stderr_bytes,omitempty"`
	// Rows is how many rows a statement returned or changed.
	Rows *int64 `json:"rows,omitempty"`
	// Detail is the URL (query values redacted), the statement (literals
	// replaced), the command line, the wording of a refusal, the text of a
	// note.
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
	// Refused is set on an operation that was not carried out because a
	// rule forbids it: the code of the refusal.
	Refused string `json:"refused,omitempty"`
	// Unfinished is set on an operation that was still under way when the
	// call ended or was interrupted. DurationMS is then how long it had
	// been running.
	Unfinished bool `json:"unfinished,omitempty"`
}

// Limited reports whether the operation is of a kind a record keeps only
// MaxOperations of.
func (o Operation) Limited() bool {
	switch o.Kind {
	case KindHTTP, KindMCP, KindNote, KindSpan:
		return true
	}
	return false
}

// Failed reports whether the operation went wrong on the far side.
func (o Operation) Failed() bool {
	if o.Error != "" || o.Status >= 400 {
		return true
	}
	return o.ExitCode != nil && *o.ExitCode != 0
}

// HasErrors reports whether the call failed, was refused or interrupted, or
// met an error on the far side that the tool passed on as an ordinary result.
// It is what every reader means by "calls with errors". A call that has not
// ended has none yet.
func (r Record) HasErrors() bool {
	switch r.Outcome {
	case OutcomeError, OutcomeRefused, OutcomeInterrupted:
		return true
	}
	return r.UpstreamErrors > 0
}

// ParseRecord reads one line of the journal. It reports false for anything
// that is not a record this version understands.
func ParseRecord(line []byte) (Record, bool) {
	var r Record
	if err := json.Unmarshal(line, &r); err != nil {
		return Record{}, false
	}
	if r.V != SchemaVersion || r.Time.IsZero() {
		return Record{}, false
	}
	return r, true
}

// Filter selects records. The zero value selects everything.
type Filter struct {
	// Connection is the exact name of a connection.
	Connection string
	// Tool is a tool name or a pattern with * and ?.
	Tool string
	// Errors keeps only records for which HasErrors is true.
	Errors bool
	// Writes keeps only calls that may have changed something: every call
	// whose tool is not known to only read.
	Writes bool
	// Outcome keeps only calls with that outcome.
	Outcome string
	// Client keeps only calls of clients with that name.
	Client string
	// Span is a span ID or a prefix of one: the call itself.
	Span string
	// Origin keeps records of that origin. Empty means tool calls only —
	// what mux does on its own is asked for with OriginMux, or with "*"
	// for both.
	Origin string
	// Trace is a trace ID or a prefix of one.
	Trace string
	// OperationKind keeps only records with an operation of that kind.
	OperationKind string
	// Since and Until bound the start time; zero means unbounded.
	Since time.Time
	Until time.Time
}

// Match reports whether r passes the filter.
func (f Filter) Match(r Record) bool {
	if f.Connection != "" && r.Connection != f.Connection {
		return false
	}
	if f.Tool != "" {
		if ok, err := path.Match(f.Tool, r.Tool); err != nil || !ok {
			return false
		}
	}
	if f.Errors && !r.HasErrors() {
		return false
	}
	if f.Writes && (r.Access == AccessRead || r.Tool == "") {
		return false
	}
	if f.Outcome != "" && r.Outcome != f.Outcome {
		return false
	}
	if f.Client != "" && (r.Client == nil || r.Client.Name != f.Client) {
		return false
	}
	if f.Span != "" && !strings.HasPrefix(r.SpanID, strings.ToLower(f.Span)) {
		return false
	}
	switch f.Origin {
	case "*":
	case "":
		if r.Origin != "" {
			return false
		}
	default:
		if r.Origin != f.Origin {
			return false
		}
	}
	if f.Trace != "" && !strings.HasPrefix(r.TraceID, strings.ToLower(f.Trace)) {
		return false
	}
	if f.OperationKind != "" {
		found := false
		for _, op := range r.Operations {
			if op.Kind == f.OperationKind {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if !f.Since.IsZero() && r.Time.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && r.Time.After(f.Until) {
		return false
	}
	return true
}

// CutText shortens s to at most max bytes without splitting a character, and
// marks the cut.
func CutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

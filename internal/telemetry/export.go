package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/redact"
)

// ExportOptions is the [telemetry] section of the configuration.
type ExportOptions struct {
	// Endpoint is the base URL of an OTLP/HTTP collector, without the
	// signal path; mux appends /v1/traces and /v1/logs. The value "env"
	// takes the endpoint — and everything else — from the standard
	// OTEL_EXPORTER_OTLP_* variables. Empty means no export.
	Endpoint string
	// Headers are sent with every export request. They carry the
	// credential of the collector and come from the secret store.
	Headers map[string]string
	// Traces and Logs select the signals; nil means on.
	Traces *bool
	Logs   *bool
	// Content exports what otherwise stays on the machine: tool arguments,
	// SSH command lines, error texts, the wording of refusals and notes.
	Content bool
}

// EndpointEnv gives mux its export endpoint from the environment; it wins
// over the configuration file, like the other MUX_ variables.
//
// mux does not start exporting because OTEL_EXPORTER_OTLP_ENDPOINT is set:
// a stdio instance inherits the environment of the agent that started it,
// and telemetry configured for that agent is not a decision about mux. The
// value "env" is that decision.
const EndpointEnv = "MUX_TELEMETRY_ENDPOINT"

// endpointFromEnv is the Endpoint value that defers to OTEL_EXPORTER_OTLP_*.
const endpointFromEnv = "env"

type export struct {
	enabled bool
	// endpoint is the base URL, or "" when the OTEL_ variables decide.
	endpoint string
	headers  map[string]string
	traces   bool
	logs     bool
	content  bool
	// problem says why an export that was asked for is off.
	problem string
}

func resolveExport(o ExportOptions) export {
	e := export{
		headers: o.Headers,
		traces:  o.Traces == nil || *o.Traces,
		logs:    o.Logs == nil || *o.Logs,
		content: o.Content,
	}
	endpoint := strings.TrimSpace(os.Getenv(EndpointEnv))
	if endpoint == "" {
		endpoint = strings.TrimSpace(o.Endpoint)
	}
	if endpoint == "" {
		return e
	}
	// OTEL_SDK_DISABLED is the specification's switch for "no telemetry".
	// The Go SDK does not read it; here it means what an operator who sets
	// it expects for export. The journal is not telemetry and stays.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		e.problem = "OTEL_SDK_DISABLED is set"
		return e
	}
	if strings.EqualFold(endpoint, endpointFromEnv) {
		common := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""
		e.traces = e.traces && (common || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "")
		e.logs = e.logs && (common || os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "")
		if !e.traces && !e.logs {
			e.problem = "endpoint is \"env\" but no OTEL_EXPORTER_OTLP_ENDPOINT is set"
			return e
		}
	} else {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			e.problem = "endpoint is not an http or https URL"
			return e
		}
		e.endpoint = strings.TrimRight(endpoint, "/")
	}
	// mux speaks OTLP over HTTP. The most common quick-start value is
	// "grpc" with port 4317; posting protobuf at a gRPC port fails in ways
	// that are tedious to recognize, so say it up front.
	for _, name := range []string{"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(name)), "grpc") {
			e.problem = name + " is grpc; mux exports over http/protobuf (port 4318 on most collectors)"
			return e
		}
	}
	e.enabled = e.traces || e.logs
	return e
}

// exportHeaders returns the headers to hand to an exporter, and whether to
// hand it any. With an endpoint of mux's own the headers are mux's own too —
// those of the secret store, or none: OTEL_EXPORTER_OTLP_HEADERS in the
// environment of a stdio instance is the credential of the agent's
// telemetry, and must not travel to mux's collector because mux was given
// no headers. With the endpoint taken from the environment, its headers
// come from there as well, unless the secret store has some.
func (e export) exportHeaders() (map[string]string, bool) {
	if len(e.headers) > 0 {
		return e.headers, true
	}
	if e.endpoint != "" {
		return map[string]string{}, true
	}
	return nil, false
}

// describe names the destination for the log and the desktop app: host and
// path, no credentials.
func (e export) describe() string {
	raw := e.endpoint
	if raw == "" {
		raw = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "endpoint from the environment"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// exportClient is the HTTP client of the exporters. It is deliberately not
// built with Transport: a request that delivers records must not become a
// record.
func newTraceExport(ctx context.Context, e export) (sdktrace.SpanProcessor, error) {
	var opts []otlptracehttp.Option
	if e.endpoint != "" {
		opts = append(opts, otlptracehttp.WithEndpointURL(e.endpoint+"/v1/traces"))
	}
	if headers, set := e.exportHeaders(); set {
		opts = append(opts, otlptracehttp.WithHeaders(headers))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return sdktrace.NewBatchSpanProcessor(&exportFilter{next: exp, content: e.content}), nil
}

func newLogExport(ctx context.Context, e export, res *resource.Resource) (*sdklog.LoggerProvider, error) {
	var opts []otlploghttp.Option
	if e.endpoint != "" {
		opts = append(opts, otlploghttp.WithEndpointURL(e.endpoint+"/v1/logs"))
	}
	if headers, set := e.exportHeaders(); set {
		opts = append(opts, otlploghttp.WithHeaders(headers))
	}
	exp, err := otlploghttp.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)),
	), nil
}

// ParseHeaders reads headers in the format of OTEL_EXPORTER_OTLP_HEADERS:
// name=value pairs separated by commas, values URL-encoded. An error names
// the position of the pair it is about and nothing of its text: the headers
// are a credential, and the error is logged.
func ParseHeaders(s string) (map[string]string, error) {
	headers := make(map[string]string)
	for i, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, value, ok := strings.Cut(pair, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			return nil, fmt.Errorf("entry %d is not name=value (a comma inside a value is written %%2C)", i+1)
		}
		decoded, err := url.PathUnescape(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("entry %d: the value is not URL-encoded", i+1)
		}
		headers[name] = decoded
	}
	return headers, nil
}

// exported lists the attributes that leave the machine with a span or one of
// its events. It is a list of what may go, not of what may not: an attribute
// added to a span tomorrow stays local until someone decides otherwise here.
var exported = map[attribute.Key]bool{
	attrMCPMethod: true, attrMCPSession: true, attrMCPProtocol: true,
	attrToolName: true, attrOperationName: true, attrNetTransport: true,
	attrErrorType: true, attrRPCStatus: true,
	attrHTTPMethod: true, attrHTTPStatus: true, attrHTTPBodySize: true,
	attrURLFull: true, attrServerAddr: true, attrServerPort: true,
	attrDBSystem: true, attrDBNamespace: true, attrDBOperation: true,
	attrDBQuery: true, attrDBReturned: true, attrDBAffected: true,
	attrNetProtocol: true, attrExitCode: true,
	attrConnection: true, attrConnectionType: true, attrAccess: true,
	attrOutcome: true, attrClientName: true, attrClientVersion: true,
	attrResultSize: true, attrResultTruncated: true,
	attrOperationKind: true, attrOperationBytes: true,
	attrSSHUser: true, attrSSHStderrBytes: true,
	attrRefusalReason: true, attrFileSize: true,
}

// exportedContent lists what goes in addition when export of content is on.
var exportedContent = map[attribute.Key]bool{
	attrArguments: true, attrSSHCommand: true, attrRefusalDetail: true,
	attrNoteText: true, attrFilePath: true,
}

// exportFilter is the last step before the exporter. A span cannot be
// changed once it has ended, and the journal needs what the collector must
// not get — so the exporter is handed a view of each span that shows only
// the attributes on the lists above and, without content, no error text.
type exportFilter struct {
	next    sdktrace.SpanExporter
	content bool
}

func (f *exportFilter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = exportedSpan{ReadOnlySpan: s, content: f.content}
	}
	return f.next.ExportSpans(ctx, out)
}

func (f *exportFilter) Shutdown(ctx context.Context) error { return f.next.Shutdown(ctx) }

// exportedSpan is a span as the exporter sees it.
type exportedSpan struct {
	sdktrace.ReadOnlySpan
	content bool
}

func (s exportedSpan) keep(in []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(in))
	for _, kv := range in {
		if exported[kv.Key] || (s.content && exportedContent[kv.Key]) {
			out = append(out, kv)
		}
	}
	return out
}

func (s exportedSpan) Attributes() []attribute.KeyValue {
	return s.keep(s.ReadOnlySpan.Attributes())
}

func (s exportedSpan) Events() []sdktrace.Event {
	in := s.ReadOnlySpan.Events()
	out := make([]sdktrace.Event, len(in))
	for i, e := range in {
		e.Attributes = s.keep(e.Attributes)
		out[i] = e
	}
	return out
}

// Status drops the description: it is the error text, written by whoever
// failed, and counts as content.
func (s exportedSpan) Status() sdktrace.Status {
	st := s.ReadOnlySpan.Status()
	if !s.content && st.Code == codes.Error {
		st.Description = ""
	}
	return st
}

// exportedLog lists the text attributes of a log record that leave the
// machine without content: names from mux's own configuration and values
// from a fixed set. Like the list for spans it says what may go — a record
// written tomorrow with an attribute nobody listed keeps it at home. Numbers
// and booleans always go; they carry counts, sizes and durations.
var exportedLog = map[string]bool{
	"connection": true, "connections": true, "type": true, "tool": true, "tools": true,
	"outcome": true, "refusal": true, "client": true, "tunnel": true, "tunnels": true,
	"store": true, "key": true, "keys": true, "mode": true, "version": true,
	"method": true, "status": true, "state": true, "provider": true, "component": true,
	"channel": true, "notifier": true, "section": true, "action": true, "level": true,
	"format": true, "signal": true,
}

// logSink exports the diagnostic log.
type logSink struct {
	logger otellog.Logger
	// content says whether what a record quotes — a command line, a path,
	// an error text — is exported with it.
	content bool
}

func newLogSink(lp *sdklog.LoggerProvider, content bool) *logSink {
	return &logSink{logger: lp.Logger(scopeName), content: content}
}

// exports reports whether a record is exported at all.
func (s *logSink) exports(e logging.Entry) bool {
	switch {
	case e.Level < slog.LevelInfo:
		// Debug detail is for the machine it happens on.
		return false
	case e.Component == "telemetry":
		// What the export itself has to say must not be exported: a
		// collector that is down would be told so through the collector.
		return false
	case e.Unsampled:
		// Written under a call the client asked to be left out of its
		// trace. The call is recorded here and goes nowhere.
		return false
	case e.Component == "stdlib" && !s.content:
		// A line a library wrote through the standard logger: its text is
		// not mux's and may quote anything.
		return false
	}
	return true
}

func (s *logSink) Write(e logging.Entry) {
	if !s.exports(e) {
		return
	}
	var r otellog.Record
	r.SetTimestamp(e.Time)
	r.SetObservedTimestamp(e.Time)
	r.SetSeverity(severityOf(e.Level))
	r.SetSeverityText(e.Level.String())
	// Messages are constants of mux's code — except those of the standard
	// logger, which get here only with content on.
	r.SetBody(attribute.StringValue(redact.Text(e.Message, 0)))
	if e.Component != "" {
		r.AddAttributes(attribute.String("mux.component", e.Component))
	}
	for _, a := range e.Attrs {
		if kv, ok := s.attribute(a); ok {
			r.AddAttributes(kv)
		}
	}

	// The SDK takes the trace of a record from the context it is emitted
	// with; a sink gets the IDs, so the context is rebuilt from them.
	ctx := context.Background()
	if tid, err := trace.TraceIDFromHex(e.TraceID); err == nil {
		if sid, err := trace.SpanIDFromHex(e.SpanID); err == nil {
			ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
				TraceID:    tid,
				SpanID:     sid,
				TraceFlags: trace.FlagsSampled,
			}))
		}
	}
	s.logger.Emit(ctx, r)
}

// attribute converts an attribute of a log record for export, and reports
// whether it is exported. Text that is exported passes through the scrubber
// on its way out: the log is written by mux's own code, but an error text in
// it may quote what a remote system said.
func (s *logSink) attribute(a logging.Attr) (attribute.KeyValue, bool) {
	switch v := a.Value.(type) {
	case bool:
		return attribute.Bool(a.Key, v), true
	case int64:
		return attribute.Int64(a.Key, v), true
	case uint64:
		return attribute.Int64(a.Key, int64(v)), true
	case float64:
		return attribute.Float64(a.Key, v), true
	}
	if !s.content && !exportedLog[a.Key] {
		return attribute.KeyValue{}, false
	}
	switch v := a.Value.(type) {
	case string:
		return attribute.String(a.Key, redact.Text(v, 0)), true
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			out[i] = redact.Text(item, 0)
		}
		return attribute.StringSlice(a.Key, out), true
	default:
		return attribute.String(a.Key, redact.Text(fmt.Sprint(v), 0)), true
	}
}

// severityOf maps a slog level to the severity number of the OpenTelemetry
// log data model.
func severityOf(l slog.Level) otellog.Severity {
	switch {
	case l < slog.LevelInfo:
		return otellog.SeverityDebug
	case l < slog.LevelWarn:
		return otellog.SeverityInfo
	case l < slog.LevelError:
		return otellog.SeverityWarn
	default:
		return otellog.SeverityError
	}
}

// errorHandler logs what the SDK reports — in practice, a collector that
// cannot be reached. One line when it starts, then one every ten minutes
// with the count: an unreachable collector must not fill the log.
type errorHandler struct {
	mu         sync.Mutex // guards last and suppressed
	last       time.Time
	suppressed int
}

func newErrorHandler() *errorHandler { return &errorHandler{} }

func (h *errorHandler) Handle(err error) {
	if err == nil {
		return
	}
	h.mu.Lock()
	if !h.last.IsZero() && time.Since(h.last) < 10*time.Minute {
		h.suppressed++
		h.mu.Unlock()
		return
	}
	suppressed := h.suppressed
	h.last, h.suppressed = time.Now(), 0
	h.mu.Unlock()
	telemetryLog.Warn("export failed", logging.Err(err), "failures_since_last_report", suppressed)
}

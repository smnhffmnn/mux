// Package telemetry instruments mux with OpenTelemetry.
//
// Every tool call is a span of kind server (ToolMiddleware), and everything
// mux does to carry the call out is a span of kind client below it — an HTTP
// request (Transport), a SQL statement (StartDB), an SSH command (StartSSH),
// a mail session (StartMail), a call to an upstream MCP server (StartMCP).
// What happens at a moment — a file written, a call refused — is a span
// event (FileWritten, Refuse, Note). Handlers never touch a span themselves:
// they call these helpers, so how a fact is emitted can change in one place.
//
// The spans have two consumers. The activity journal (internal/activity) is
// always fed: it is what the command line, the desktop app and the HTTP
// endpoints read, and it needs nothing outside the machine. An OTLP exporter
// is added when mux is given an endpoint; the diagnostic log
// (internal/logging) is exported through the same switch.
//
// See docs/observability.md for the model, the names and the rules.
package telemetry

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
)

var telemetryLog = logging.For("telemetry")

// Options configures Setup.
type Options struct {
	// Store receives the activity records. Nil means no journal — spans are
	// still created, for export.
	Store *activity.Store
	// LogCalls writes one line per ended tool call to the diagnostic log.
	LogCalls bool
	// Version is the version of mux, for the resource of exported records.
	Version string
	// InstallationID identifies this installation across restarts, for the
	// resource. May be empty.
	InstallationID string
	// Export configures the OTLP export.
	Export ExportOptions
}

// Telemetry is the running instrumentation of a process.
type Telemetry struct {
	traces *sdktrace.TracerProvider
	logs   *sdklog.LoggerProvider
	// export describes where records are exported to, or is empty.
	export string
}

// current is the tracer in use. Before Setup it is a no-op: code that runs
// earlier, and tests, create spans that go nowhere.
var current atomic.Pointer[trace.Tracer]

func init() {
	t := noop.NewTracerProvider().Tracer(scopeName)
	current.Store(&t)
}

func tracer() trace.Tracer { return *current.Load() }

// Setup starts the instrumentation. It never fails for want of a collector:
// an export that cannot be set up is logged and left off, and the journal
// works regardless.
//
// The provider is not registered as OpenTelemetry's global one. mux decides
// what is a span of its own; a dependency that happens to be instrumented
// should not start writing into the journal because of it.
func Setup(ctx context.Context, opts Options) *Telemetry {
	t := &Telemetry{}

	exp := resolveExport(opts.Export)
	res := newResource(ctx, opts)

	traceOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(journalSampler{export: exp.enabled}),
		sdktrace.WithRawSpanLimits(spanLimits()),
	}
	// The journal comes first: the record of a call is written before
	// anything is queued for a collector.
	if opts.Store != nil {
		p := newJournalProcessor(opts.Store)
		p.logCalls.Store(opts.LogCalls)
		traceOpts = append(traceOpts, sdktrace.WithSpanProcessor(p))
	}

	if exp.enabled {
		otel.SetErrorHandler(newErrorHandler())
		if exp.traces {
			if p, err := newTraceExport(ctx, exp); err != nil {
				telemetryLog.Error("trace export not started", logging.Err(err))
			} else {
				traceOpts = append(traceOpts, sdktrace.WithSpanProcessor(p))
				t.export = exp.describe()
				tracesExported.Store(true)
			}
		}
		if exp.logs {
			if lp, err := newLogExport(ctx, exp, res); err != nil {
				telemetryLog.Error("log export not started", logging.Err(err))
			} else {
				t.logs = lp
				logging.AddSink(newLogSink(lp, exp.content))
				t.export = exp.describe()
			}
		}
	}

	t.traces = sdktrace.NewTracerProvider(traceOpts...)
	tr := t.traces.Tracer(scopeName, trace.WithInstrumentationVersion(opts.Version))
	current.Store(&tr)

	if t.export != "" {
		telemetryLog.Info("export started", "endpoint", t.export,
			"traces", exp.traces, "logs", exp.logs, "content", exp.content)
	} else if exp.problem != "" {
		telemetryLog.Warn("export not started", "reason", exp.problem)
	}
	return t
}

// spanLimits are the limits of a span. They are explicit, so that neither the
// SDK's defaults nor OTEL_SPAN_* variables in the environment can cut a
// record short.
func spanLimits() sdktrace.SpanLimits {
	return sdktrace.SpanLimits{
		AttributeValueLengthLimit: -1,
		AttributeCountLimit:       128,
		// Above what a call adds (maxCallEvents), so that the first events
		// of a call stay and not, as the SDK would have it, the last.
		EventCountLimit:             2 * maxCallEvents,
		LinkCountLimit:              8,
		AttributePerEventCountLimit: 16,
		AttributePerLinkCountLimit:  16,
	}
}

// newResource describes this process to a collector.
func newResource(ctx context.Context, opts Options) *resource.Resource {
	attrs := []attribute.KeyValue{
		attribute.String("service.name", "mux"),
		attribute.String("service.version", opts.Version),
		// One ID per process: a desktop app and the stdio instances next
		// to it are different instances of the service.
		attribute.String("service.instance.id", newInstanceID()),
		attribute.Int("process.pid", os.Getpid()),
	}
	if opts.InstallationID != "" {
		attrs = append(attrs, attribute.String("mux.installation.id", opts.InstallationID))
	}
	res, err := resource.New(ctx,
		resource.WithAttributes(attrs...),
		resource.WithHost(),
		// Last, so OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES win over
		// the defaults above.
		resource.WithFromEnv(),
	)
	if res == nil {
		telemetryLog.Warn("resource detection failed", logging.Err(err))
		return resource.NewSchemaless(attrs...)
	}
	return res
}

// newInstanceID returns a random UUID (version 4).
func newInstanceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("pid-%d", os.Getpid())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// journalSampler never drops a span. The journal records every call: it is
// not a sample, and neither a client that marks its trace as unsampled nor an
// OTEL_TRACES_SAMPLER in the environment gets to switch a record off. What a
// sampling decision does govern is export: a span — and the log records
// written under it — are exported when export is on and the client did not
// ask for the trace to be left out.
//
// The tracestate of the client is not taken over. It is the client's own
// data, mux has no use for it, and on a span it would travel to the collector
// and to upstream servers past every list of what may leave the machine.
type journalSampler struct {
	export bool
}

// tracesExported is set when spans go to a collector. Only then is trace
// context handed on to an upstream MCP server.
var tracesExported atomic.Bool

func (s journalSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	parent := trace.SpanContextFromContext(p.ParentContext)
	decision := sdktrace.RecordOnly
	if s.export && (!parent.IsValid() || parent.IsSampled()) {
		decision = sdktrace.RecordAndSample
	}
	return sdktrace.SamplingResult{Decision: decision}
}

func (journalSampler) Description() string { return "mux journal sampler" }

// Export describes where records are exported to — host and path of the
// endpoint, never its credentials — or returns "" when export is off.
func (t *Telemetry) Export() string {
	if t == nil {
		return ""
	}
	return t.export
}

// Shutdown ends the instrumentation: calls still running are recorded as
// interrupted, and what is queued for export is sent. ctx bounds how long the
// sending may take; the journal is complete before it starts.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	var errs []error
	if t.traces != nil {
		errs = append(errs, t.traces.Shutdown(ctx))
	}
	if t.logs != nil {
		errs = append(errs, t.logs.Shutdown(ctx))
	}
	tracesExported.Store(false)
	return errors.Join(errs...)
}

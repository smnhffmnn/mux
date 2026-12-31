package telemetry

import (
	"context"
	"encoding/json"
	"net"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
)

// journalProcessor turns spans into activity records.
//
// A record is one call: a span without a local parent — the entry span of a
// tool call, whether or not the client sent a parent of its own — with every
// span below it nested as an operation. Child spans end before their root, so
// the processor collects them under the root they belong to and writes one
// record when the root ends. It runs on the goroutine that ends the span: the
// record is on disk before the agent has its answer.
type journalProcessor struct {
	store *activity.Store
	// logCalls writes one line per ended call to the diagnostic log.
	logCalls atomic.Bool
	// complained is when a failed write was last reported, in nanoseconds.
	complained atomic.Int64

	mu sync.Mutex // guards calls, rootOf and closed
	// calls holds the roots that have started and not ended.
	calls map[trace.SpanID]*openCall
	// rootOf maps every running span below a root to that root.
	rootOf map[trace.SpanID]trace.SpanID
	// closed is set by Shutdown: what ends afterwards has been recorded as
	// interrupted and is not recorded a second time.
	closed bool
}

// openCall is what the processor knows about a call that is running.
type openCall struct {
	// span is the root. It is read while it runs when the call has to be
	// recorded before it ends.
	span sdktrace.ReadWriteSpan
	ops  []activity.Operation
	// limited and audit count the operations in ops of the two classes a
	// record bounds separately (activity.MaxOperations, MaxAuditOperations).
	limited, audit int
	dropped        int
	// failed counts every operation that went wrong, kept or not.
	failed int
	// open holds the spans below this root that have not ended.
	open map[trace.SpanID]sdktrace.ReadWriteSpan
}

func newJournalProcessor(store *activity.Store) *journalProcessor {
	p := &journalProcessor{
		store:  store,
		calls:  make(map[trace.SpanID]*openCall),
		rootOf: make(map[trace.SpanID]trace.SpanID),
	}
	p.logCalls.Store(true)
	return p
}

// isRoot reports whether a span starts a record of its own: it has no parent,
// or its parent lives in another process (the client sent trace context).
func isRoot(parent trace.SpanContext) bool {
	return !parent.IsValid() || parent.IsRemote()
}

func (p *journalProcessor) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	id := s.SpanContext().SpanID()
	parent := s.Parent()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if isRoot(parent) {
		p.calls[id] = &openCall{span: s, open: make(map[trace.SpanID]sdktrace.ReadWriteSpan)}
		p.mu.Unlock()
		// A tool call gets its start line now: if it never ends, that
		// line is what is left of it. What mux does on its own is over
		// before anyone could look.
		if r := recordOf(s, nil, time.Time{}); r.Tool != "" {
			if err := p.store.Begin(r); err != nil {
				p.notWritten(err)
			}
		}
		return
	}
	root, ok := p.rootOf[parent.SpanID()]
	if !ok {
		if _, isCall := p.calls[parent.SpanID()]; isCall {
			root, ok = parent.SpanID(), true
		}
	}
	if ok {
		if c := p.calls[root]; c != nil {
			p.rootOf[id] = root
			c.open[id] = s
		}
	}
	p.mu.Unlock()
}

func (p *journalProcessor) OnEnd(s sdktrace.ReadOnlySpan) {
	id := s.SpanContext().SpanID()
	ended := s.EndTime()
	if !endGiven(s) {
		ended = wallEnd(ended, time.Now())
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if c, ok := p.calls[id]; ok {
		delete(p.calls, id)
		p.closeOpen(c, ended)
		p.mu.Unlock()
		p.write(s.SpanContext(), recordOf(s, c, ended))
		return
	}
	if root, ok := p.rootOf[id]; ok {
		delete(p.rootOf, id)
		if c := p.calls[root]; c != nil {
			delete(c.open, id)
			c.addSpan(s, ended)
			p.mu.Unlock()
			return
		}
	}
	p.mu.Unlock()

	// A span that outlived its call — the handler returned while a request
	// was still on its way — or one whose parent mux never saw. The call
	// recorded it as unfinished; how it ended is a record of its own.
	p.write(s.SpanContext(), recordOf(s, &openCall{}, ended))
}

// closeOpen adds the spans below c that are still running at the time at as
// unfinished operations: the call is being recorded, and what it started and
// did not see the end of belongs in that record. The caller holds p.mu.
func (p *journalProcessor) closeOpen(c *openCall, at time.Time) {
	for id, child := range c.open {
		delete(p.rootOf, id)
		op := operationOf(child, at)
		op.Unfinished = true
		c.add(op)
	}
	c.open = nil
}

// addSpan adds an ended span below the call, and the events on it, as
// operations.
func (c *openCall) addSpan(s sdktrace.ReadOnlySpan, end time.Time) {
	c.add(operationOf(s, end))
	for _, e := range s.Events() {
		if op, ok := operationOfEvent(e); ok {
			c.add(op)
		}
	}
	c.dropped += s.DroppedEvents()
}

// add appends an operation, within the limit of its class: the first ones
// stay, the rest is counted. A failure is counted whether or not the
// operation is kept — the call met it either way.
func (c *openCall) add(op activity.Operation) {
	if op.Failed() {
		c.failed++
	}
	if op.Kind == activity.KindRefusal {
		// There is one per call at most, and it is why the call ended as
		// it did.
		c.ops = append(c.ops, op)
		return
	}
	n, limit := &c.audit, activity.MaxAuditOperations
	if op.Limited() {
		n, limit = &c.limited, activity.MaxOperations
	}
	if *n >= limit {
		c.dropped++
		return
	}
	*n++
	c.ops = append(c.ops, op)
}

// notWritten reports that a record could not be written to the journal — a
// full disk, a directory that went away. It is an error: until someone acts,
// what agents do is on record in memory only. And it is said once a minute,
// not once per call.
func (p *journalProcessor) notWritten(err error) {
	now := time.Now().UnixNano()
	last := p.complained.Load()
	if now-last < int64(time.Minute) || !p.complained.CompareAndSwap(last, now) {
		return
	}
	callLog.Error("activity record not written, calls are kept in memory only", logging.Err(err))
}

func (p *journalProcessor) write(sc trace.SpanContext, r activity.Record) {
	if err := p.store.End(r); err != nil {
		p.notWritten(err)
	}
	if r.Tool == "" || !p.logCalls.Load() {
		return
	}
	// One line per call in the diagnostic log: an installation that ships
	// its stderr to a log collector and has no trace backend still sees
	// what its agents did.
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	// The name of a tool mux does not have is the client's text, not a
	// name from mux's configuration: it goes under a key of its own, which
	// the export leaves at home.
	attrs := []any{"tool", r.Tool, "outcome", r.Outcome, "duration_ms", r.DurationMS}
	if r.Error == unregisteredNote {
		attrs = []any{"tool", valueUnregistered, "requested", r.Tool, "outcome", r.Outcome, "duration_ms", r.DurationMS}
	}
	if r.Connection != "" {
		attrs = append(attrs, "connection", r.Connection)
	}
	if r.Client != nil {
		attrs = append(attrs, "client", r.Client.Name)
	}
	if r.Refusal != "" {
		attrs = append(attrs, "refusal", r.Refusal)
	}
	if r.UpstreamErrors > 0 {
		attrs = append(attrs, "upstream_errors", r.UpstreamErrors)
	}
	callLog.InfoContext(ctx, "tool call", attrs...)
}

// Shutdown records the calls that are still running as interrupted, with
// everything they had done until now.
func (p *journalProcessor) Shutdown(context.Context) error {
	now := time.Now()
	p.mu.Lock()
	p.closed = true
	calls := p.calls
	p.calls = make(map[trace.SpanID]*openCall)
	for _, c := range calls {
		p.closeOpen(c, now)
	}
	p.rootOf = make(map[trace.SpanID]trace.SpanID)
	p.mu.Unlock()

	for _, c := range calls {
		r := recordOf(c.span, c, now)
		if r.Tool == "" {
			continue
		}
		r.Outcome, r.Error = activity.OutcomeInterrupted, ""
		p.write(c.span.SpanContext(), r)
	}
	// Whatever the store still knows to be running — nothing, unless a call
	// began without passing through here.
	p.store.Interrupt()
	return nil
}

func (p *journalProcessor) ForceFlush(context.Context) error { return nil }

// recordOf builds the journal record of a root span. c is nil at the start of
// the span, when there is nothing but its identity and its start attributes;
// otherwise end is when the span ended, or — for a span that is still
// running — the moment it is recorded at.
func recordOf(s sdktrace.ReadOnlySpan, c *openCall, end time.Time) activity.Record {
	sc := s.SpanContext()
	r := activity.Record{
		Time:    s.StartTime(),
		TraceID: sc.TraceID().String(),
		SpanID:  sc.SpanID().String(),
		Outcome: activity.OutcomeOK,
	}
	if parent := s.Parent(); parent.IsValid() {
		r.ParentSpanID = parent.SpanID().String()
	}

	var client activity.Client
	var resultSize int64
	var truncated, hasResult, isOperation bool
	var note, requested string
	var eventsDropped int
	for _, kv := range s.Attributes() {
		switch string(kv.Key) {
		case attrOperationKind:
			isOperation = true
		case attrToolRequested:
			requested = kv.Value.AsString()
		case attrEventsDropped:
			eventsDropped = int(kv.Value.AsInt64())
		case attrToolName:
			r.Tool = kv.Value.AsString()
		case attrConnection:
			r.Connection = kv.Value.AsString()
		case attrConnectionType:
			r.ConnectionType = kv.Value.AsString()
		case attrAccess:
			r.Access = kv.Value.AsString()
		case attrMCPSession:
			r.Session = kv.Value.AsString()
		case attrClientName:
			client.Name = kv.Value.AsString()
		case attrClientVersion:
			client.Version = kv.Value.AsString()
		case attrOutcome:
			r.Outcome = kv.Value.AsString()
		case attrRefusalReason:
			r.Refusal = kv.Value.AsString()
		case attrArguments:
			if raw := kv.Value.AsString(); json.Valid([]byte(raw)) {
				r.Arguments = json.RawMessage(raw)
			}
		case attrResultSize:
			resultSize, hasResult = kv.Value.AsInt64(), true
		case attrResultTruncated:
			truncated = kv.Value.AsBool()
		case attrNoteText:
			note = kv.Value.AsString()
		}
	}
	if requested != "" {
		// A tool mux does not have: the journal says which one was asked
		// for.
		r.Tool = requested
	}
	if isOperation {
		// An operation outside any call — a forwarded upstream call, a
		// request — names a tool or a method of the far side. It is not a
		// tool call of mux.
		r.Tool = ""
	}
	if client.Name != "" {
		r.Client = &client
	}
	if hasResult {
		r.Result = &activity.Result{Bytes: resultSize, Truncated: truncated}
	}
	if c == nil {
		// At the start there is no outcome yet.
		r.Outcome = ""
		return r
	}

	r.DurationMS = elapsed(s.StartTime(), end)
	if st := s.Status(); st.Code == codes.Error && r.Outcome == activity.OutcomeOK {
		r.Outcome = activity.OutcomeError
	}
	if r.Outcome == activity.OutcomeError {
		r.Error = s.Status().Description
		if r.Error == "" {
			r.Error = note
		}
	}

	// The events of the root itself: files written, the refusal, notes that
	// were not tied to an operation. They are counted on a copy — a call
	// that is recorded while it runs keeps collecting.
	all := &openCall{
		ops:     append([]activity.Operation(nil), c.ops...),
		limited: c.limited, audit: c.audit, failed: c.failed,
		dropped: c.dropped + s.DroppedEvents() + eventsDropped,
	}
	for _, e := range s.Events() {
		if op, ok := operationOfEvent(e); ok {
			all.add(op)
		}
	}
	ops := all.ops
	r.UpstreamErrors = all.failed
	if r.Tool == "" {
		// Something mux did on its own. The span is its own operation, so
		// such a record reads like any other — and counting it as an
		// upstream error of itself would say the same thing twice.
		r.Origin = activity.OriginMux
		r.Name = s.Name()
		ops = append([]activity.Operation{operationOf(s, end)}, ops...)
	}

	start := s.StartTime().UnixMilli()
	for i := range ops {
		// Operations carry their absolute start until here.
		ops[i].OffsetMS -= start
		if ops[i].OffsetMS < 0 {
			ops[i].OffsetMS = 0
		}
	}
	sort.SliceStable(ops, func(i, j int) bool { return ops[i].OffsetMS < ops[j].OffsetMS })
	r.Operations = ops
	r.OperationsDropped = all.dropped
	return r
}

// operationOf maps a span below a call to an operation. end is when it ended,
// or the moment it is recorded at while it runs. OffsetMS holds the absolute
// start in milliseconds; recordOf turns it into an offset.
func operationOf(s sdktrace.ReadOnlySpan, end time.Time) activity.Operation {
	op := activity.Operation{
		Kind:       activity.KindSpan,
		Name:       s.Name(),
		OffsetMS:   s.StartTime().UnixMilli(),
		DurationMS: elapsed(s.StartTime(), end),
	}
	var host, user, errType string
	var port int64
	for _, kv := range s.Attributes() {
		switch string(kv.Key) {
		case attrOperationKind:
			op.Kind = kv.Value.AsString()
		case attrHTTPMethod, attrDBOperation, attrToolName:
			op.Name = kv.Value.AsString()
		case attrHTTPStatus:
			op.Status = int(kv.Value.AsInt64())
		case attrHTTPBodySize, attrOperationBytes:
			op.Bytes = kv.Value.AsInt64()
		case attrSSHStderrBytes:
			op.StderrBytes = kv.Value.AsInt64()
		case attrURLFull, attrSSHCommand, attrDBQuery:
			op.Detail = kv.Value.AsString()
		case attrServerAddr:
			host = kv.Value.AsString()
		case attrServerPort:
			port = kv.Value.AsInt64()
		case attrSSHUser:
			user = kv.Value.AsString()
		case attrDBNamespace:
			op.Target = kv.Value.AsString()
		case attrDBReturned, attrDBAffected:
			rows := kv.Value.AsInt64()
			op.Rows = &rows
		case attrExitCode:
			code := int(kv.Value.AsInt64())
			op.ExitCode = &code
		case attrErrorType:
			errType = kv.Value.AsString()
		case attrRefusalReason:
			op.Refused = kv.Value.AsString()
		}
	}
	if op.Target == "" {
		op.Target = hostPort(host, port)
		if user != "" && op.Target != "" {
			op.Target = user + "@" + op.Target
		}
	}
	if op.Kind == activity.KindSSH && len(op.Name) > 4 {
		op.Name = op.Name[4:] // "ssh exec" → "exec"
	}
	if st := s.Status(); st.Code == codes.Error {
		op.Error = st.Description
		// An HTTP answer of 400 or more is an error by its status alone.
		if op.Error == "" && !(op.Kind == activity.KindHTTP && op.Status >= 400) {
			op.Error = errType
		}
	}
	return op
}

// operationOfEvent maps a span event to an operation. OffsetMS holds the
// absolute time, as in operationOf.
func operationOfEvent(e sdktrace.Event) (activity.Operation, bool) {
	op := activity.Operation{OffsetMS: e.Time.UnixMilli()}
	get := func(key string) (attribute.Value, bool) {
		for _, kv := range e.Attributes {
			if string(kv.Key) == key {
				return kv.Value, true
			}
		}
		return attribute.Value{}, false
	}
	switch e.Name {
	case eventFileWrite:
		op.Kind, op.Name = activity.KindFile, "write"
		if v, ok := get(attrFilePath); ok {
			op.Target = v.AsString()
		}
		if v, ok := get(attrFileSize); ok {
			op.Bytes = v.AsInt64()
		}
	case eventRefusal:
		op.Kind = activity.KindRefusal
		if v, ok := get(attrRefusalReason); ok {
			op.Name = v.AsString()
		}
		if v, ok := get(attrRefusalDetail); ok {
			op.Detail = v.AsString()
		}
	case eventNote:
		op.Kind = activity.KindNote
		if v, ok := get(attrNoteText); ok {
			op.Detail = v.AsString()
		}
	default:
		return activity.Operation{}, false
	}
	return op, true
}

// wallEnd is the moment a span ended, by the wall clock. The SDK takes the
// end of a span from the monotonic clock — the start plus the time that
// passed —, and that clock stands still while a machine sleeps: a call that
// was open over a night would have ended, by it, hours ago. OnEnd runs as
// the span ends, so where the two disagree by more than a moment, now is
// right. A span that was given its end — an operation recorded after the
// fact — is not asked: endGiven.
func wallEnd(spanEnd, now time.Time) time.Time {
	if now.Sub(spanEnd.Round(0)) > 2*time.Second {
		return now
	}
	return spanEnd
}

// endGiven reports whether the end of a span was given by its recorder.
func endGiven(s sdktrace.ReadOnlySpan) bool {
	for _, kv := range s.Attributes() {
		if kv.Key == attrEndGiven {
			return kv.Value.AsBool()
		}
	}
	return false
}

// elapsed is the time between two moments in milliseconds, by the wall
// clock. The monotonic clock stands still while a machine sleeps: a call
// that spanned a night would have taken seconds by it, and a reader that
// adds the duration to the start to learn when the call ended would be
// hours off.
func elapsed(start, end time.Time) int64 {
	return max(end.Round(0).Sub(start.Round(0)).Milliseconds(), 0)
}

func hostPort(host string, port int64) string {
	if host == "" || port == 0 {
		return host
	}
	// Brackets around an IPv6 address, or its last group reads as the port.
	return net.JoinHostPort(host, strconv.FormatInt(port, 10))
}

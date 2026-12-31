// Package logging is the diagnostic log of mux: what the process itself is
// doing — starting, loading configuration, bringing tunnels up, registering
// connections, failing at any of it.
//
// What an agent does through mux is not logged here but recorded as activity
// (internal/activity). The two are tied together by the trace ID: a record
// written with the context of a tool call carries that call's trace and span.
//
// Code logs through log/slog and gets its logger from For:
//
//	var logger = logging.For("wireguard")
//	logger.Info("tunnel started", "tunnel", name, "endpoint", endpoint)
//	logger.WarnContext(ctx, "retrying", "attempt", n, logging.Err(err))
//
// The message is a constant; everything that varies is an attribute. That is
// what makes a line greppable by message, filterable by field, and safe: a
// value from a foreign system is encoded as a value and cannot forge a line.
//
// Records go to every configured sink: a JSON Lines file in the state
// directory, shared by all instances on the machine and bounded by rotation;
// stderr, as text for a person or as JSON for a log collector; and, when
// export is configured, OpenTelemetry (internal/telemetry adds that sink).
package logging

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/journal"
	"github.com/smnhffmnn/mux/internal/redact"
)

// FileName is the name of the log file inside the state directory.
const FileName = "mux.log"

// Sink receives every record that passes the level.
type Sink interface {
	Write(Entry)
}

// core is the state all loggers share. Loggers are created at package
// initialization, long before main has decided where records go, so they hold
// a pointer to the core instead of a snapshot of its sinks.
type core struct {
	level slog.LevelVar
	// levels holds the components that have a level of their own.
	levels atomic.Pointer[map[string]slog.Level]
	sinks  atomic.Pointer[[]Sink]
	pid    int
}

// enabled reports whether a record of the component at the level is kept.
func (c *core) enabled(component string, level slog.Level) bool {
	if m := c.levels.Load(); m != nil {
		if own, ok := (*m)[component]; ok {
			return level >= own
		}
	}
	return level >= c.level.Level()
}

var root = newCore()

func newCore() *core {
	c := &core{pid: os.Getpid()}
	c.setSinks()
	return c
}

// Until Setup runs, records go to stderr as text. A stdio instance calls
// Quiet first: its stdout belongs to the MCP protocol and its stderr stays as
// silent as the client expects.
func init() { applySinks() }

func (c *core) setSinks(sinks ...Sink) {
	s := append([]Sink(nil), sinks...)
	c.sinks.Store(&s)
}

func (c *core) emit(e Entry) {
	for _, s := range *c.sinks.Load() {
		s.Write(e)
	}
}

// handler implements slog.Handler on top of the core.
type handler struct {
	core *core
	// attrs are the attributes added with With, already flattened.
	attrs []Attr
	// component is the value of the "component" attribute, lifted out of
	// attrs because every sink treats it as a field of its own.
	component string
	// prefix is the dotted path of the open groups.
	prefix string
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool {
	return h.core.enabled(h.component, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	e := Entry{
		Time:      r.Time,
		Level:     r.Level,
		Component: h.component,
		Message:   cut(r.Message),
		PID:       h.core.pid,
		Attrs:     append([]Attr(nil), h.attrs...),
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	r.Attrs(func(a slog.Attr) bool {
		e.Attrs, e.Component = appendAttr(e.Attrs, e.Component, h.prefix, a)
		return true
	})
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		e.TraceID = sc.TraceID().String()
		e.SpanID = sc.SpanID().String()
		e.Unsampled = !sc.IsSampled()
	}
	h.core.emit(e)
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append([]Attr(nil), h.attrs...)
	for _, a := range attrs {
		next.attrs, next.component = appendAttr(next.attrs, next.component, h.prefix, a)
	}
	return &next
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.prefix = h.prefix + name + "."
	return &next
}

// appendAttr flattens a onto attrs. Groups become dotted keys; a top-level
// "component" is returned separately instead of being appended.
func appendAttr(attrs []Attr, component, prefix string, a slog.Attr) ([]Attr, string) {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, ga := range v.Group() {
			attrs, component = appendAttr(attrs, component, p, ga)
		}
		return attrs, component
	}
	if a.Key == "" {
		return attrs, component
	}
	if prefix == "" && a.Key == keyComponent {
		return attrs, v.String()
	}
	return append(attrs, Attr{Key: prefix + a.Key, Value: plainValue(v)}), component
}

// plainValue reduces a slog value to what the sinks know how to write.
func plainValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindString:
		return cut(v.String())
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindBool:
		return v.Bool()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format(time.RFC3339Nano)
	}
	switch x := v.Any().(type) {
	case nil:
		return nil
	case error:
		return cut(errorText(x))
	case []string:
		return cutList(x)
	default:
		return cut(sprint(x))
	}
}

// sprint is fmt.Sprint for values that cannot say what they are: a nil
// pointer whose String method does not expect one panics when asked. fmt
// recovers that for the types it prints itself; a record must not be what
// brings the caller down.
func sprint(v any) (text string) {
	defer func() {
		if recover() != nil {
			text = fmt.Sprintf("%T(nil)", v)
		}
	}()
	return fmt.Sprint(v)
}

// Limits of a list value.
const (
	maxListItems = 64
	maxListItem  = 256
)

// cutList bounds a list of texts: a record is one line.
func cutList(list []string) []string {
	out := make([]string, 0, min(len(list), maxListItems+1))
	for i, item := range list {
		if i == maxListItems {
			out = append(out, fmt.Sprintf("… (%d more)", len(list)-i))
			break
		}
		if len(item) > maxListItem {
			item = redact.Cut(item, maxListItem)
		}
		out = append(out, item)
	}
	return out
}

// maxValue bounds the message and every text value of a record. A record is
// one line of a file whose lines are bounded, and one line of a collector
// that splits longer ones; what does not fit is counted, not kept.
const maxValue = 8 * 1024

func cut(s string) string {
	if len(s) <= maxValue {
		return s
	}
	end := maxValue
	for end > 0 && s[end]&0xC0 == 0x80 {
		end--
	}
	return fmt.Sprintf("%s… (%d more bytes)", s[:end], len(s)-end)
}

// For returns the logger of a component. The name appears as the component of
// every record written through it: lowercase, the package or the connection
// type ("wireguard", "vault", "imap").
func For(component string) *slog.Logger {
	return slog.New(&handler{core: root, component: component})
}

// Err is the attribute an error is logged under. One key for every error in
// the log is what lets a reader ask for "everything that carries an error".
//
// The text of an error is written by whoever failed: a library that quotes
// the URL it could not reach, a server that echoes the request. It is
// redacted like every text that comes from outside (see internal/redact) —
// the log file is read by more than its owner once it is exported or
// attached to a bug report.
func Err(err error) slog.Attr {
	if err == nil {
		// An attribute without a key is dropped.
		return slog.Attr{}
	}
	return slog.String("err", redact.Text(errorText(err), 0))
}

// errorText is err.Error(), for errors that cannot say it: a nil pointer in
// an error interface panics when asked.
func errorText(err error) (text string) {
	defer func() {
		if recover() != nil {
			text = fmt.Sprintf("%T(nil)", err)
		}
	}()
	return err.Error()
}

// Format names for stderr output.
const (
	FormatText = "text"
	FormatJSON = "json"
)

// Options configures Setup.
type Options struct {
	// Dir is the directory the log file lives in.
	Dir string
	// Stdio marks an instance whose stdout carries the MCP protocol. Its
	// stderr gets errors only — the reason for a failed start has to reach
	// the client that launched it — where other instances log everything
	// there.
	Stdio bool
	// Format is the format of stderr as far as it is known before the
	// configuration is read: what the environment says, or "".
	Format string
}

// Settings is what the [log] section of the configuration decides. It is
// applied with Configure once the configuration is loaded — after Setup,
// because loading it is worth logging.
type Settings struct {
	Level slog.Level
	// Levels gives single components a level of their own.
	Levels map[string]slog.Level
	// Format is the stderr format, FormatText (default) or FormatJSON.
	Format string
	// Journal bounds the log file.
	Journal journal.Options
}

var (
	// setupMu serializes Setup, Configure, Quiet, AddSink and Capture; emit
	// reads the sinks without it.
	setupMu sync.Mutex
	file    *fileSink
	console = newConsoleSink(os.Stderr, FormatText, slog.LevelDebug)
	extra   []Sink
	// stdio is set by Quiet and Setup: such an instance keeps errors on
	// stderr and nothing else.
	stdio bool
	// crashFile receives what the runtime prints when the process dies.
	crashFile *os.File
)

// Quiet drops every record below error until Setup opens the log file. A
// stdio instance calls it first thing.
func Quiet() {
	setupMu.Lock()
	defer setupMu.Unlock()
	stdio = true
	console = newConsoleSink(os.Stderr, FormatText, slog.LevelError)
	applySinks()
}

// LegacyFileName is where Setup moves a log file left by a version that
// wrote plain text.
const LegacyFileName = "mux.log.legacy"

// CrashFileName receives the output of a crash: a fatal runtime error or a
// panic nothing recovered. Such output goes to stderr only, which nobody
// sees for a desktop app or a stdio instance.
const CrashFileName = "crash.log"

// Setup opens <dir>/mux.log and routes records to it, next to stderr. The
// standard library logger is routed here too, so a line a dependency prints
// through it lands in the same file in the same format. It returns the path
// of the log file; on error records keep going to stderr alone.
func Setup(opts Options) (string, error) {
	setupMu.Lock()
	defer setupMu.Unlock()

	stdio = opts.Stdio
	path := filepath.Join(opts.Dir, FileName)
	// What goes to stderr is held back until the configuration has said in
	// which format (Configure) — or until it is clear that it never will
	// (Release). A collector that parses stderr as JSON would otherwise get
	// the first lines of every start as text.
	console = newConsoleSink(os.Stderr, opts.Format, consoleLevel())
	console.holding = true
	applySinks()

	// SetDefault points the standard library logger at the default slog
	// logger; the lines after it point it at stdlibWriter instead, so what
	// a dependency prints is marked as coming from one. Before the file is
	// opened: without a file the records go to stderr, in the same format
	// and under the same rule for a stdio instance.
	slog.SetDefault(For("mux"))
	log.SetFlags(0)
	log.SetPrefix("")
	log.SetOutput(stdlibWriter{})

	// Versions before the structured log wrote plain text to this file. Its
	// content is moved aside, so the live file holds one format — once: a
	// legacy file that exists is never replaced, and of several processes
	// starting together one does the move (they share the lock of the
	// file). A process of the old version that has the file open goes on
	// writing text to it; readers show such lines as they are.
	if holdsLegacyText(path) {
		_, _ = journal.MoveAside(path, filepath.Join(opts.Dir, LegacyFileName), holdsLegacyText)
	}
	// The limits come with the configuration, which is read after the
	// first records are written. Until then nothing is rotated.
	w, err := journal.Open(path, journal.Options{Provisional: true})
	if err != nil {
		return "", fmt.Errorf("open log file: %w", err)
	}
	if file != nil {
		_ = file.w.Close()
	}
	file = &fileSink{w: w}
	applySinks()

	if crashFile == nil {
		if f, err := os.OpenFile(filepath.Join(opts.Dir, CrashFileName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			if debug.SetCrashOutput(f, debug.CrashOptions{}) == nil {
				crashFile = f
			} else {
				f.Close()
			}
		}
	}
	return path, nil
}

// Configure applies the [log] section.
func Configure(st Settings) {
	setupMu.Lock()
	defer setupMu.Unlock()
	root.level.Set(st.Level)
	if len(st.Levels) > 0 {
		levels := make(map[string]slog.Level, len(st.Levels))
		for component, level := range st.Levels {
			levels[component] = level
		}
		root.levels.Store(&levels)
	} else {
		root.levels.Store(nil)
	}
	held := console.release()
	console = newConsoleSink(os.Stderr, st.Format, consoleLevel())
	if file != nil {
		file.w.SetOptions(st.Journal)
	}
	applySinks()
	for _, e := range held {
		console.Write(e)
	}
}

// Release writes to stderr what has been held back since Setup, in the
// format known so far. For a start that ends before the configuration is
// read: the reason has to be seen.
func Release() {
	setupMu.Lock()
	defer setupMu.Unlock()
	if console == nil {
		return
	}
	for _, e := range console.release() {
		console.Write(e)
	}
}

// consoleLevel is the lowest level written to stderr: everything, or — for
// a stdio instance — errors only. setupMu must be held.
func consoleLevel() slog.Level {
	if stdio {
		return slog.LevelError
	}
	return slog.LevelDebug
}

// SetLevel sets the lowest level that is recorded.
func SetLevel(level slog.Level) { root.level.Set(level) }

// AddSink adds a sink next to the file and stderr. internal/telemetry uses it
// for the OpenTelemetry export.
func AddSink(s Sink) {
	setupMu.Lock()
	defer setupMu.Unlock()
	extra = append(extra, s)
	applySinks()
}

func applySinks() {
	stderrSink.Store(console)
	var sinks []Sink
	if file != nil {
		sinks = append(sinks, file)
	}
	sinks = append(sinks, console)
	sinks = append(sinks, extra...)
	root.setSinks(sinks...)
}

// Path returns the path of the log file, or "" when file logging is
// unavailable (Setup failed or was never called).
func Path() string {
	setupMu.Lock()
	defer setupMu.Unlock()
	if file == nil {
		return ""
	}
	return file.w.Path()
}

// holdsLegacyText reports whether the first thing in the file is something
// other than a JSON object.
func holdsLegacyText(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	first := strings.TrimLeft(string(buf[:n]), " \t\r\n\x00")
	return first != "" && first[0] != '{'
}

// fileSink writes records as JSON Lines.
type fileSink struct {
	w *journal.Writer

	mu sync.Mutex // guards lastComplaint
	// lastComplaint is when a failed write was last reported.
	lastComplaint time.Time
}

func (s *fileSink) Write(e Entry) {
	line := e.AppendJSON(nil)
	if len(line) >= journal.MaxLine {
		// Many long values, or values that grow when they are encoded. The
		// record is written without them rather than not at all.
		e.Attrs = []Attr{{Key: "attributes_dropped", Value: fmt.Sprintf("the record had %d bytes", len(line))}}
		line = e.AppendJSON(nil)
	}
	err := s.w.WriteLine(line)
	if err == nil {
		return
	}
	// A disk that is full fails every write. Say so where it can still be
	// said — stderr, directly — and not more often than once a minute.
	s.mu.Lock()
	due := time.Since(s.lastComplaint) > time.Minute
	if due {
		s.lastComplaint = time.Now()
	}
	s.mu.Unlock()
	if due {
		complaint := Entry{Time: time.Now(), Level: slog.LevelError, Component: "mux", PID: e.PID,
			Message: "log file not written, records go to stderr only",
			Attrs:   []Attr{{Key: "path", Value: s.w.Path()}, {Key: "err", Value: err.Error()}}}
		// Through the sink of stderr, so that it comes in the format of
		// stderr and waits with the rest while that is not known yet. Not
		// through the logger: that would come back here.
		if c := stderrSink.Load(); c != nil {
			c.Write(complaint)
		} else {
			fmt.Fprintln(os.Stderr, complaint.Text(TextOptions{}))
		}
	}
}

// stderrSink is the sink that writes to stderr, for what is written there
// past the logger.
var stderrSink atomic.Pointer[consoleSink]

// consoleSink writes records to a terminal or a pipe.
type consoleSink struct {
	mu   sync.Mutex // serializes writes, so lines of concurrent records do not mix
	out  io.Writer
	json bool
	// min is the lowest level written; records below it are for the file.
	min slog.Level
	// journald is true when stderr is connected to the systemd journal.
	// The journal stamps every line itself and takes the priority from a
	// "<n>" prefix; without it every line would count as "info".
	journald bool
	// holding keeps records in held instead of writing them, until the
	// format of stderr is settled.
	holding bool
	held    []Entry
}

// maxHeld is how many records a console sink holds back. A start writes a
// handful before its configuration is read; more than this means something
// else is going on, and they are let through as they are.
const maxHeld = 200

// release ends the holding and returns what was held.
func (s *consoleSink) release() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.held
	s.holding, s.held = false, nil
	return held
}

func newConsoleSink(out io.Writer, format string, min slog.Level) *consoleSink {
	return &consoleSink{
		out:      out,
		json:     strings.EqualFold(strings.TrimSpace(format), FormatJSON),
		min:      min,
		journald: out == io.Writer(os.Stderr) && os.Getenv("JOURNAL_STREAM") != "",
	}
}

func (s *consoleSink) Write(e Entry) {
	if e.Level < s.min {
		return
	}
	s.mu.Lock()
	if s.holding && len(s.held) < maxHeld {
		s.held = append(s.held, e)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	var line []byte
	switch {
	case s.json:
		line = e.AppendJSON(nil)
	case s.journald:
		line = append([]byte(journalPriority(e.Level)+e.Text(TextOptions{NoTime: true})), '\n')
	default:
		line = append([]byte(e.Text(TextOptions{})), '\n')
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(line)
}

// journalPriority is the syslog priority prefix the systemd journal reads
// from the start of a line.
func journalPriority(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "<7>"
	case l < slog.LevelWarn:
		return "<6>"
	case l < slog.LevelError:
		return "<4>"
	default:
		return "<3>"
	}
}

// stdlibWriter turns a line printed through the standard library logger into
// a record. mux itself does not use that logger; this is for dependencies.
type stdlibWriter struct{}

var stdlibLogger = For("stdlib")

func (stdlibWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\r\n")
	if msg != "" {
		stdlibLogger.Info(msg)
	}
	return len(p), nil
}

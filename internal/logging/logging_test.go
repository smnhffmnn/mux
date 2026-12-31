package logging

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/journal"
)

// reset puts the package back into the state a fresh process has, so a test
// cannot leak a file or a level into the rest of the suite.
func reset(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		setupMu.Lock()
		defer setupMu.Unlock()
		if file != nil {
			file.w.Close()
			file = nil
		}
		if crashFile != nil {
			_ = debug.SetCrashOutput(nil, debug.CrashOptions{})
			crashFile.Close()
			crashFile = nil
		}
		stdio = false
		console = newConsoleSink(os.Stderr, FormatText, slog.LevelDebug)
		extra = nil
		root.level.Set(slog.LevelInfo)
		root.levels.Store(nil)
		applySinks()
		log.SetOutput(os.Stderr)
		log.SetFlags(log.LstdFlags)
	})
}

func readLog(t *testing.T, path string) []Entry {
	t.Helper()
	entries, err := Query(path, Filter{}, 1000)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

func TestRecordCarriesComponentAttributesAndTrace(t *testing.T) {
	entries, restore := Capture()
	defer restore()

	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid}))

	logger := For("wireguard").With("tunnel", "office")
	logger.WarnContext(ctx, "endpoint switched",
		"from", "198.51.100.7:51820", "attempt", 2, "took", 1500*time.Millisecond,
		Err(errors.New("no route")), Err(nil),
		slog.Group("peer", "key", "abc", slog.Group("stats", "rx", int64(7))))
	For("vault").Info("unlocked")

	got := entries()
	if len(got) != 2 {
		t.Fatalf("captured %d records", len(got))
	}
	e := got[0]
	if e.Component != "wireguard" || e.Level != slog.LevelWarn || e.Message != "endpoint switched" || e.PID != os.Getpid() {
		t.Errorf("record = %+v", e)
	}
	if e.TraceID != tid.String() || e.SpanID != sid.String() {
		t.Errorf("trace %q span %q", e.TraceID, e.SpanID)
	}
	want := []Attr{
		{"tunnel", "office"}, {"from", "198.51.100.7:51820"}, {"attempt", int64(2)}, {"took", "1.5s"},
		{"err", "no route"}, {"peer.key", "abc"}, {"peer.stats.rx", int64(7)},
	}
	if len(e.Attrs) != len(want) {
		t.Fatalf("attributes = %+v", e.Attrs)
	}
	for i, a := range want {
		if e.Attrs[i] != a {
			t.Errorf("attribute %d = %+v, want %+v", i, e.Attrs[i], a)
		}
	}
	if v, ok := e.Attr("tunnel"); !ok || v != "office" {
		t.Errorf("Attr(tunnel) = %v %v", v, ok)
	}
	if got[1].TraceID != "" || got[1].Component != "vault" {
		t.Errorf("second record = %+v", got[1])
	}
}

func TestLevels(t *testing.T) {
	reset(t)
	Quiet() // nothing below error on the test's stderr
	sink := &captureSink{}
	AddSink(sink)

	Configure(Settings{Level: slog.LevelWarn, Levels: map[string]slog.Level{"wireguard": slog.LevelDebug, "vault": slog.LevelError}})
	For("config").Info("hidden: below the level")
	For("config").Warn("shown: at the level")
	For("wireguard").Debug("shown: the component is set to debug")
	For("vault").Warn("hidden: the component is set to error")
	For("vault").Error("shown")

	var got []string
	for _, e := range sink.snapshot() {
		got = append(got, e.Message)
	}
	want := "shown: at the level|shown: the component is set to debug|shown"
	if strings.Join(got, "|") != want {
		t.Errorf("recorded %q, want %q", strings.Join(got, "|"), want)
	}

	Configure(Settings{Level: slog.LevelInfo})
	For("vault").Info("the component level is gone")
	if n := len(sink.snapshot()); n != 4 {
		t.Errorf("per-component levels survived a Configure without them: %d records", n)
	}
}

func TestJSONRoundTrip(t *testing.T) {
	in := Entry{
		Time:      time.Date(2026, 1, 2, 15, 4, 5, 120_000_000, time.FixedZone("CET", 3600)),
		Level:     slog.LevelError,
		Component: "imap",
		Message:   "line one\nline two \"quoted\"",
		PID:       4711,
		TraceID:   "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:    "00f067aa0ba902b7",
		Attrs: []Attr{
			{"account", "jane@example.com"}, {"count", int64(3)}, {"ok", true}, {"ratio", 0.5},
			// A key that would shadow a field of the record.
			{"level", "sneaky"}, {"msg", "sneaky"},
			{"list", []string{"a", "b"}},
		},
	}
	line := in.AppendJSON(nil)
	if bytes.Count(line, []byte("\n")) != 1 || line[len(line)-1] != '\n' {
		t.Fatalf("a record must be exactly one line: %q", line)
	}
	if !bytes.HasPrefix(line, []byte(`{"time":"2026-01-02T14:04:05.120Z","level":"ERROR","component":"imap","msg":`)) {
		t.Errorf("leading fields changed, grep patterns depend on them: %s", line)
	}

	out, ok := ParseEntry(line)
	if !ok {
		t.Fatalf("own line does not parse: %s", line)
	}
	if !out.Time.Equal(in.Time) || out.Level != in.Level || out.Component != in.Component || out.Message != in.Message ||
		out.PID != in.PID || out.TraceID != in.TraceID || out.SpanID != in.SpanID {
		t.Errorf("round trip changed the record: %+v", out)
	}
	if len(out.Attrs) != len(in.Attrs) {
		t.Fatalf("attributes = %+v", out.Attrs)
	}
	for i, a := range in.Attrs {
		if out.Attrs[i].Key != a.Key {
			t.Errorf("attribute %d is %q, want %q (order and names must survive)", i, out.Attrs[i].Key, a.Key)
		}
	}

	for _, bad := range []string{"", "   ", "2026/01/02 15:04:05 [4711] [wg] old text line", `{"level":"INFO"}`, `{"time":"nonsense"}`, `{"time":`} {
		if _, ok := ParseEntry([]byte(bad)); ok {
			t.Errorf("%q parsed as a record", bad)
		}
	}
}

func TestTextRendering(t *testing.T) {
	e := Entry{
		Time:      time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC),
		Level:     slog.LevelWarn,
		Component: "ssh",
		Message:   "exec refused\x1b[31m\nfake line",
		TraceID:   "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:    "00f067aa0ba902b7",
		Attrs: []Attr{
			{"connection", "box"}, {"command", "rm -rf /tmp/x; echo \"hi\""}, {"empty", ""},
			{"evil", "a\nb\x1b[0m\u202e"}, {"n", int64(3)},
		},
	}
	got := e.Text(TextOptions{UTC: true})
	want := `2026-01-02T15:04:05.000Z WARN  [ssh] exec refused [31m fake line connection=box command="rm -rf /tmp/x; echo \"hi\"" empty="" evil="a\nb\x1b[0m\u202e" n=3 call=00f067aa`
	if got != want {
		t.Errorf("text\n got %s\nwant %s", got, want)
	}
	if strings.ContainsAny(got, "\n\x1b\u202e") {
		t.Error("a value broke out of its line or kept an escape sequence")
	}
	if got := e.Text(TextOptions{NoTime: true}); !strings.HasPrefix(got, "WARN  [ssh]") {
		t.Errorf("NoTime = %q", got)
	}
	if got := (Entry{Foreign: "old\x1b[2J text"}).Text(TextOptions{}); got != "? old [2J text" {
		t.Errorf("foreign line = %q", got)
	}
}

func TestConsoleSink(t *testing.T) {
	e := Entry{Time: time.Now(), Level: slog.LevelInfo, Component: "mux", Message: "starting"}
	errEntry := Entry{Time: time.Now(), Level: slog.LevelError, Component: "mux", Message: "failed"}

	var all bytes.Buffer
	s := newConsoleSink(&all, FormatText, slog.LevelDebug)
	s.Write(e)
	if !strings.Contains(all.String(), "INFO  [mux] starting\n") {
		t.Errorf("text = %q", all.String())
	}

	// A stdio instance: errors only.
	var quiet bytes.Buffer
	s = newConsoleSink(&quiet, FormatText, slog.LevelError)
	s.Write(e)
	s.Write(errEntry)
	if strings.Contains(quiet.String(), "starting") || !strings.Contains(quiet.String(), "ERROR [mux] failed") {
		t.Errorf("stdio stderr = %q", quiet.String())
	}

	var js bytes.Buffer
	s = newConsoleSink(&js, "JSON", slog.LevelDebug)
	s.Write(e)
	if _, ok := ParseEntry(js.Bytes()); !ok {
		t.Errorf("json = %q", js.String())
	}

	// Under the systemd journal: its priority prefix, and no time of our own.
	var jd bytes.Buffer
	s = newConsoleSink(&jd, FormatText, slog.LevelDebug)
	s.journald = true
	s.Write(e)
	s.Write(errEntry)
	if jd.String() != "<6>INFO  [mux] starting\n<3>ERROR [mux] failed\n" {
		t.Errorf("journald = %q", jd.String())
	}
}

func TestSetupWritesJSONLinesAndRoutesTheStandardLogger(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	path, err := Setup(Options{Dir: dir, Stdio: true})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if path != filepath.Join(dir, FileName) || Path() != path {
		t.Fatalf("path = %q, Path() = %q", path, Path())
	}

	For("config").Info("configuration loaded", "connections", 3)
	log.Printf("a dependency says %d", 42)
	slog.Info("through the default logger")

	got := readLog(t, path)
	if len(got) != 3 {
		t.Fatalf("log holds %d records: %+v", len(got), got)
	}
	if got[0].Component != "config" || got[0].Message != "configuration loaded" {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].Component != "stdlib" || got[1].Message != "a dependency says 42" {
		t.Errorf("standard logger = %+v", got[1])
	}
	if got[2].Component != "mux" {
		t.Errorf("default logger = %+v", got[2])
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, CrashFileName)); err != nil {
		t.Errorf("no crash file: %v", err)
	}
}

func TestSetupMovesALegacyTextLogAside(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	old := "\n2026/01/02 15:04:05 [4711] [mux] mux 0.58.0 starting\n"
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	path, err := Setup(Options{Dir: dir, Stdio: true})
	if err != nil {
		t.Fatal(err)
	}
	For("mux").Info("starting")

	if data, _ := os.ReadFile(filepath.Join(dir, LegacyFileName)); string(data) != old {
		t.Errorf("legacy file = %q", data)
	}
	if got := readLog(t, path); len(got) != 1 || got[0].Foreign != "" {
		t.Errorf("live file = %+v", got)
	}

	// A structured log is left where it is on the next start.
	if _, err := Setup(Options{Dir: dir, Stdio: true}); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, path); len(got) != 1 {
		t.Errorf("a structured log was moved aside: %+v", got)
	}
}

func TestConfigureAppliesTheFileLimits(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	path, err := Setup(Options{Dir: dir, Stdio: true}) // stdio: nothing but errors on stderr
	if err != nil {
		t.Fatal(err)
	}
	Configure(Settings{Journal: journal.Options{MaxSize: 2000, MaxFiles: 2}})
	logger := For("test")
	for i := 0; i < 2000; i++ {
		logger.Info("filling the file", "n", i, "pad", strings.Repeat("x", 100))
	}
	if _, err := os.Stat(journal.Generation(path, 1)); err != nil {
		t.Errorf("the limit from the configuration did not rotate the file: %v", err)
	}
	if _, err := os.Stat(journal.Generation(path, 3)); !os.IsNotExist(err) {
		t.Errorf("more generations than configured (%v)", err)
	}
}

func TestLongValuesAreCutNotDropped(t *testing.T) {
	entries, restore := Capture()
	defer restore()
	For("test").Info("big", "payload", strings.Repeat("é", 20_000), "small", "kept")
	e := entries()[0]
	payload, _ := e.Attr("payload")
	s := payload.(string)
	if len(s) > maxValue+64 || !strings.Contains(s, "more bytes") {
		t.Errorf("value of %d bytes kept", len(s))
	}
	if v, _ := e.Attr("small"); v != "kept" {
		t.Errorf("small = %v", v)
	}
	if line := e.AppendJSON(nil); len(line) >= journal.MaxLine {
		t.Errorf("record of %d bytes would be refused by the file", len(line))
	}
}

func TestQueryFiltersAndShowsForeignLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	base := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var buf []byte
	add := func(offset time.Duration, level slog.Level, component, msg, span string, pid int) {
		buf = Entry{Time: base.Add(offset), Level: level, Component: component, Message: msg, PID: pid,
			TraceID: strings.Repeat("ab", 16), SpanID: span}.AppendJSON(buf)
	}
	add(0, slog.LevelInfo, "mux", "starting", "", 1)
	add(time.Minute, slog.LevelDebug, "wireguard", "endpoint resolved", "", 1)
	buf = append(buf, "2026/01/02 12:01:30 [9] [mux] line of an older version\n"...)
	add(2*time.Minute, slog.LevelWarn, "wireguard", "switching endpoint", "", 1)
	add(3*time.Minute, slog.LevelError, "imap", "login failed", "00f067aa0ba902b7", 2)
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}

	messages := func(f Filter, limit int) string {
		entries, err := Query(path, f, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if e.Foreign != "" {
				out = append(out, "?")
			} else {
				out = append(out, e.Message)
			}
		}
		return strings.Join(out, "|")
	}
	for name, tc := range map[string]struct {
		f     Filter
		limit int
		want  string
	}{
		"everything, newest first": {Filter{}, 10, "login failed|switching endpoint|?|endpoint resolved|starting"},
		"limit":                    {Filter{}, 2, "login failed|switching endpoint"},
		"level":                    {Filter{MinLevel: slog.LevelWarn, HasLevel: true}, 10, "login failed|switching endpoint"},
		"component":                {Filter{Component: "wireguard"}, 10, "switching endpoint|endpoint resolved"},
		"call":                     {Filter{Span: "00f067"}, 10, "login failed"},
		"trace":                    {Filter{Trace: "ABAB"}, 10, "login failed|switching endpoint|endpoint resolved|starting"},
		"pid":                      {Filter{PID: 2}, 10, "login failed"},
		// The line of the older version stands after 12:01 in the file.
		"since": {Filter{Since: base.Add(90 * time.Second)}, 10, "login failed|switching endpoint|?"},
		"until": {Filter{Until: base.Add(30 * time.Second)}, 10, "starting"},
	} {
		if got := messages(tc.f, tc.limit); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestFollow(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	w, err := journal.Open(path, journal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan Entry, 4)
	go Follow(ctx, path, Filter{MinLevel: slog.LevelWarn, HasLevel: true}, func(e Entry) { got <- e })
	time.Sleep(600 * time.Millisecond)

	w.WriteLine(Entry{Time: time.Now(), Level: slog.LevelInfo, Message: "not this one"}.AppendJSON(nil))
	w.WriteLine(Entry{Time: time.Now(), Level: slog.LevelError, Message: "this one"}.AppendJSON(nil))
	select {
	case e := <-got:
		if e.Message != "this one" {
			t.Errorf("followed %q", e.Message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{"": slog.LevelInfo, "Debug": slog.LevelDebug, " WARN ": slog.LevelWarn, "warning": slog.LevelWarn, "error": slog.LevelError} {
		if got, err := ParseLevel(in); err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Error("an unknown level was accepted")
	}
}

// What a start logs before its configuration is read goes to stderr once
// the format is known — every line in that format, none before it. That
// holds for the complaint about a log file that cannot be written too.
func TestTheFirstLinesWaitForTheFormat(t *testing.T) {
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	reset(t)
	real := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() {
		os.Stderr = real
		stderr.Close()
	})
	read := func() string {
		b, _ := os.ReadFile(stderr.Name())
		return string(b)
	}

	if _, err := Setup(Options{Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	logger := For("mux")
	logger.Info("starting")
	// The log file cannot be written: its descriptor is closed under it.
	setupMu.Lock()
	file.w.Close()
	setupMu.Unlock()
	logger.Info("configuration loaded")
	if got := read(); got != "" {
		t.Fatalf("written before the format is known: %q", got)
	}

	Configure(Settings{Level: slog.LevelInfo, Format: FormatJSON})
	logger.Info("listening")
	lines := strings.Split(strings.TrimSpace(read()), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d lines on stderr, want the two that waited, the complaint and the one after: %q", len(lines), lines)
	}
	var messages []string
	for _, line := range lines {
		e, ok := ParseEntry([]byte(line))
		if !ok {
			t.Fatalf("not a JSON record: %q", line)
		}
		messages = append(messages, e.Message)
	}
	if !strings.Contains(strings.Join(messages, "|"), "log file not written") || messages[0] != "starting" {
		t.Errorf("messages = %q", messages)
	}
}

// A start that ends before its configuration is read lets go of what it
// held, in the format it knows; a sink that holds lets through what it has
// no room for.
func TestReleaseWritesWhatWasHeld(t *testing.T) {
	var out bytes.Buffer
	s := newConsoleSink(&out, "", slog.LevelDebug)
	s.holding = true
	first := Entry{Time: time.Now(), Level: slog.LevelError, Component: "mux", Message: "configuration not loaded"}
	for i := 0; i < maxHeld+5; i++ {
		s.Write(first)
	}
	if got := strings.Count(out.String(), "configuration not loaded"); got != 5 {
		t.Errorf("%d records let through by a full sink, want 5", got)
	}
	if got := len(s.release()); got != maxHeld {
		t.Errorf("held %d records, the limit is %d", got, maxHeld)
	}
	s.Write(first)
	if got := strings.Count(out.String(), "configuration not loaded"); got != 6 {
		t.Errorf("after release: %d records written", got)
	}
}

// The short ID of a call in a text line cannot carry a line break or an
// escape sequence into a terminal.
func TestTextLineEscapesTheCallID(t *testing.T) {
	e := Entry{Time: time.Now(), Level: slog.LevelInfo, Component: "mux", Message: "m", SpanID: "ab\x1b[2J\ncd"}
	if text := e.Text(TextOptions{}); strings.ContainsAny(text, "\x1b\n") {
		t.Errorf("text = %q", text)
	}
}

// A line is one record. Two run together are no record — the reader shows
// such a line as unreadable instead of losing the second in silence — and a
// value that is not text is written as escapes.
func TestALineIsOneRecordAndBytesAreEscaped(t *testing.T) {
	one := Entry{Time: time.Now(), Level: slog.LevelInfo, Component: "mux", Message: "m"}.AppendJSON(nil)
	one = bytes.TrimRight(one, "\n")
	if _, ok := ParseEntry(one); !ok {
		t.Fatalf("not a record: %s", one)
	}
	if _, ok := ParseEntry(append(append([]byte{}, one...), one...)); ok {
		t.Error("two records in one line were read as one")
	}
	if _, ok := ParseEntry(append(append([]byte{}, one...), " trailing"...)); ok {
		t.Error("a record with something behind it was read as a record")
	}
	if got := textValue("ab\x9bcd"); strings.ContainsRune(got, 0x9b) || !strings.Contains(got, `\x9b`) {
		t.Errorf("textValue = %q", got)
	}
}

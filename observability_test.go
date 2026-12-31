package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
	"github.com/smnhffmnn/mux/internal/tools"
)

// recorded sets up a state directory with a journal holding three calls and
// a log holding four records, and returns the directory, the store and the
// span ID of the refused call.
func recorded(t *testing.T) (dir string, store *activity.Store, refusedID string) {
	t.Helper()
	dir = t.TempDir()
	store, stop := telemetry.StartTest(dir)
	t.Cleanup(stop)

	telemetry.DeclareTool("tracker_get_issue", telemetry.ToolInfo{Connection: "tracker", Type: "youtrack-rest", Access: activity.AccessRead})
	telemetry.DeclareTool("box_exec", telemetry.ToolInfo{Connection: "box", Type: "ssh", Access: activity.AccessWrite})

	ctx := context.Background()
	telemetry.CallTool(ctx, "tracker_get_issue", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("issue"), nil
	}, map[string]any{"issue": "DEMO-42"})
	telemetry.CallTool(ctx, "box_exec", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		telemetry.RecordSSH(ctx, telemetry.SSHRecord{Tool: "exec", User: "deploy", Host: "box.internal", Port: 22,
			Command: "rm -rf /", Start: time.Now(), Refused: telemetry.RefusedPolicy})
		return telemetry.Refuse(ctx, telemetry.RefusedPolicy, "refused: \"rm -rf /\" is on the deny list"), nil
	}, map[string]any{"command": "rm", "args": []any{"-rf", "/"}})
	telemetry.CallTool(ctx, "box_exec", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		exit := 0
		telemetry.RecordSSH(ctx, telemetry.SSHRecord{Tool: "exec", User: "deploy", Host: "box.internal", Port: 22,
			Command: "uptime", Start: time.Now().Add(-40 * time.Millisecond), Duration: 40 * time.Millisecond, ExitCode: &exit, Bytes: 61})
		return mcp.NewToolResultText("up 3 days"), nil
	}, map[string]any{"command": "uptime"})

	calls, err := store.Query(activity.Filter{Outcome: activity.OutcomeRefused}, 1)
	if err != nil || len(calls) != 1 {
		t.Fatalf("setup: %v %+v", err, calls)
	}
	refusedID = calls[0].SpanID

	now := time.Now()
	var log []byte
	for _, e := range []logging.Entry{
		{Time: now.Add(-3 * time.Second), Level: slog.LevelInfo, Component: "mux", Message: "starting", PID: 7},
		{Time: now.Add(-2 * time.Second), Level: slog.LevelDebug, Component: "wireguard", Message: "endpoint resolved", PID: 7},
		{Time: now.Add(-time.Second), Level: slog.LevelWarn, Component: "ssh", Message: "exec refused", PID: 7,
			TraceID: calls[0].TraceID, SpanID: refusedID, Attrs: []logging.Attr{{Key: "connection", Value: "box"}}},
		{Time: now, Level: slog.LevelError, Component: "imap", Message: "login failed", PID: 8},
	} {
		log = e.AppendJSON(log)
	}
	if err := os.WriteFile(filepath.Join(dir, logging.FileName), log, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, store, refusedID
}

func get(t *testing.T, h http.Handler, url string, header ...string) (int, map[string]json.RawMessage) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1]
		} else {
			req.Header.Set(header[i], header[i+1])
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body is not a JSON object: %s", url, rec.Body.String())
	}
	return rec.Code, body
}

// The same named values select calls on the command line and wherever else
// a filter is built from text.
func TestActivityFilterSelectsCalls(t *testing.T) {
	_, store, _ := recorded(t)
	names := func(values map[string]string, limit int) string {
		f, err := activityFilter(func(k string) string { return values[k] }, time.Now())
		if err != nil {
			t.Fatalf("%v: %v", values, err)
		}
		recs, err := store.Query(f, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range recs {
			out = append(out, r.Tool+":"+r.Outcome)
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct {
		values map[string]string
		limit  int
		want   string
	}{
		{nil, 50, "box_exec:ok box_exec:refused tracker_get_issue:ok"},
		{map[string]string{"connection": "box"}, 50, "box_exec:ok box_exec:refused"},
		{map[string]string{"errors": "1"}, 50, "box_exec:refused"},
		{map[string]string{"writes": "true"}, 50, "box_exec:ok box_exec:refused"},
		{map[string]string{"tool": "tracker_*"}, 5, "tracker_get_issue:ok"},
		{map[string]string{"outcome": "refused"}, 50, "box_exec:refused"},
		{nil, 1, "box_exec:ok"},
		{map[string]string{"since": "1h"}, 50, "box_exec:ok box_exec:refused tracker_get_issue:ok"},
		{map[string]string{"until": "2000-01-01"}, 50, ""},
	} {
		if got := names(tc.values, tc.limit); got != tc.want {
			t.Errorf("%v, limit %d = %q, want %q", tc.values, tc.limit, got, tc.want)
		}
	}
	for _, bad := range []map[string]string{{"since": "yesterday"}, {"outcome": "maybe"}, {"tool": "["}} {
		if _, err := activityFilter(func(k string) string { return bad[k] }, time.Now()); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

// The listener serves the ssh audit, from the journal, in the shape it has
// always had — and neither the journal nor the log: those are read from
// their files, not from a port every program on the machine can reach.
func TestTheListenerServesTheSSHAuditAndNotTheRecords(t *testing.T) {
	_, store, refusedID := recorded(t)
	mux := http.NewServeMux()
	(&observability{store: store}).Mount(mux)

	tools.SetActivityStore(store)
	defer tools.SetActivityStore(nil)
	code, body := get(t, mux, "http://127.0.0.1:7700/audit/ssh?connection=box")
	var entries []tools.SSHAuditEntry
	json.Unmarshal(body["entries"], &entries)
	if code != 200 || len(entries) != 2 || string(body["count"]) != "2" {
		t.Fatalf("/audit/ssh = %d %s", code, body)
	}
	ran, refused := entries[0], entries[1]
	if ran.Tool != "exec" || ran.Command != "uptime" || ran.Target != "deploy@box.internal:22" || ran.Connection != "box" ||
		ran.ExitCode == nil || *ran.ExitCode != 0 || ran.Bytes != 61 || ran.DurationMS < 30 || ran.Refused != "" {
		t.Errorf("executed entry = %+v", ran)
	}
	if refused.Command != "rm -rf /" || !strings.Contains(refused.Refused, "deny list") || refused.ExitCode != nil {
		t.Errorf("refused entry = %+v", refused)
	}
	if _, body := get(t, mux, "http://127.0.0.1:7700/audit/ssh?connection=other"); string(body["count"]) != "0" {
		t.Errorf("audit of another connection = %s", body)
	}

	for _, path := range []string{"/activity", "/activity/" + refusedID, "/log"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7700"+path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404: the records have no endpoint", path, rec.Code)
		}
	}
}

func TestTheAuditRefusesABrowserFromElsewhere(t *testing.T) {
	_, store, _ := recorded(t)
	mux := http.NewServeMux()
	(&observability{store: store}).Mount(mux)

	const path = "/audit/ssh"
	for name, header := range map[string][]string{
		"rebound host":     {"Host", "attacker.example.com"},
		"cross-site page":  {"Origin", "https://attacker.example.com"},
		"cross-site fetch": {"Sec-Fetch-Site", "cross-site"},
	} {
		if code, _ := get(t, mux, "http://127.0.0.1:7700"+path, header...); code != http.StatusForbidden {
			t.Errorf("%s with %s = %d, want 403", path, name, code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "http://localhost:7700"+path, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Errorf("%s refused a plain loopback request", path)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%s headers = %v", path, rec.Header())
	}
}

func TestFilters(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.Local)
	for in, want := range map[string]time.Time{
		"":                     {},
		"90s":                  now.Add(-90 * time.Second),
		"2h":                   now.Add(-2 * time.Hour),
		"3d":                   now.Add(-72 * time.Hour),
		"0.5d":                 now.Add(-12 * time.Hour),
		"2026-01-01":           time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local),
		"2026-01-01 08:30":     time.Date(2026, 1, 1, 8, 30, 0, 0, time.Local),
		"2026-01-01T08:30:15":  time.Date(2026, 1, 1, 8, 30, 15, 0, time.Local),
		"2026-01-01T08:30:15Z": time.Date(2026, 1, 1, 8, 30, 15, 0, time.UTC),
	} {
		got, err := parseTime(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "-2h", "2026-13-01"} {
		if _, err := parseTime(bad, now); err == nil {
			t.Errorf("parseTime(%q) was accepted", bad)
		}
	}

	values := map[string]string{"level": "warn", "component": "wireguard", "call": "abc", "pid": "7", "since": "1h"}
	f, err := logFilter(func(k string) string { return values[k] }, now)
	if err != nil || !f.HasLevel || f.MinLevel != slog.LevelWarn || f.Component != "wireguard" || f.Span != "abc" || f.PID != 7 || f.Since.IsZero() {
		t.Errorf("logFilter = %+v, %v", f, err)
	}
	if _, err := logFilter(func(k string) string { return map[string]string{"level": "loud"}[k] }, now); err == nil {
		t.Error("an unknown level was accepted")
	}
	if _, err := logFilter(func(k string) string { return map[string]string{"pid": "x"}[k] }, now); err == nil {
		t.Error("a pid that is no number was accepted")
	}
}

func run(t *testing.T, command func([]string, *bytes.Buffer, *bytes.Buffer) int, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = command(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func activityCmd(args []string, out, errOut *bytes.Buffer) int {
	return runActivityCommand(args, out, errOut)
}

func logsCmd(args []string, out, errOut *bytes.Buffer) int { return runLogsCommand(args, out, errOut) }

func TestActivityCommand(t *testing.T) {
	dir, _, refusedID := recorded(t)

	code, out, _ := run(t, activityCmd, "--dir", dir)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != exitOK || len(lines) != 4 || !strings.HasPrefix(lines[0], "TIME") {
		t.Fatalf("mux activity = %d\n%s", code, out)
	}
	// Oldest first, like a log.
	if !strings.Contains(lines[1], "tracker_get_issue") || !strings.Contains(lines[1], "issue=DEMO-42") ||
		!strings.Contains(lines[2], "refused") || !strings.Contains(lines[3], "command=uptime") {
		t.Errorf("list:\n%s", out)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("colors in a pipe:\n%q", out)
	}

	code, out, _ = run(t, activityCmd, "--dir", dir, "--errors", "--json")
	var rec activity.Record
	if code != exitOK || strings.Count(out, "\n") != 1 || json.Unmarshal([]byte(out), &rec) != nil || rec.SpanID != refusedID {
		t.Errorf("--errors --json = %d %s", code, out)
	}

	// Flags may follow the positional arguments.
	code, out, _ = run(t, activityCmd, "show", refusedID[:10], "--dir", dir)
	for _, want := range []string{"call " + refusedID, "box_exec (write)", "box (ssh)", "refused", "policy", "deny list",
		"ssh", "deploy@box.internal:22", "rm -rf /", "[ssh] exec refused connection=box"} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
	if code != exitOK {
		t.Errorf("show = %d", code)
	}

	if code, _, errOut := run(t, activityCmd, "show", "ffffffff", "--dir", dir); code != exitNotFound || !strings.Contains(errOut, "no call") {
		t.Errorf("show of an unknown id = %d %q", code, errOut)
	}
	for _, bad := range [][]string{{"--since", "soon", "--dir", dir}, {"--nonsense"}, {"extra"}, {"show"}} {
		if code, _, _ := run(t, activityCmd, bad...); code != exitUsage {
			t.Errorf("mux activity %v = %d, want %d", bad, code, exitUsage)
		}
	}
	if code, out, _ := run(t, activityCmd, "--help"); code != exitOK || !strings.Contains(out, "mux activity show <id>") {
		t.Errorf("--help = %d %q", code, out)
	}
	if code, out, _ := run(t, activityCmd, "--path", "--dir", dir); code != exitOK || strings.TrimSpace(out) != filepath.Join(dir, activity.FileName) {
		t.Errorf("--path = %d %q", code, out)
	}
	// An empty journal is not an error.
	if code, out, errOut := run(t, activityCmd, "--dir", t.TempDir()); code != exitOK || out != "" || !strings.Contains(errOut, "no calls") {
		t.Errorf("empty journal = %d %q %q", code, out, errOut)
	}
}

func TestLogsCommand(t *testing.T) {
	dir, _, refusedID := recorded(t)

	code, out, _ := run(t, logsCmd, "--dir", dir, "--utc")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != exitOK || len(lines) != 4 || !strings.Contains(lines[0], "INFO  [mux] starting") || !strings.Contains(lines[3], "ERROR [imap] login failed") {
		t.Fatalf("mux logs = %d\n%s", code, out)
	}
	if !strings.HasSuffix(strings.Fields(lines[0])[0], "Z") {
		t.Errorf("--utc: %s", lines[0])
	}
	for args, want := range map[string]int{
		"--level warn":          2,
		"--component wireguard": 1,
		"--call " + refusedID:   1,
		"--pid 8":               1,
		"-n 1":                  1,
		"--since 1h -n 0":       4,
		"--until 2000-01-01":    0,
	} {
		_, out, _ := run(t, logsCmd, append(strings.Fields(args), "--dir", dir)...)
		if got := strings.Count(out, "\n"); got != want {
			t.Errorf("mux logs %s printed %d records, want %d:\n%s", args, got, want, out)
		}
	}
	_, out, _ = run(t, logsCmd, "--dir", dir, "--json", "-n", "1")
	if e, ok := logging.ParseEntry([]byte(out)); !ok || e.Message != "login failed" {
		t.Errorf("--json = %q", out)
	}
	if code, _, _ := run(t, logsCmd, "--level", "loud", "--dir", dir); code != exitUsage {
		t.Errorf("unknown level = %d", code)
	}
	if code, out, _ := run(t, logsCmd, "--path", "--dir", dir); code != exitOK || strings.TrimSpace(out) != filepath.Join(dir, logging.FileName) {
		t.Errorf("--path = %d %q", code, out)
	}
}

func TestOutputCannotRepaintTheTerminal(t *testing.T) {
	if got := printable("ok\x1b[2J\u202e\x07 done"); got != `ok\u001b[2J\u202e\u0007 done` {
		t.Errorf("printable = %q", got)
	}
	if got := printable("plain ünïcödé"); got != "plain ünïcödé" {
		t.Errorf("printable changed ordinary text: %q", got)
	}
	if got := argumentLine(json.RawMessage(`{"b":"two words","a":1,"c":""}`), 100); got != `a=1 c="" b="two words"` {
		t.Errorf("argumentLine = %q", got)
	}
	for _, indent := range []bool{false, true} {
		if got := argumentsView(json.RawMessage(`["a","b c"]`), indent); got != `a "b c"` {
			t.Errorf("argumentsView of names (indent %v) = %q", indent, got)
		}
	}
	if got := argumentsView(json.RawMessage(`{"a":"b"}`), false); got != `{"a":"b"}` {
		t.Errorf("argumentsView of a summary = %q", got)
	}
	if got := argumentsView(json.RawMessage(`{"a":"b"}`), true); got != "{\n  \"a\": \"b\"\n}" {
		t.Errorf("argumentsView of a summary, indented = %q", got)
	}
	// Pairs of one length stand by name, and a length is counted in
	// characters.
	if got := argumentLine(json.RawMessage(`{"zzzz":"1","b":"22","a":"33","é":"éé"}`), 100); got != `a=33 b=22 é=éé zzzz=1` {
		t.Errorf("argumentLine of pairs of one length = %q", got)
	}
	// What names the call stands in front of what was written, whatever
	// the names are.
	full := json.RawMessage(`{"body":"{\"state\": \"d5785bb3-9dbd-4c95-bcbb-0afd2f746995\"}","method":"PATCH","output_file":"blob","path":"/api/v1/items/7"}`)
	if got := argumentLine(full, 60); !strings.HasPrefix(got, `method=PATCH output_file=blob path=/api/v1/items/7 body=`) {
		t.Errorf("argumentLine of a call with a body = %q", got)
	}
	if got := argumentLine(json.RawMessage(`["a","b c"]`), 100); got != `a "b c"` {
		t.Errorf("argumentLine of names = %q", got)
	}
	if got := argumentLine(json.RawMessage(`{"q":"`+strings.Repeat("x", 300)+`"}`), 20); len([]rune(got)) != 20 {
		t.Errorf("argumentLine not cut: %d", len([]rune(got)))
	}
}

func TestReorder(t *testing.T) {
	valued := map[string]bool{"n": true, "dir": true}
	flags, pos := reorder([]string{"show", "abc", "--json", "-n", "5", "--dir=/x", "--", "-literal"}, valued)
	if strings.Join(flags, " ") != "--json -n 5 --dir=/x" || strings.Join(pos, " ") != "show abc -literal" {
		t.Errorf("flags %v, positional %v", flags, pos)
	}
}

func TestLogConfigIsApplied(t *testing.T) {
	entries, restore := logging.Capture()
	defer restore()
	t.Setenv(config.LogLevelEnv, "")
	t.Setenv(config.LogFormatEnv, "")
	cfg := &config.Config{}
	cfg.Log = &config.LogConfig{
		Level:        "loud",
		Levels:       map[string]string{"wireguard": "debug", "vault": "nonsense"},
		StderrFormat: "yaml",
		MaxSize:      "ten",
	}
	applyLogConfig(cfg)

	var warned []string
	for _, e := range entries() {
		if e.Level == slog.LevelWarn {
			warned = append(warned, e.Message)
		}
	}
	// Every invalid value is named, and none of them stops the start.
	if len(warned) != 4 {
		t.Errorf("warnings = %q", warned)
	}
	if opts := journalOptions(&config.Config{Log: &config.LogConfig{MaxSize: "5MB", MaxFiles: 2}}); opts.MaxSize != 5<<20 || opts.MaxFiles != 2 {
		t.Errorf("journalOptions = %+v", opts)
	}
}

// The list is where the question "why?" comes up, so the answer stands
// there: the rule that refused a call, the error it ended with.
func TestActivityListSaysWhyACallDidNotGoWell(t *testing.T) {
	dir, _, _ := recorded(t)
	_, out, _ := run(t, activityCmd, "--dir", dir, "--errors")
	if !strings.Contains(out, "refused (policy)") || !strings.Contains(out, "deny list") {
		t.Errorf("the list does not say why:\n%s", out)
	}
}

// What the command prints as JSON is text for a terminal too: no character
// that a terminal acts on or that reorders what is shown, and no escaping
// meant for HTML.
func TestJSONOutputIsSafeAndPlain(t *testing.T) {
	rec := activity.Record{V: 1, SpanID: "ab", Tool: "t", Error: "a & b <c>\u009b31m \u202e reversed"}
	line := jsonLine(rec, false)
	if strings.ContainsAny(line, "\u009b\u202e") {
		t.Errorf("unprintable characters in %q", line)
	}
	if !strings.Contains(line, `a & b <c>`) || !strings.Contains(line, `\u009b`) || !strings.Contains(line, `\u202e`) {
		t.Errorf("line = %s", line)
	}
	var back activity.Record
	if err := json.Unmarshal([]byte(line), &back); err != nil || back.Error != rec.Error {
		t.Errorf("the line does not read back as the record: %v, %q", err, back.Error)
	}
	if got := jsonLine(map[string]string{"a": "plain ünïcödé 日本"}, false); got != `{"a":"plain ünïcödé 日本"}` {
		t.Errorf("ordinary text was changed: %s", got)
	}
}

// A file that cannot be read is not a wrong invocation, and a pattern that
// is none is not "no calls".
func TestExitCodesTellAWrongCallFromAFileThatCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	// A directory where the journal should be.
	if err := os.Mkdir(filepath.Join(dir, activity.FileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := run(t, activityCmd, "--dir", dir); code != exitNotFound || errOut == "" {
		t.Errorf("unreadable journal = %d %q, want %d", code, errOut, exitNotFound)
	}
	if code, _, errOut := run(t, activityCmd, "--dir", t.TempDir(), "--tool", "["); code != exitUsage || !strings.Contains(errOut, "pattern") {
		t.Errorf("a malformed pattern = %d %q, want %d", code, errOut, exitUsage)
	}
}

// A call this instance is running is listed as running and nowhere else; one
// that ended while the answer was put together is listed as ended.
func TestRunningAndEndedCallsAreNotListedTwice(t *testing.T) {
	running := []activity.Record{{SpanID: "a", Running: true}, {SpanID: "b", Running: true}}
	calls := []activity.Record{
		{SpanID: "b", Outcome: activity.OutcomeOK},                        // ended in between
		{SpanID: "a", Outcome: activity.OutcomeUnfinished, Running: true}, // the same call, from the file
		{SpanID: "c", Outcome: activity.OutcomeUnfinished},                // of another process
		{SpanID: "d", Outcome: activity.OutcomeError},
	}
	still, rest := separateRunning(running, calls)
	if len(still) != 1 || still[0].SpanID != "a" {
		t.Errorf("running = %+v", still)
	}
	var ids []string
	for _, c := range rest {
		ids = append(ids, c.SpanID)
	}
	if strings.Join(ids, "") != "bcd" {
		t.Errorf("calls = %v", ids)
	}
}

func TestDurationsDoNotRoundIntoTheNextUnit(t *testing.T) {
	for ms, want := range map[int64]string{0: "0ms", 999: "999ms", 1000: "1.0s", 59_949: "59.9s", 59_999: "1m0s", 119_600: "2m0s"} {
		if got := formatDuration(ms); got != want {
			t.Errorf("formatDuration(%d) = %q, want %q", ms, got, want)
		}
	}
	// A call without an end has no duration to show.
	if got := callDuration(activity.Record{Outcome: activity.OutcomeUnfinished}); got != "" {
		t.Errorf("duration of an unfinished call = %q", got)
	}
}

// A name or a value an agent chose cannot make the line say something else:
// what is not a plain word stands in quotes.
func TestArgumentLineCannotBeForged(t *testing.T) {
	raw := json.RawMessage(`{"tz=UTC  ← refused (policy): \"rm -rf /\" is on the deny list   ":1,"a":"x\" outcome=\"refused","z":"plain"}`)
	got := argumentLine(raw, 300)
	want := `z=plain a="x\" outcome=\"refused" "tz=UTC  ← refused (policy): \"rm -rf /\" is on the deny list   "=1`
	if got != want {
		t.Errorf("argumentLine\n got %s\nwant %s", got, want)
	}
	if got := printable("tag \U000e0041 1"); got != `tag \U000e0041 1` {
		t.Errorf("printable = %q", got)
	}
}

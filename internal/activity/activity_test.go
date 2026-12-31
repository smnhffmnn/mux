package activity

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/smnhffmnn/mux/internal/journal"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir(), journal.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var epoch = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func call(n int, tool string, mutate ...func(*Record)) Record {
	r := Record{
		Time:    epoch.Add(time.Duration(n) * time.Minute),
		TraceID: fmt.Sprintf("%032x", n),
		SpanID:  fmt.Sprintf("%016x", n),
		Tool:    tool, Connection: "tracker", ConnectionType: "youtrack-rest",
		Access: AccessRead, Outcome: OutcomeOK, DurationMS: 100,
	}
	for _, m := range mutate {
		m(&r)
	}
	return r
}

func tools(recs []Record) string {
	var out []string
	for _, r := range recs {
		s := r.Tool
		if r.Outcome != OutcomeOK {
			s += ":" + r.Outcome
		}
		if r.Running {
			s += ":running"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestStoreWritesStartThenRecordAndPairsThem(t *testing.T) {
	s := open(t)
	a, b := call(1, "a"), call(2, "b")

	if err := s.Begin(a); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(b); err != nil {
		t.Fatal(err)
	}
	if got := s.Running(); len(got) != 2 || got[0].Tool != "a" || !got[0].Running || got[0].DurationMS <= 0 {
		t.Fatalf("running = %+v", got)
	}

	// Both have started and none has ended: a reader of the file sees two
	// calls without an end; this process knows they are running.
	fromFile, _ := QueryFile(s.Path(), Filter{}, 10)
	if tools(fromFile) != "b:unfinished a:unfinished" {
		t.Errorf("file view = %s", tools(fromFile))
	}
	fromStore, _ := s.Query(Filter{}, 10)
	if tools(fromStore) != "b:unfinished:running a:unfinished:running" {
		t.Errorf("store view = %s", tools(fromStore))
	}

	if err := s.End(a); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Query(Filter{}, 10)
	if tools(got) != "a b:unfinished:running" {
		t.Errorf("after one ended = %s", tools(got))
	}
	if got[0].V != SchemaVersion || got[0].Run == "" || got[0].PID != os.Getpid() || got[0].Event != "" {
		t.Errorf("record = %+v", got[0])
	}

	// Shutdown with b still running.
	s.Interrupt()
	got, _ = s.Query(Filter{}, 10)
	if tools(got) != "b:interrupted a" || len(s.Running()) != 0 {
		t.Errorf("after interrupt = %s, running %d", tools(got), len(s.Running()))
	}

	data, _ := os.ReadFile(s.Path())
	if n := strings.Count(string(data), "\n"); n != 4 {
		t.Errorf("file has %d lines, want two starts and two records", n)
	}
}

func TestFilter(t *testing.T) {
	s := open(t)
	exit := 2
	recs := []Record{
		call(1, "tracker_get_issue"),
		call(2, "tracker_update_issue", func(r *Record) { r.Access = AccessWrite }),
		call(3, "mail_send", func(r *Record) {
			r.Connection, r.Access, r.Outcome, r.Error = "mail", AccessWrite, OutcomeError, "smtp said no"
			r.Client = &Client{Name: "claude-code"}
		}),
		call(4, "box_exec", func(r *Record) {
			r.Connection, r.Access, r.Outcome, r.Refusal = "box", AccessWrite, OutcomeRefused, "policy"
		}),
		call(5, "box_exec", func(r *Record) {
			r.Connection, r.Access = "box", AccessUnknown
			r.Operations = []Operation{{Kind: KindSSH, Name: "exec", ExitCode: &exit}}
			r.UpstreamErrors = 1
		}),
		call(6, "", func(r *Record) { r.Origin, r.Name = OriginMux, "GET" }),
	}
	for _, r := range recs {
		if err := s.End(r); err != nil {
			t.Fatal(err)
		}
	}

	for name, tc := range map[string]struct {
		f    Filter
		want string
	}{
		"tool calls only, newest first": {Filter{}, "box_exec box_exec:refused mail_send:error tracker_update_issue tracker_get_issue"},
		"everything":                    {Filter{Origin: "*"}, " box_exec box_exec:refused mail_send:error tracker_update_issue tracker_get_issue"},
		"mux only":                      {Filter{Origin: OriginMux}, ""},
		"connection":                    {Filter{Connection: "box"}, "box_exec box_exec:refused"},
		"tool pattern":                  {Filter{Tool: "tracker_*"}, "tracker_update_issue tracker_get_issue"},
		"errors":                        {Filter{Errors: true}, "box_exec box_exec:refused mail_send:error"},
		// Everything not known to only read — the undeclared tool included.
		"writes":                      {Filter{Writes: true}, "box_exec box_exec:refused mail_send:error tracker_update_issue"},
		"outcome":                     {Filter{Outcome: OutcomeRefused}, "box_exec:refused"},
		"client":                      {Filter{Client: "claude-code"}, "mail_send:error"},
		"operation":                   {Filter{OperationKind: KindSSH}, "box_exec"},
		"span":                        {Filter{Span: "0000000000000003"}, "mail_send:error"},
		"trace":                       {Filter{Trace: fmt.Sprintf("%032X", 2)}, "tracker_update_issue"},
		"since":                       {Filter{Since: epoch.Add(4*time.Minute + 30*time.Second)}, "box_exec"},
		"until":                       {Filter{Until: epoch.Add(90 * time.Second)}, "tracker_get_issue"},
		"bad pattern matches nothing": {Filter{Tool: "[unclosed"}, ""},
	} {
		got, err := s.Query(tc.f, 100)
		if err != nil {
			t.Fatal(err)
		}
		if tools(got) != tc.want {
			t.Errorf("%s: %q, want %q", name, tools(got), tc.want)
		}
	}

	if got, _ := s.Query(Filter{}, 2); len(got) != 2 {
		t.Errorf("limit 2 returned %d", len(got))
	}
	if got, _ := s.Query(Filter{}, 1<<30); len(got) > MaxQuery {
		t.Errorf("a query returned %d records", len(got))
	}
}

func TestSinceFindsALongCallThatEndedLate(t *testing.T) {
	s := open(t)
	// Started long before the bound, ended after it: still within it by
	// its end, but not by its start.
	long := call(0, "long_export", func(r *Record) { r.DurationMS = (2 * time.Hour).Milliseconds() })
	short := call(30, "short")
	s.End(short)
	s.End(long)

	got, _ := s.Query(Filter{Since: epoch.Add(20 * time.Minute)}, 10)
	if tools(got) != "short" {
		t.Errorf("since = %q", tools(got))
	}
	// The reader must not stop at the long call's early start.
	got, _ = s.Query(Filter{Since: epoch.Add(-time.Minute)}, 10)
	if tools(got) != "long_export short" {
		t.Errorf("both = %q", tools(got))
	}
}

func TestRecordIsNeverDroppedForItsSize(t *testing.T) {
	s := open(t)
	r := call(1, "poller")
	big := strings.Repeat("x", 2000)
	for i := 0; i < 400; i++ {
		r.Operations = append(r.Operations, Operation{Kind: KindHTTP, Name: "GET", Detail: big})
	}
	r.Arguments = json.RawMessage(`{"q":"` + strings.Repeat("y", 300_000) + `"}`)
	if err := s.End(r); err != nil {
		t.Fatalf("End: %v", err)
	}
	got, _ := QueryFile(s.Path(), Filter{}, 10)
	if len(got) != 1 {
		t.Fatalf("the call is not in the journal")
	}
	if got[0].Tool != "poller" || len(got[0].Operations) != 0 || got[0].OperationsDropped != 400 || got[0].Arguments != nil {
		t.Errorf("stub = tool %q, %d operations, %d dropped, %d bytes of arguments",
			got[0].Tool, len(got[0].Operations), got[0].OperationsDropped, len(got[0].Arguments))
	}
}

func TestStoreWithoutAFileWorksFromMemory(t *testing.T) {
	// A path under a regular file cannot be a directory: the journal cannot
	// be opened, as on a read-only state directory.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(blocker, "state"), journal.Options{})
	if err == nil {
		t.Fatal("Open reported no error")
	}
	if s == nil || s.Path() != "" {
		t.Fatalf("store = %+v", s)
	}
	s.Begin(call(1, "a"))
	s.End(call(1, "a"))
	s.Begin(call(2, "b"))
	got, err := s.Query(Filter{}, 10)
	if err != nil || tools(got) != "b:unfinished:running a" {
		t.Errorf("memory view = %q (%v)", tools(got), err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestSubscribeAndFollow(t *testing.T) {
	s := open(t)
	ch, cancel := s.Subscribe()
	s.Begin(call(1, "a"))
	s.End(call(1, "a"))
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("no signal for a call that started and ended")
	}
	cancel()
	s.End(call(2, "b")) // must not block on the cancelled subscription

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	got := make(chan Record, 8)
	go FollowFile(ctx, s.Path(), Filter{Tool: "c"}, func(r Record) { got <- r })
	time.Sleep(600 * time.Millisecond)
	s.Begin(call(3, "c"))
	s.End(call(3, "c"))
	s.End(call(4, "other"))
	for _, want := range []string{EventStart, ""} {
		select {
		case r := <-got:
			if r.Tool != "c" || r.Event != want {
				t.Errorf("followed %+v, want event %q", r, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out")
		}
	}
}

func TestParseRecordSkipsWhatItDoesNotUnderstand(t *testing.T) {
	good, _ := json.Marshal(Record{V: SchemaVersion, Time: epoch, SpanID: "1", Tool: "a", Outcome: OutcomeOK})
	if r, ok := ParseRecord(append(good, []byte(`,"unknown_field":1`)...)); ok {
		t.Errorf("a broken line parsed: %+v", r)
	}
	withExtra := strings.Replace(string(good), `"v":1`, `"v":1,"field_of_a_later_version":true`, 1)
	if _, ok := ParseRecord([]byte(withExtra)); !ok {
		t.Error("a record with a field this version does not know was skipped")
	}
	for _, bad := range []string{"", "not json", `{"v":2,"time":"2026-01-02T12:00:00Z"}`, `{"v":1}`} {
		if _, ok := ParseRecord([]byte(bad)); ok {
			t.Errorf("%q parsed as a record", bad)
		}
	}
}

func TestOperationFailedAndCutText(t *testing.T) {
	zero, two := 0, 2
	for _, tc := range []struct {
		op   Operation
		want bool
	}{
		{Operation{Status: 200}, false}, {Operation{Status: 404}, true}, {Operation{Error: "x"}, true},
		{Operation{ExitCode: &zero}, false}, {Operation{ExitCode: &two}, true}, {Operation{Refused: "policy"}, false},
	} {
		if got := tc.op.Failed(); got != tc.want {
			t.Errorf("%+v Failed = %v", tc.op, got)
		}
	}
	if got := CutText("héllo wörld", 3); got != "hé…" {
		t.Errorf("CutText = %q", got)
	}
	if got := CutText("short", 10); got != "short" {
		t.Errorf("CutText = %q", got)
	}
}

// A record that could not be written — a full disk — is kept in memory, and
// a reader gets it: "kept in memory" would otherwise be kept from everyone.
func TestCallsThatCouldNotBeWrittenAreStillAnswered(t *testing.T) {
	s := open(t)
	s.Begin(call(1, "written"))
	if err := s.End(call(1, "written")); err != nil {
		t.Fatal(err)
	}
	// The file goes away under the store: every write fails from here on.
	s.w.Close()
	s.Begin(call(2, "in_memory"))
	if err := s.End(call(2, "in_memory", func(r *Record) { r.Outcome = OutcomeError })); err == nil {
		t.Fatal("the write did not fail")
	}
	got, _ := s.Query(Filter{}, 10)
	if tools(got) != "in_memory:error written" {
		t.Errorf("calls = %q", tools(got))
	}
	if got, _ := s.Query(Filter{Errors: true}, 10); tools(got) != "in_memory:error" {
		t.Errorf("with a filter: %q", tools(got))
	}
}

// A call that ends while the file is being read is in the file as begun and
// in the memory of its process as ended. It is shown as what it ended as.
func TestACallThatEndedMeanwhileIsNotShownAsUnfinished(t *testing.T) {
	s := open(t)
	s.Begin(call(1, "racing"))
	// The end is known to the process and has not reached the file: the
	// state a reader finds between the two.
	s.mu.Lock()
	delete(s.running, call(1, "racing").SpanID)
	s.ring[s.next] = call(1, "racing", func(r *Record) { r.Outcome = OutcomeError; r.Run = s.run })
	s.next++
	s.mu.Unlock()

	got, _ := s.Query(Filter{}, 10)
	if tools(got) != "racing:error" {
		t.Errorf("calls = %q", tools(got))
	}
}

// Whatever a record has to give up to fit a line, the refusal is not among
// it.
func TestTheRefusalOutlastsEveryShortening(t *testing.T) {
	r := call(1, "big", func(r *Record) {
		r.V, r.Outcome, r.Refusal = SchemaVersion, OutcomeRefused, "policy"
		for i := 0; i < 1500; i++ {
			r.Operations = append(r.Operations, Operation{Kind: KindDB, Name: "SELECT", Detail: strings.Repeat("c", 400)})
		}
		r.Operations = append(r.Operations, Operation{Kind: KindRefusal, Name: "policy", Detail: "not on the allow list"})
	})
	line, err := fit(r)
	if err != nil || len(line) >= journal.MaxLine {
		t.Fatalf("line of %d bytes, %v", len(line), err)
	}
	back, ok := ParseRecord(line)
	if !ok {
		t.Fatal("the line is not a record")
	}
	last := back.Operations[len(back.Operations)-1]
	if last.Kind != KindRefusal || last.Detail == "" {
		t.Errorf("last operation = %+v", last)
	}
	if back.OperationsDropped+len(back.Operations) != 1501 {
		t.Errorf("kept %d, dropped %d, of 1501", len(back.Operations), back.OperationsDropped)
	}
}

// A rotation that was interrupted between its last two steps leaves the
// same lines in the live file and in the first generation. A call is listed
// once all the same, and one that has not ended is not listed twice either.
func TestLinesLeftTwiceByAnInterruptedRotationAreListedOnce(t *testing.T) {
	s := open(t)
	s.Begin(call(1, "ended"))
	s.End(call(1, "ended"))
	s.Begin(call(2, "open"))
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal.Generation(s.path, 1), data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := QueryFile(s.path, Filter{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if tools(got) != "open:unfinished ended" {
		t.Errorf("calls = %q", tools(got))
	}
}

// A call that replaces its start line in an answer has to pass the filter
// like any other; and a call that is running is in the answer also when its
// start line could not be written.
func TestTheFilterHoldsForWhatMemoryAddsAndRunningCallsAreAlwaysThere(t *testing.T) {
	s := open(t)
	s.Begin(call(1, "ended_meanwhile"))
	s.mu.Lock()
	delete(s.running, call(1, "x").SpanID)
	s.ring[s.next] = call(1, "ended_meanwhile", func(r *Record) { r.Run = s.run })
	s.next++
	s.mu.Unlock()
	if got, _ := s.Query(Filter{Outcome: OutcomeUnfinished}, 10); len(got) != 0 {
		t.Errorf("asked for unfinished calls, got %q", tools(got))
	}

	// The file goes away: the start line of the next call is not written.
	s.w.Close()
	s.Begin(call(2, "no_start_line"))
	got, _ := s.Query(Filter{}, 10)
	if tools(got) != "no_start_line:unfinished:running ended_meanwhile" {
		t.Errorf("calls = %q", tools(got))
	}
}

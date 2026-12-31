package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
)

// record starts a recording for the test and returns the store and a
// function that returns the calls recorded so far, oldest first, tool calls
// and mux's own requests alike.
func record(t *testing.T) (*activity.Store, func() []activity.Record) {
	t.Helper()
	store, stop := StartTest(t.TempDir())
	t.Cleanup(stop)
	return store, func() []activity.Record {
		t.Helper()
		recs, err := store.Query(activity.Filter{Origin: "*"}, 1000)
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
			recs[i], recs[j] = recs[j], recs[i]
		}
		return recs
	}
}

func one(t *testing.T, calls []activity.Record) activity.Record {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("journal holds %d records, want 1: %+v", len(calls), calls)
	}
	return calls[0]
}

func ok(text string) server.ToolHandlerFunc {
	return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(text), nil
	}
}

func TestToolCallIsRecordedWithStartLineAndRecord(t *testing.T) {
	store, calls := record(t)
	DeclareTool("tracker_get_issue", ToolInfo{Connection: "tracker", Type: "youtrack-rest", Access: activity.AccessRead})

	res, err := CallTool(context.Background(), "tracker_get_issue", ok("twelve bytes"), map[string]any{"issue": "DEMO-42"})
	if err != nil || res.IsError {
		t.Fatalf("call failed: %v %+v", err, res)
	}

	r := one(t, calls())
	if r.Tool != "tracker_get_issue" || r.Connection != "tracker" || r.ConnectionType != "youtrack-rest" || r.Access != activity.AccessRead {
		t.Errorf("identity = %q %q %q %q", r.Tool, r.Connection, r.ConnectionType, r.Access)
	}
	if r.Outcome != activity.OutcomeOK || r.Error != "" {
		t.Errorf("outcome = %q, error %q", r.Outcome, r.Error)
	}
	if string(r.Arguments) != `{"issue":"DEMO-42"}` {
		t.Errorf("arguments = %s", r.Arguments)
	}
	if r.Result == nil || r.Result.Bytes != int64(len("twelve bytes")) || r.Result.Truncated {
		t.Errorf("result = %+v", r.Result)
	}
	if len(r.SpanID) != 16 || len(r.TraceID) != 32 || r.Run == "" || r.PID != os.Getpid() || r.V != activity.SchemaVersion {
		t.Errorf("ids = span %q trace %q run %q pid %d v %d", r.SpanID, r.TraceID, r.Run, r.PID, r.V)
	}

	// On disk: the start line, then the record, sharing the span ID.
	data, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("journal file has %d lines, want start and record:\n%s", len(lines), data)
	}
	var start, end activity.Record
	if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &end); err != nil {
		t.Fatal(err)
	}
	if start.Event != activity.EventStart || start.Outcome != "" || start.SpanID != r.SpanID || string(start.Arguments) != `{"issue":"DEMO-42"}` {
		t.Errorf("start line = %s", lines[0])
	}
	if end.Event != "" || end.SpanID != r.SpanID {
		t.Errorf("record line = %s", lines[1])
	}
}

func TestUndeclaredToolIsRecordedAsUnknownAccess(t *testing.T) {
	_, calls := record(t)
	if _, err := CallTool(context.Background(), "never_declared", ok("x"), nil); err != nil {
		t.Fatal(err)
	}
	if r := one(t, calls()); r.Access != activity.AccessUnknown || r.Connection != "" {
		t.Errorf("access %q, connection %q", r.Access, r.Connection)
	}
}

func TestErrorResultIsRecordedWithSanitizedText(t *testing.T) {
	_, calls := record(t)
	handler := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("request failed: Get \"https://user:hunter2@api.example.com/v1/x?api_key=SECRETKEY&q=jane\": Authorization: Bearer abcdefghijklmnop rejected\nsecond line"), nil
	}
	if _, err := CallTool(context.Background(), "t_err", handler, nil); err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if r.Outcome != activity.OutcomeError {
		t.Fatalf("outcome = %q", r.Outcome)
	}
	// Below its first line a tool puts what the far side sent: that is a
	// result, and a record holds none.
	for _, leak := range []string{"hunter2", "SECRETKEY", "jane", "abcdefghijklmnop", "\n", "second line"} {
		if strings.Contains(r.Error, leak) {
			t.Errorf("error text leaks %q: %s", leak, r.Error)
		}
	}
	for _, want := range []string{"request failed", "api.example.com/v1/x", "api_key=REDACTED"} {
		if !strings.Contains(r.Error, want) {
			t.Errorf("error text lost %q: %s", want, r.Error)
		}
	}
}

func TestGoErrorAndPanicAreRecordedAsErrors(t *testing.T) {
	_, calls := record(t)
	entries, restore := logging.Capture()
	defer restore()

	failing := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, fmt.Errorf("upstream gone: %w", context.DeadlineExceeded)
	}
	if _, err := CallTool(context.Background(), "t_goerr", failing, nil); err == nil {
		t.Fatal("the error did not come back")
	}
	panicking := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("boom")
	}
	res, err := CallTool(context.Background(), "t_panic", panicking, nil)
	if err == nil || res != nil {
		t.Fatalf("a panic must come back as an error, got %v %+v", err, res)
	}
	if strings.Contains(err.Error(), "boom") {
		t.Errorf("the panic value went to the client: %v", err)
	}

	got := calls()
	if len(got) != 2 || got[0].Outcome != activity.OutcomeError || got[1].Outcome != activity.OutcomeError {
		t.Fatalf("records = %+v", got)
	}
	if !strings.Contains(got[0].Error, "upstream gone") {
		t.Errorf("error = %q", got[0].Error)
	}

	// The stack belongs in the log, tied to the call.
	var found bool
	for _, e := range entries() {
		if e.Message == "tool handler panicked" && e.Level == 8 /* error */ {
			stack, _ := e.Attr("stack")
			if e.SpanID == got[1].SpanID && strings.Contains(fmt.Sprint(stack), "telemetry_test.go") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("no error record with the stack of the panic and the span of the call: %+v", entries())
	}
}

func TestRefusalIsItsOwnOutcome(t *testing.T) {
	_, calls := record(t)
	guard := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return Refuse(ctx, RefusedReadOnly, "connection \"db\" is read-only: UPDATE users SET password='x'"), nil
	}
	res, err := CallTool(context.Background(), "db_execute", guard, nil)
	if err != nil || !res.IsError {
		t.Fatalf("a refusal is an error result for the agent, got %v %+v", err, res)
	}
	r := one(t, calls())
	if r.Outcome != activity.OutcomeRefused || r.Refusal != RefusedReadOnly || r.Error != "" {
		t.Fatalf("outcome %q refusal %q error %q", r.Outcome, r.Refusal, r.Error)
	}
	if !r.HasErrors() || r.UpstreamErrors != 0 {
		t.Errorf("HasErrors %v, upstream errors %d", r.HasErrors(), r.UpstreamErrors)
	}
	if len(r.Operations) != 1 || r.Operations[0].Kind != activity.KindRefusal || r.Operations[0].Name != RefusedReadOnly ||
		!strings.Contains(r.Operations[0].Detail, "read-only") {
		t.Errorf("operations = %+v", r.Operations)
	}
}

func TestSetAccessNarrowsTheCall(t *testing.T) {
	_, calls := record(t)
	DeclareTool("api_request", ToolInfo{Access: activity.AccessWrite})
	reading := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		SetAccess(ctx, activity.AccessRead)
		return mcp.NewToolResultText("ok"), nil
	}
	if _, err := CallTool(context.Background(), "api_request", reading, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := CallTool(context.Background(), "api_request", ok("ok"), nil); err != nil {
		t.Fatal(err)
	}
	got := calls()
	if got[0].Access != activity.AccessRead || got[1].Access != activity.AccessWrite {
		t.Errorf("access = %q, %q", got[0].Access, got[1].Access)
	}
}

func TestHTTPRequestsBecomeOperations(t *testing.T) {
	_, calls := record(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("traceparent") != "" {
			t.Errorf("a trace header went to a third-party API: %q", r.Header.Get("traceparent"))
		}
		if strings.HasPrefix(r.URL.Path, "/missing") {
			http.Error(w, "nope", http.StatusNotFound)
			return
		}
		io.WriteString(w, "0123456789")
	}))
	defer srv.Close()
	client := &http.Client{Transport: Transport(http.DefaultTransport)}

	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for _, path := range []string{"/items/7?fields=name&token=s3cret", "/missing"} {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		// The tool hands the 404 back as an ordinary result.
		return mcp.NewToolResultText("HTTP 404"), nil
	}
	if _, err := CallTool(context.Background(), "api_get", handler, nil); err != nil {
		t.Fatal(err)
	}

	r := one(t, calls())
	if r.Outcome != activity.OutcomeOK || r.UpstreamErrors != 1 || !r.HasErrors() {
		t.Fatalf("outcome %q, upstream errors %d", r.Outcome, r.UpstreamErrors)
	}
	if len(r.Operations) != 2 {
		t.Fatalf("operations = %+v", r.Operations)
	}
	first, second := r.Operations[0], r.Operations[1]
	if first.Kind != activity.KindHTTP || first.Name != "GET" || first.Status != 200 || first.Bytes != 10 {
		t.Errorf("first = %+v", first)
	}
	if !strings.HasSuffix(first.Detail, "/items/7?fields=REDACTED&token=REDACTED") || strings.Contains(first.Detail, "s3cret") {
		t.Errorf("url = %q", first.Detail)
	}
	if !strings.HasPrefix(first.Target, "127.0.0.1:") {
		t.Errorf("target = %q", first.Target)
	}
	if second.Status != 404 || !second.Failed() || second.Error != "" {
		t.Errorf("second = %+v", second)
	}
}

func TestRequestOutsideACallIsRecordedOnItsOwn(t *testing.T) {
	_, calls := record(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}

	resp, err := client.Get(srv.URL + "/bot123456:AAEsecretsecretsecretsecretsecret/sendMessage")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	r := one(t, calls())
	if r.Origin != activity.OriginMux || r.Tool != "" || r.Outcome != activity.OutcomeOK {
		t.Fatalf("record = %+v", r)
	}
	if len(r.Operations) != 1 || strings.Contains(r.Operations[0].Detail, "secret") || !strings.HasSuffix(r.Operations[0].Detail, "/REDACTED/sendMessage") {
		t.Errorf("operation = %+v", r.Operations)
	}
	// Tool calls are what a reader asks for unless told otherwise.
	store, _ := StartTest(t.TempDir())
	if got, _ := store.Query(activity.Filter{}, 10); len(got) != 0 {
		t.Errorf("an empty journal returned %d records", len(got))
	}
}

func TestTransportReportsAFailedRequest(t *testing.T) {
	_, calls := record(t)
	client := &http.Client{Transport: Transport(nil), Timeout: 2 * time.Second}
	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:1/x?key=topsecret", nil)
		_, err := client.Do(req)
		return mcp.NewToolResultError("request failed: " + err.Error()), nil
	}
	if _, err := CallTool(context.Background(), "t_dead", handler, nil); err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if len(r.Operations) != 1 || !r.Operations[0].Failed() || r.Operations[0].Error == "" {
		t.Fatalf("operations = %+v", r.Operations)
	}
	if strings.Contains(r.Operations[0].Error, "topsecret") || strings.Contains(r.Error, "topsecret") {
		t.Errorf("a query value reached the record: op %q, call %q", r.Operations[0].Error, r.Error)
	}
}

func TestDatabaseSSHMailAndFileOperations(t *testing.T) {
	_, calls := record(t)
	exit := 3
	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, db := StartDB(ctx, DBMariaDB, "shop", "db.internal", 3306, "UPDATE users SET mail = 'jane@example.com' WHERE id = 42 -- fix")
		db.RowsAffected(1)
		db.End(nil)

		_, sel := StartDB(ctx, DBPostgreSQL, "", "", 0, "  select 1")
		sel.RowsReturned(7)
		sel.End(errors.New("relation \"x\" does not exist"))

		RecordSSH(ctx, SSHRecord{Tool: "exec", User: "deploy", Host: "box.internal", Port: 22,
			Command: "mysql -uroot -phunter2 -e 'select 1'", Start: time.Now().Add(-time.Second), Duration: time.Second,
			ExitCode: &exit, Bytes: 120, StderrBytes: 9})
		RecordSSH(ctx, SSHRecord{Tool: "exec", User: "deploy", Host: "box.internal", Port: 22,
			Command: "rm -rf /", Start: time.Now(), Refused: RefusedPolicy})

		_, mail := StartMail(ctx, "imap", "mail.example.com", 993)
		mail.End(nil)

		FileWritten(ctx, "/tmp/out.bin", 2048)
		Truncated(ctx, "response body at 512 KB")
		Note(ctx, "fell back to scanning")
		return mcp.NewToolResultText("done"), nil
	}
	if _, err := CallTool(context.Background(), "t_ops", handler, nil); err != nil {
		t.Fatal(err)
	}

	r := one(t, calls())
	byKind := map[string][]activity.Operation{}
	for _, op := range r.Operations {
		byKind[op.Kind] = append(byKind[op.Kind], op)
	}

	db := byKind[activity.KindDB]
	if len(db) != 2 {
		t.Fatalf("db operations = %+v", db)
	}
	if db[0].Name != "UPDATE" || db[0].Target != "shop" || db[0].Rows == nil || *db[0].Rows != 1 ||
		db[0].Detail != "UPDATE users SET mail = ? WHERE id = ?" {
		t.Errorf("update = %+v", db[0])
	}
	if db[1].Name != "SELECT" || db[1].Error == "" || !db[1].Failed() {
		t.Errorf("select = %+v", db[1])
	}

	ssh := byKind[activity.KindSSH]
	if len(ssh) != 2 {
		t.Fatalf("ssh operations = %+v", ssh)
	}
	ran, refused := ssh[0], ssh[1]
	if ran.Refused != "" {
		ran, refused = refused, ran
	}
	if ran.Name != "exec" || ran.Target != "deploy@box.internal:22" || ran.ExitCode == nil || *ran.ExitCode != 3 ||
		ran.Bytes != 120 || ran.StderrBytes != 9 || ran.DurationMS < 900 {
		t.Errorf("ssh exec = %+v", ran)
	}
	if strings.Contains(ran.Detail, "hunter2") || !strings.Contains(ran.Detail, "select 1") {
		t.Errorf("command line = %q", ran.Detail)
	}
	if refused.Refused != RefusedPolicy || refused.Detail != "rm -rf /" || refused.Failed() {
		t.Errorf("refused ssh = %+v", refused)
	}

	if m := byKind[activity.KindMail]; len(m) != 1 || m[0].Name != "imap" || m[0].Target != "mail.example.com:993" {
		t.Errorf("mail = %+v", m)
	}
	if f := byKind[activity.KindFile]; len(f) != 1 || f[0].Target != "/tmp/out.bin" || f[0].Bytes != 2048 {
		t.Errorf("file = %+v", f)
	}
	notes := byKind[activity.KindNote]
	if len(notes) != 2 || notes[0].Detail != "cut: response body at 512 KB" || notes[1].Detail != "fell back to scanning" {
		t.Errorf("notes = %+v", notes)
	}
	if r.Result == nil || !r.Result.Truncated {
		t.Errorf("result = %+v", r.Result)
	}
	// One failed select and one non-zero exit: two operations went wrong.
	if r.UpstreamErrors != 2 {
		t.Errorf("upstream errors = %d, want 2", r.UpstreamErrors)
	}
}

func TestRequestsAreCappedAndWhatAnAuditNeedsIsNot(t *testing.T) {
	_, calls := record(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}
	const extra = 25
	handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 0; i < activity.MaxOperations+extra; i++ {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
		}
		// Past the cap, and still kept.
		RecordSSH(ctx, SSHRecord{Tool: "exec", Host: "h", Port: 22, Command: "uptime", Start: time.Now()})
		FileWritten(ctx, "/tmp/late", 1)
		return mcp.NewToolResultText("polled"), nil
	}
	if _, err := CallTool(context.Background(), "t_poll", handler, nil); err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	count := map[string]int{}
	for _, op := range r.Operations {
		count[op.Kind]++
	}
	if count[activity.KindHTTP] != activity.MaxOperations || r.OperationsDropped != extra {
		t.Errorf("kept %d requests and dropped %d, want %d and %d", count[activity.KindHTTP], r.OperationsDropped, activity.MaxOperations, extra)
	}
	if count[activity.KindSSH] != 1 || count[activity.KindFile] != 1 {
		t.Errorf("an operation an audit needs was dropped: %v", count)
	}
}

func TestClientTraceContextIsContinuedAndNeverSwitchesTheRecordOff(t *testing.T) {
	_, calls := record(t)
	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	for _, tc := range []struct {
		name   string
		meta   map[string]any
		header http.Header
	}{
		{"meta, sampled", map[string]any{"traceparent": "00-" + traceID + "-00f067aa0ba902b7-01"}, nil},
		// A client that marks its trace as unsampled does not get to
		// switch its record off.
		{"meta, unsampled", map[string]any{"traceparent": "00-" + traceID + "-00f067aa0ba902b7-00"}, nil},
		{"header", nil, http.Header{"Traceparent": {"00-" + traceID + "-00f067aa0ba902b7-01"}}},
	} {
		var req mcp.CallToolRequest
		req.Params.Name = "t_trace"
		req.Header = tc.header
		if tc.meta != nil {
			req.Params.Meta = &mcp.Meta{AdditionalFields: tc.meta}
		}
		if _, err := ToolMiddleware()(ok("x"))(context.Background(), req); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	got := calls()
	if len(got) != 3 {
		t.Fatalf("recorded %d calls, want 3", len(got))
	}
	seen := map[string]bool{}
	for _, r := range got {
		if r.TraceID != traceID || r.ParentSpanID != "00f067aa0ba902b7" {
			t.Errorf("trace %q parent %q", r.TraceID, r.ParentSpanID)
		}
		seen[r.SpanID] = true
	}
	if len(seen) != 3 {
		t.Errorf("calls of one trace must still have span IDs of their own: %v", seen)
	}
}

func TestClientIdentity(t *testing.T) {
	_, calls := record(t)
	var req mcp.CallToolRequest
	req.Params.Name = "t_client"
	req.Params.Meta = WithClientInfo(nil, "claude-code\x1b[31m", "2.1.0")
	if _, err := ToolMiddleware()(ok("x"))(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if r.Client == nil || r.Client.Name != "claude-code[31m" || r.Client.Version != "2.1.0" {
		t.Errorf("client = %+v", r.Client)
	}

	// A name that is already there is the client's own and stays.
	meta := WithClientInfo(WithClientInfo(nil, "real", "1"), "bridge", "2")
	if got := meta.AdditionalFields[clientInfoMetaKey].(map[string]any)["name"]; got != "real" {
		t.Errorf("WithClientInfo replaced the client's own name with %v", got)
	}

	// A session is recorded as a reference, never as its ID.
	if ref := sessionRef("mcp-session-0f1c2d3e"); ref == "" || strings.Contains(ref, "0f1c") || len(ref) != 12 {
		t.Errorf("session reference = %q", ref)
	}
}

func TestUnknownToolIsRecorded(t *testing.T) {
	_, calls := record(t)
	var req mcp.CallToolRequest
	req.Params.Name = "no_such_tool\nINJECTED"
	UnknownToolHook()(context.Background(), 1, mcp.MethodToolsCall, &req, fmt.Errorf("tool not found: %w", server.ErrToolNotFound))
	// Other errors and other methods are none of its business.
	UnknownToolHook()(context.Background(), 1, mcp.MethodToolsCall, &req, errors.New("something else"))
	UnknownToolHook()(context.Background(), 1, mcp.MethodToolsList, &req, server.ErrToolNotFound)

	r := one(t, calls())
	if r.Tool != "no_such_toolINJECTED" || r.Outcome != activity.OutcomeError || r.Error != "tool is not registered" {
		t.Errorf("record = %+v", r)
	}
}

func TestCallsStillRunningAtShutdownAreRecordedAsInterrupted(t *testing.T) {
	dir := t.TempDir()
	store, stop := StartTest(dir)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		CallTool(context.Background(), "t_hang", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(started)
			<-release
			return mcp.NewToolResultText("late"), nil
		}, map[string]any{"host": "box"})
	}()
	<-started

	running := store.Running()
	if len(running) != 1 || !running[0].Running || running[0].Tool != "t_hang" {
		t.Fatalf("running = %+v", running)
	}
	// Before the end there is a start line, and a reader of the file says
	// what it knows: the call began and has not ended.
	recs, _ := activity.QueryFile(filepath.Join(dir, activity.FileName), activity.Filter{}, 10)
	if len(recs) != 1 || recs[0].Outcome != activity.OutcomeUnfinished {
		t.Fatalf("file view of a running call = %+v", recs)
	}

	stop() // shutdown with the call in flight
	close(release)
	<-done

	recs, _ = activity.QueryFile(filepath.Join(dir, activity.FileName), activity.Filter{}, 10)
	if len(recs) != 1 || recs[0].Outcome != activity.OutcomeInterrupted || string(recs[0].Arguments) != `{"host":"box"}` {
		t.Fatalf("after shutdown = %+v", recs)
	}
}

func TestInjectMetaOnlyForAnExportedSpan(t *testing.T) {
	sc := func(flags trace.TraceFlags) context.Context {
		tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
		sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
		return trace.ContextWithSpanContext(context.Background(),
			trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags}))
	}
	if m := InjectMeta(context.Background(), nil); m != nil {
		t.Errorf("no span, yet meta = %+v", m)
	}
	if m := InjectMeta(sc(0), nil); m != nil {
		t.Errorf("a span that exists nowhere was handed upstream: %+v", m)
	}
	if m := InjectMeta(sc(trace.FlagsSampled), nil); m != nil {
		t.Errorf("trace context was handed upstream although no span is exported: %+v", m)
	}
	tracesExported.Store(true)
	defer tracesExported.Store(false)
	m := InjectMeta(sc(trace.FlagsSampled), nil)
	if m == nil || m.AdditionalFields["traceparent"] != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Errorf("meta = %+v", m)
	}
	if _, has := m.AdditionalFields["baggage"]; has {
		t.Error("baggage was propagated")
	}
}

// recorder is an exporter that keeps what it is given.
type recorder struct{ spans []sdktrace.ReadOnlySpan }

func (r *recorder) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	r.spans = append(r.spans, spans...)
	return nil
}
func (*recorder) Shutdown(context.Context) error { return nil }

func TestExportCarriesOnlyWhatIsOnTheList(t *testing.T) {
	for _, content := range []bool{false, true} {
		rec := &recorder{}
		tp := sdktrace.NewTracerProvider(
			sdktrace.WithSampler(journalSampler{export: true}),
			sdktrace.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(&exportFilter{next: rec, content: content})),
		)
		previous := current.Load()
		tr := tp.Tracer(scopeName)
		current.Store(&tr)

		handler := func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			RecordSSH(ctx, SSHRecord{Tool: "exec", Host: "h", Port: 22, Command: "cat MARKER-COMMAND", Start: time.Now()})
			FileWritten(ctx, "/home/MARKER-PATH", 1)
			return Refuse(ctx, RefusedPolicy, "MARKER-DETAIL is not allowed"), nil
		}
		CallTool(context.Background(), "t_export", handler, map[string]any{"id": "MARKER-ARGUMENT"})
		CallTool(context.Background(), "t_failing", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultError("MARKER-ERROR"), nil
		}, nil)
		current.Store(previous)
		tp.Shutdown(context.Background())

		if len(rec.spans) != 3 {
			t.Fatalf("exported %d spans, want two calls and one ssh operation", len(rec.spans))
		}
		var all strings.Builder
		for _, s := range rec.spans {
			for _, kv := range s.Attributes() {
				fmt.Fprintf(&all, "%s=%s\n", kv.Key, kv.Value.Emit())
				if !exported[kv.Key] && !(content && exportedContent[kv.Key]) {
					t.Errorf("content=%v: attribute %s is exported and on no list", content, kv.Key)
				}
			}
			for _, e := range s.Events() {
				for _, kv := range e.Attributes {
					fmt.Fprintf(&all, "%s=%s\n", kv.Key, kv.Value.Emit())
				}
			}
			all.WriteString(s.Status().Description + "\n")
			if strings.HasPrefix(s.Name(), "tools/call") && s.Status().Code != codes.Error {
				t.Errorf("status code was lost: %v", s.Status())
			}
		}
		for _, marker := range []string{"MARKER-COMMAND", "MARKER-PATH", "MARKER-DETAIL", "MARKER-ERROR", "MARKER-ARGUMENT"} {
			if got := strings.Contains(all.String(), marker); got != content {
				t.Errorf("content=%v: %s exported=%v\n%s", content, marker, got, all.String())
			}
		}
		// What says what happened goes either way.
		for _, want := range []string{"gen_ai.tool.name=t_export", "mux.outcome=refused", "mux.refusal.reason=policy", "server.address=h"} {
			if !strings.Contains(all.String(), want) {
				t.Errorf("content=%v: %s missing from the export\n%s", content, want, all.String())
			}
		}
	}
}

func TestUnsampledParentIsRecordedAndNotExported(t *testing.T) {
	s := journalSampler{export: true}
	parent := func(flags trace.TraceFlags) context.Context {
		tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
		sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
		return trace.ContextWithRemoteSpanContext(context.Background(),
			trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags, Remote: true}))
	}
	for _, tc := range []struct {
		name   string
		s      journalSampler
		ctx    context.Context
		expect sdktrace.SamplingDecision
	}{
		{"no parent, export on", s, context.Background(), sdktrace.RecordAndSample},
		{"sampled parent, export on", s, parent(trace.FlagsSampled), sdktrace.RecordAndSample},
		{"unsampled parent, export on", s, parent(0), sdktrace.RecordOnly},
		{"no parent, export off", journalSampler{}, context.Background(), sdktrace.RecordOnly},
	} {
		if got := tc.s.ShouldSample(sdktrace.SamplingParameters{ParentContext: tc.ctx}).Decision; got != tc.expect {
			t.Errorf("%s: decision %v, want %v", tc.name, got, tc.expect)
		}
	}
}

func TestResolveExport(t *testing.T) {
	clear := func(t *testing.T) {
		for _, name := range []string{EndpointEnv, "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
			"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_SDK_DISABLED"} {
			t.Setenv(name, "")
		}
	}
	off := false

	t.Run("nothing configured", func(t *testing.T) {
		clear(t)
		if e := resolveExport(ExportOptions{}); e.enabled || e.problem != "" {
			t.Errorf("%+v", e)
		}
	})
	t.Run("inherited OTEL variables alone do not switch export on", func(t *testing.T) {
		clear(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://agent-collector.example.com")
		if e := resolveExport(ExportOptions{}); e.enabled {
			t.Errorf("%+v", e)
		}
	})
	t.Run("endpoint in the configuration", func(t *testing.T) {
		clear(t)
		e := resolveExport(ExportOptions{Endpoint: "https://collector.example.com:4318/", Logs: &off})
		if !e.enabled || e.endpoint != "https://collector.example.com:4318" || !e.traces || e.logs {
			t.Errorf("%+v", e)
		}
		if e.describe() != "https://collector.example.com:4318" {
			t.Errorf("describe = %q", e.describe())
		}
	})
	t.Run("the environment wins over the configuration", func(t *testing.T) {
		clear(t)
		t.Setenv(EndpointEnv, "http://127.0.0.1:4318")
		if e := resolveExport(ExportOptions{Endpoint: "https://collector.example.com"}); e.endpoint != "http://127.0.0.1:4318" {
			t.Errorf("%+v", e)
		}
	})
	t.Run("env defers to the OTEL variables", func(t *testing.T) {
		clear(t)
		if e := resolveExport(ExportOptions{Endpoint: "env"}); e.enabled || e.problem == "" {
			t.Errorf("without OTEL_EXPORTER_OTLP_ENDPOINT: %+v", e)
		}
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://traces.example.com/v1/traces")
		if e := resolveExport(ExportOptions{Endpoint: "env"}); !e.enabled || !e.traces || e.logs || e.endpoint != "" {
			t.Errorf("traces endpoint only: %+v", e)
		}
	})
	t.Run("OTEL_SDK_DISABLED", func(t *testing.T) {
		clear(t)
		t.Setenv("OTEL_SDK_DISABLED", "true")
		if e := resolveExport(ExportOptions{Endpoint: "https://collector.example.com"}); e.enabled || e.problem == "" {
			t.Errorf("%+v", e)
		}
	})
	t.Run("grpc is refused with a reason", func(t *testing.T) {
		clear(t)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		if e := resolveExport(ExportOptions{Endpoint: "http://collector:4317"}); e.enabled || !strings.Contains(e.problem, "grpc") {
			t.Errorf("%+v", e)
		}
	})
	t.Run("not a URL", func(t *testing.T) {
		clear(t)
		if e := resolveExport(ExportOptions{Endpoint: "collector:4318"}); e.enabled || e.problem == "" {
			t.Errorf("%+v", e)
		}
	})
}

func TestParseHeaders(t *testing.T) {
	h, err := ParseHeaders("authorization=Bearer%20abc, x-tenant = office ,")
	if err != nil || h["authorization"] != "Bearer abc" || h["x-tenant"] != "office" || len(h) != 2 {
		t.Errorf("%v %v", h, err)
	}
	if _, err := ParseHeaders("no-equals-sign"); err == nil {
		t.Error("a header without a value was accepted")
	}
}

// logCapture is a log exporter that keeps what it is given.
type logCapture struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (c *logCapture) Export(_ context.Context, records []sdklog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range records {
		c.records = append(c.records, r.Clone())
	}
	return nil
}
func (c *logCapture) Shutdown(context.Context) error   { return nil }
func (c *logCapture) ForceFlush(context.Context) error { return nil }

// exportedLogRecords runs entries through a log sink and returns, per record
// that was exported, its body and its attributes.
func exportedLogRecords(t *testing.T, content bool, entries ...logging.Entry) []map[string]string {
	t.Helper()
	capture := &logCapture{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(capture)))
	sink := newLogSink(lp, content)
	for _, e := range entries {
		if e.Time.IsZero() {
			e.Time = time.Now()
		}
		sink.Write(e)
	}
	if err := lp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, r := range capture.records {
		m := map[string]string{"body": r.Body().AsString()}
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			m[string(kv.Key)] = kv.Value.Emit()
			return true
		})
		out = append(out, m)
	}
	return out
}

func TestLogSinkLeavesOutWhatMustNotBeExported(t *testing.T) {
	entries := []logging.Entry{
		{Level: slog.LevelInfo, Component: "vault", Message: "unlocked"},
		{Level: slog.LevelDebug, Component: "vault", Message: "detail"},
		// What the export itself has to say must not go through the export.
		{Level: slog.LevelError, Component: "telemetry", Message: "export failed"},
		// Written under a call the client marked as not sampled.
		{Level: slog.LevelInfo, Component: "activity", Message: "tool call", Unsampled: true},
		// A line of a library, through the standard logger.
		{Level: slog.LevelInfo, Component: "stdlib", Message: "http: TLS handshake error from 10.0.0.7"},
	}
	got := exportedLogRecords(t, false, entries...)
	if len(got) != 1 || got[0]["body"] != "unlocked" || got[0]["mux.component"] != "vault" {
		t.Errorf("without content: %v", got)
	}
	if got := exportedLogRecords(t, true, entries...); len(got) != 2 {
		t.Errorf("with content the library line goes too, and nothing else: %v", got)
	}
}

func TestLogSinkExportsContentOnlyWhenAskedTo(t *testing.T) {
	entry := logging.Entry{
		Level: slog.LevelWarn, Component: "ssh", Message: "exec refused",
		Attrs: []logging.Attr{
			{Key: "connection", Value: "box"},
			{Key: "command", Value: "cat /etc/shadow"},
			{Key: "err", Value: "401 for Bearer abcdefghijklmnop12"},
			{Key: "path", Value: "/home/jane/letter.txt"},
			{Key: "recipients", Value: []string{"jane@example.com"}},
			{Key: "count", Value: int64(3)},
			{Key: "unlocked", Value: true},
		},
	}
	got := exportedLogRecords(t, false, entry)
	if len(got) != 1 {
		t.Fatalf("%d records", len(got))
	}
	for _, key := range []string{"command", "err", "path", "recipients"} {
		if v, ok := got[0][key]; ok {
			t.Errorf("%s is exported without content: %q", key, v)
		}
	}
	if got[0]["connection"] != "box" || got[0]["count"] != "3" || got[0]["unlocked"] != "true" {
		t.Errorf("names and numbers are missing: %v", got[0])
	}

	got = exportedLogRecords(t, true, entry)
	if got[0]["command"] != "cat /etc/shadow" || got[0]["path"] != "/home/jane/letter.txt" {
		t.Errorf("with content: %v", got[0])
	}
	if strings.Contains(got[0]["err"], "abcdefghijklmnop12") {
		t.Errorf("a credential is exported even with content: %q", got[0]["err"])
	}
}

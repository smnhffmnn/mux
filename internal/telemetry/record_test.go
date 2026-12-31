package telemetry

import (
	"context"
	"errors"
	"fmt"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/journal"
	"github.com/smnhffmnn/mux/internal/redact"
)

// A call that is cut off by a shutdown has done what it has done. Its record
// says so.
func TestInterruptedCallKeepsWhatItDid(t *testing.T) {
	dir := t.TempDir()
	_, stop := StartTest(dir)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}

	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		CallTool(context.Background(), "t_work", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, op := StartDB(ctx, DBMariaDB, "shop", "db", 3306, "DELETE FROM orders WHERE id = 7")
			op.RowsAffected(1)
			op.End(nil)
			FileWritten(ctx, "/tmp/export.csv", 120)
			SetAccess(ctx, activity.AccessWrite)
			// A request that is under way when the process stops.
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			close(started)
			<-release
			return mcp.NewToolResultText("late"), nil
		}, nil)
	}()
	<-started
	stop()
	close(release)
	<-done

	recs, _ := activity.QueryFile(filepath.Join(dir, activity.FileName), activity.Filter{}, 10)
	if len(recs) != 1 || recs[0].Outcome != activity.OutcomeInterrupted {
		t.Fatalf("records = %+v", recs)
	}
	r := recs[0]
	kinds := map[string]activity.Operation{}
	for _, op := range r.Operations {
		kinds[op.Kind] = op
	}
	if kinds[activity.KindDB].Name != "DELETE" || kinds[activity.KindFile].Target != "/tmp/export.csv" {
		t.Errorf("the statement and the file are missing: %+v", r.Operations)
	}
	if !kinds[activity.KindHTTP].Unfinished {
		t.Errorf("the request under way is not marked unfinished: %+v", r.Operations)
	}
	if r.Access != activity.AccessWrite {
		t.Errorf("access = %q, want what the call had narrowed it to", r.Access)
	}
}

// What ends after the shutdown has been recorded and is not recorded again.
func TestNothingIsRecordedTwiceAfterShutdown(t *testing.T) {
	dir := t.TempDir()
	_, stop := StartTest(dir)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		CallTool(context.Background(), "t_late", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			close(started)
			<-release
			return mcp.NewToolResultText("late"), nil
		}, nil)
	}()
	<-started
	stop()
	close(release)
	<-done
	recs, _ := activity.QueryFile(filepath.Join(dir, activity.FileName), activity.Filter{Origin: "*"}, 10)
	if len(recs) != 1 {
		t.Errorf("%d records for one call: %+v", len(recs), recs)
	}
}

// A failure counts whether or not the operation that met it is kept.
func TestFailuresPastTheLimitAreCounted(t *testing.T) {
	_, calls := record(t)
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n > activity.MaxOperations {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}
	const failing = 10
	_, err := CallTool(context.Background(), "t_poll", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 0; i < activity.MaxOperations+failing; i++ {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			resp.Body.Close()
		}
		return mcp.NewToolResultText("done"), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if r.UpstreamErrors != failing || r.OperationsDropped != failing || !r.HasErrors() {
		t.Errorf("upstream_errors = %d, dropped = %d, has errors = %v; want %d, %d, true",
			r.UpstreamErrors, r.OperationsDropped, r.HasErrors(), failing, failing)
	}
}

// The first events of a call stay, however many follow, and the refusal is
// recorded whatever came before it.
func TestACallKeepsItsFirstEventsAndItsRefusal(t *testing.T) {
	_, calls := record(t)
	const files = maxCallEvents + 50
	_, err := CallTool(context.Background(), "t_many", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 0; i < files; i++ {
			FileWritten(ctx, fmt.Sprintf("/tmp/f%04d", i), 1)
		}
		return Refuse(ctx, RefusedPolicy, "enough"), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	var first string
	var kept, refusals int
	for _, op := range r.Operations {
		switch op.Kind {
		case activity.KindFile:
			if kept == 0 {
				first = op.Target
			}
			kept++
		case activity.KindRefusal:
			refusals++
		}
	}
	if first != "/tmp/f0000" || kept != activity.MaxAuditOperations || refusals != 1 {
		t.Errorf("first file %q, %d files, %d refusals; want /tmp/f0000, %d, 1", first, kept, refusals, activity.MaxAuditOperations)
	}
	if want := files - kept; r.OperationsDropped != want {
		t.Errorf("operations_dropped = %d, want %d", r.OperationsDropped, want)
	}
	if r.Outcome != activity.OutcomeRefused {
		t.Errorf("outcome = %q", r.Outcome)
	}
}

// A record that is too long for a line gives up its requests before its
// statements, and never all of what it did.
func TestAnOversizedRecordKeepsWhatAnAuditNeeds(t *testing.T) {
	_, calls := record(t)
	long := "SELECT " + strings.Repeat("some_column_with_a_long_name, ", 60) + "x FROM t"
	_, err := CallTool(context.Background(), "t_big", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 0; i < 180; i++ {
			_, op := StartDB(ctx, DBPostgreSQL, "shop", "db", 5432, long)
			op.End(nil)
		}
		Note(ctx, "a note that can go")
		FileWritten(ctx, "/tmp/result.csv", 9)
		return mcp.NewToolResultText("done"), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	count := map[string]int{}
	for _, op := range r.Operations {
		count[op.Kind]++
	}
	if count[activity.KindDB] != 180 || count[activity.KindFile] != 1 {
		t.Errorf("kept %v, want every statement and the file", count)
	}
	if count[activity.KindNote] != 0 || r.OperationsDropped != 1 {
		t.Errorf("the note should have gone first: %v, dropped %d", count, r.OperationsDropped)
	}
}

// What a call started and did not see the end of is in its record.
func TestAnOperationStillRunningWhenTheCallEndsIsRecorded(t *testing.T) {
	_, calls := record(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "body") }))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}
	var body io.Closer
	_, err := CallTool(context.Background(), "t_leak", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		req, _ := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodDelete, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		body = resp.Body // neither read nor closed
		return mcp.NewToolResultText("done"), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if len(r.Operations) != 1 || r.Operations[0].Name != "DELETE" || !r.Operations[0].Unfinished {
		t.Fatalf("operations = %+v", r.Operations)
	}
	if r.UpstreamErrors != 0 {
		t.Errorf("an operation that has not ended is counted as failed")
	}
	body.Close()
	// How it ended is a record of its own.
	if all := calls(); len(all) != 2 || all[1].Origin != activity.OriginMux {
		t.Errorf("after the request ended: %+v", all)
	}
}

// An upstream call made outside a tool call is something mux did, not a
// tool call of its own.
func TestAnUpstreamCallOutsideACallIsNotATool(t *testing.T) {
	_, calls := record(t)
	_, op := StartMCP(context.Background(), "upstream_tool", "https://mcp.example.com/mcp")
	op.End(errors.New("unreachable"))
	r := one(t, calls())
	if r.Tool != "" || r.Origin != activity.OriginMux || len(r.Operations) != 1 || r.Operations[0].Kind != activity.KindMCP {
		t.Errorf("record = %+v", r)
	}
}

func TestSessionOfAStdioProcessIsItsOwn(t *testing.T) {
	a, b := sessionRef("stdio"), sessionRef("stdio")
	if a == "" || a != b {
		t.Errorf("two calls of one process: %q and %q", a, b)
	}
	if plain := sessionRef("stdio-other"); a == plain {
		t.Error("the reference does not depend on the process")
	}
	// The constant ID alone would give this for every process there is.
	if a == "0708da13dbf9" {
		t.Error("every stdio process has the same session reference")
	}
}

// Setup is the provider the process runs with. Its limits and its shutdown
// are what the tests above rely on through StartTest; this runs the real one.
func TestSetupRecordsAndShutsDownWithoutACollector(t *testing.T) {
	t.Setenv(EndpointEnv, "")
	store, err := activity.Open(t.TempDir(), journal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	previous := current.Load()
	defer current.Store(previous)

	// An endpoint nobody listens on: the journal must not care.
	tel := Setup(context.Background(), Options{
		Store:   store,
		Version: "test",
		Export:  ExportOptions{Endpoint: "http://127.0.0.1:1"},
	})
	if tel.Export() == "" {
		t.Fatal("export was not started")
	}
	if _, err := CallTool(context.Background(), "t_setup", ok("fine"), nil); err != nil {
		t.Fatal(err)
	}
	recs, _ := store.Query(activity.Filter{}, 10)
	if len(recs) != 1 || recs[0].Outcome != activity.OutcomeOK {
		t.Fatalf("records = %+v", recs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	tel.Shutdown(ctx)
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("shutdown with an unreachable collector took %s", took)
	}
	if tracesExported.Load() {
		t.Error("trace context would still be handed upstream after the shutdown")
	}
}

// A tool does not call mux itself: the loopback listener serves the journal
// and the blob store to the owner of the machine, not to an agent.
func TestTransportRefusesMuxOwnListener(t *testing.T) {
	_, calls := record(t)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	var n int
	fmt.Sscan(port, &n)
	SetOwnPort(n)
	defer SetOwnPort(0)

	client := &http.Client{Transport: Transport(nil)}
	for _, host := range []string{"127.0.0.1", "localhost", "LOCALHOST.", "[::1]", "127.0.0.2", "0.0.0.0", "app.localhost"} {
		_, err := CallTool(context.Background(), "t_self", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+":"+port+"/activity", nil)
			if _, err := client.Do(req); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("read"), nil
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if hits != 0 {
		t.Errorf("%d requests reached mux's own listener", hits)
	}
	for _, r := range calls() {
		if r.Outcome != activity.OutcomeRefused || r.Refusal != RefusedPolicy {
			t.Errorf("outcome = %q, refusal = %q", r.Outcome, r.Refusal)
		}
	}

	// Another port on the same machine is somebody else's service.
	SetOwnPort(n + 1)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("a request to another local port was refused: %v", err)
	}
	resp.Body.Close()
	// And a redirect does not lead there either.
	SetOwnPort(n)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/log", http.StatusFound)
	}))
	defer redirect.Close()
	before := hits
	// The test server of the redirect listens on loopback as well, on its
	// own port.
	if _, err := client.Get(redirect.URL); err == nil || hits != before {
		t.Errorf("a redirect reached mux's own listener (err %v)", err)
	}
}

// "names" is the least a record holds: that something was done and to what,
// and nothing of what was said — not in an argument, not in an operation,
// not in an error.
func TestNamesModeKeepsNothingThatWasSaid(t *testing.T) {
	_, calls := record(t)
	if err := SetArgumentsMode(ArgumentsNames); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	client := &http.Client{Transport: Transport(nil)}

	const said = "CANARY"
	_, err := CallTool(context.Background(), "t_quiet", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		RecordSSH(ctx, SSHRecord{Tool: "exec", Host: "h", Port: 22, Command: "echo " + said, Start: time.Now(), Err: "failed: " + said})
		_, op := StartDB(ctx, DBMariaDB, "shop", "db", 3306, "SELECT "+said+" FROM t")
		op.End(errors.New("no such column " + said))
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/"+said, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
		Note(ctx, "note "+said)
		MarkRefused(ctx, RefusedPolicy, "refused: "+said)
		return mcp.NewToolResultError("it went wrong: " + said), nil
	}, map[string]any{"command": "echo " + said})
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	line, _ := activity.Encode(r)
	if strings.Contains(string(line), said) {
		t.Errorf("the record holds what was said: %s", line)
	}
	if string(r.Arguments) != `["command"]` || r.Outcome != activity.OutcomeRefused || r.UpstreamErrors == 0 || len(r.Operations) < 4 {
		t.Errorf("the record lost what was done: %s", line)
	}
}

// An error that mux builds from an argument must not carry the value of a
// secret one into the record — in any mode.
func TestTheValueOfASecretArgumentStaysOutOfTheErrorText(t *testing.T) {
	_, calls := record(t)
	const secret = "X-Api-Key CANARY-k3y-9f8a7b"
	_, err := CallTool(context.Background(), "t_headers", func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError(fmt.Sprintf("invalid header line %q: expected \"Name: Value\"", req.GetString("headers", ""))), nil
	}, map[string]any{"headers": "Accept: text/plain\n" + secret, "name": "api"})
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if strings.Contains(r.Error, "CANARY") || !strings.Contains(r.Error, "invalid header line") {
		t.Errorf("error = %q", r.Error)
	}
}

// The error of a database quotes the values of the statement. They are
// replaced in the error of the call and in the error of the statement.
func TestDatabaseErrorsLoseWhatTheyQuote(t *testing.T) {
	_, calls := record(t)
	DeclareTool("shop_execute", ToolInfo{Connection: "shop", Type: "mariadb", Access: activity.AccessWrite})
	const message = "Error 1062: Duplicate entry 'O'Brien jane@example.com' for key 'users.email'"
	_, err := CallTool(context.Background(), "shop_execute", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, op := StartDB(ctx, DBMariaDB, "shop", "db", 3306, "INSERT INTO users VALUES ('x')")
		op.End(errors.New(message))
		return mcp.NewToolResultError("execute error: " + message), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := one(t, calls())
	if strings.Contains(r.Error, "jane") || strings.Contains(r.Operations[0].Error, "jane") {
		t.Errorf("call error %q, statement error %q", r.Error, r.Operations[0].Error)
	}
	if !strings.Contains(r.Error, "Duplicate entry") || !strings.Contains(r.Operations[0].Error, "Duplicate entry") {
		t.Errorf("the errors lost what went wrong: %q, %q", r.Error, r.Operations[0].Error)
	}
}

// The body of an HTTP error that a tool puts behind its message is not kept.
func TestTheBodyBehindAnErrorMessageIsNotKept(t *testing.T) {
	_, calls := record(t)
	_, err := CallTool(context.Background(), "t_api", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError(`Search API error (HTTP 400): {"error":"bad request","q":"customer Jane Doe, diagnosis F32.1"}`), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := one(t, calls()); r.Error != "Search API error (HTTP 400)" {
		t.Errorf("error = %q", r.Error)
	}
}

// Of the trace context a client sends, mux takes the IDs and the sampling
// flag. Its tracestate is on no span and on no link.
func TestTheClientsTracestateIsNotTakenOver(t *testing.T) {
	var req mcp.CallToolRequest
	req.Header = http.Header{
		"Traceparent": {"00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"},
		"Tracestate":  {"vendor=HEADER-CANARY"},
	}
	req.Params.Meta = &mcp.Meta{AdditionalFields: map[string]any{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"tracestate":  "vendor=META-CANARY",
	}}
	ctx, links := remoteParent(context.Background(), req)
	parent := trace.SpanContextFromContext(ctx)
	if !parent.IsValid() || !parent.IsSampled() || parent.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("parent = %+v", parent)
	}
	if parent.TraceState().Len() != 0 {
		t.Errorf("the parent carries the client's tracestate: %s", parent.TraceState().String())
	}
	if len(links) != 1 || links[0].SpanContext.TraceState().Len() != 0 || links[0].SpanContext.TraceID().String() != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("links = %+v", links)
	}
}

// The listener's own check lets a request through whose Host is a loopback
// address in any of these forms. The transport refuses each of them first.
func TestEveryFormOfLoopbackTheListenerAcceptsIsRefused(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "127.0.0.2", "localhost", "LocalHost.", "::1", "[::1]", "0.0.0.0", "::",
		"::ffff:127.0.0.1", "[::ffff:127.0.0.1]", "::ffff:127.0.0.1%lo0", "::1%lo0", "::1%en0",
	} {
		if !loopback(host) {
			t.Errorf("%q is not taken for loopback", host)
		}
	}
	for _, host := range []string{"example.com", "10.0.0.1", "192.168.1.1", "localhost.example.com", "127.0.0.1.nip.io", ""} {
		if loopback(host) {
			t.Errorf("%q is taken for loopback", host)
		}
	}
}

// With an endpoint of its own mux sends headers of its own, or none: the
// headers in the environment of a stdio instance are the credential of the
// agent's telemetry.
func TestInheritedHeadersDoNotGoToMuxOwnCollector(t *testing.T) {
	if h, set := (export{endpoint: "https://collector.example"}).exportHeaders(); !set || h == nil || len(h) != 0 {
		t.Errorf("explicit endpoint, no secret: %v, %v — want an empty set of headers, handed over", h, set)
	}
	if h, set := (export{endpoint: "https://collector.example", headers: map[string]string{"x": "y"}}).exportHeaders(); !set || h["x"] != "y" {
		t.Errorf("explicit endpoint with a secret: %v, %v", h, set)
	}
	if _, set := (export{}).exportHeaders(); set {
		t.Error("endpoint from the environment: its headers were overridden without a secret")
	}
	// The headers are a credential. An error about them quotes none of it.
	if _, err := ParseHeaders("authorization=Bearer abc, CANARYWITHOUTEQUALS"); err == nil || strings.Contains(err.Error(), "CANARY") {
		t.Errorf("error = %v", err)
	}
}

// A call to a tool mux does not have: the journal says which, the export
// does not carry the client's text under the name of a tool.
func TestTheNameOfAnUnregisteredToolIsNotExportedAsATool(t *testing.T) {
	store, stop := StartTest(t.TempDir())
	defer stop()
	var req mcp.CallToolRequest
	req.Params.Name = "CANARY sent by the agent"
	UnknownToolHook()(context.Background(), nil, mcp.MethodToolsCall, &req, server.ErrToolNotFound)
	recs, _ := store.Query(activity.Filter{}, 1)
	if len(recs) != 1 || recs[0].Tool != "CANARY sent by the agent" {
		t.Fatalf("journal = %+v", recs)
	}
	if exported[attrToolRequested] || exportedContent[attrToolRequested] {
		t.Error("the requested name is on a list of what is exported")
	}
}

// The word that asks for a blob is read as the tools read it; and a call
// that wrote a file on this machine is a write, whoever chose the path.
func TestBlobSpellingsAndFilesWrittenWithoutAPath(t *testing.T) {
	info := ToolInfo{FileArguments: []string{"output_file"}}
	for value, want := range map[string]bool{
		"blob": false, " blob": false, "BLOB ": false, "": false, "  ": false,
		"/tmp/out.bin": true, "blobs": true,
	} {
		if got := info.writesFile(map[string]any{"output_file": value}); got != want {
			t.Errorf("writesFile(%q) = %v, want %v", value, got, want)
		}
	}

	_, calls := record(t)
	DeclareTool("voice_get", ToolInfo{Connection: "voice", Type: "elevenlabs", Access: activity.AccessRead})
	_, err := CallTool(context.Background(), "voice_get", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		FileWritten(ctx, "/home/u/.config/mux/output/voice-1.mp3", 1234)
		return mcp.NewToolResultText("saved"), nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := one(t, calls()); r.Access != activity.AccessWrite {
		t.Errorf("access = %q for a call that wrote a file", r.Access)
	}
}

// A call that was open while the machine slept ended when it ended, not
// when the clock that stood still says.
func TestTheEndOfACallIsReadFromTheWallClock(t *testing.T) {
	start := time.Date(2026, 1, 2, 22, 0, 0, 0, time.UTC)
	bySDK := start.Add(3 * time.Second) // awake for three seconds of the night
	now := start.Add(9 * time.Hour)
	if got := wallEnd(bySDK, now); !got.Equal(now) {
		t.Errorf("end = %v, want %v", got, now)
	}
	if d := elapsed(start, wallEnd(bySDK, now)); d != (9 * time.Hour).Milliseconds() {
		t.Errorf("duration = %d ms", d)
	}
	// Without a sleep the SDK's end stands, and so does an end that was
	// given: the wall clock set back does not move it.
	if got := wallEnd(bySDK, bySDK.Add(40*time.Millisecond)); !got.Equal(bySDK) {
		t.Errorf("end = %v, want the span's own", got)
	}
	if got := wallEnd(bySDK, bySDK.Add(-time.Minute)); !got.Equal(bySDK) {
		t.Errorf("end = %v, want the span's own", got)
	}
}

// The value of a secret argument stays out of every text recorded with the
// call, wherever in the arguments it stood and however the text quotes it.
func TestSecretValuesStayOutOfEveryTextOfTheCall(t *testing.T) {
	_, calls := record(t)
	args := map[string]any{
		"connection": map[string]any{"password": "nested-S3CRET"},
		"vars":       []any{map[string]any{"name": "DB_PASSWORD", "value": "paired-S3CRET"}},
		"env":        map[string]any{"FOO_TOKEN": "environment-S3CRET", "DIR": "/srv/app"},
		"passcode":   float64(48392011),
		"token":      `quo"ted-S3CRET`,
		// One value inside another: whichever the walk meets first, the
		// longer one goes whole.
		"password": "over-S3CRET",
		"token2":   "over-S3CRET-and-a-tail",
		"command":  "login nested-S3CRET",
		"headers":  map[string]any{"Accept": "application/json", "X-Api-Key": "header-S3CRET"},
		// Where the summary does not look: inside content, behind the
		// eighth entry, below the third level.
		"body": map[string]any{"login": map[string]any{"password": "content-S3CRET"}},
		"wide": map[string]any{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6, "g": 7, "h": 8, "i": 9, "zz_token": "ninth-S3CRET"},
		"deep": map[string]any{"l1": map[string]any{"l2": map[string]any{"l3": map[string]any{"l4": map[string]any{"secret": "depth-S3CRET"}}}}},
		"list": []any{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, map[string]any{"api_key": "item-S3CRET"}},
	}
	texts := []string{
		"bad nested-S3CRET", "bad paired-S3CRET", "bad environment-S3CRET", "bad 48392011",
		fmt.Sprintf("bad %q", `quo"ted-S3CRET`), "bad over-S3CRET-and-a-tail", "bad header-S3CRET",
		"bad content-S3CRET", "bad ninth-S3CRET", "bad depth-S3CRET", "bad item-S3CRET",
	}
	for i := 0; i < 5; i++ { // the order of a map must not matter
		_, err := CallTool(context.Background(), "t_secrets", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			for _, text := range texts {
				_, op := StartMail(ctx, "smtp", "mail.example", 587)
				op.End(errors.New(text))
				Note(ctx, text)
			}
			RecordSSH(ctx, SSHRecord{Tool: "exec", Host: "h", Port: 22, Command: "echo nested-S3CRET", Start: time.Now(), Err: "bad paired-S3CRET"})
			MarkRefused(ctx, RefusedPolicy, "refused: environment-S3CRET")
			return mcp.NewToolResultError(strings.Join(texts, "; ")), nil
		}, args)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range calls() {
		line, _ := activity.Encode(r)
		// Neither the values nor the word that stood for them.
		for _, secret := range []string{"S3CRET", "48392011", "-and-a-tail", secretToken, strings.ToUpper(secretToken), secretToken[:6]} {
			if strings.Contains(string(line), secret) {
				t.Fatalf("the record holds %q: %s", secret, line)
			}
		}
	}

	// The longer of two values that begin alike is replaced whole whatever
	// the order they were met in.
	_, secrets := summarizeArguments(map[string]any{"password": "over-S3CRET", "token": "over-S3CRET-and-a-tail"}, ToolInfo{})
	if len(secrets) < 2 || secrets[0] != "over-S3CRET-and-a-tail" {
		t.Errorf("secrets = %q, want the longest first", secrets)
	}
	// The value of a variable that is no credential is not one: a command
	// that names the directory stays readable.
	_, secrets = summarizeArguments(map[string]any{"env": map[string]any{"DIR": "/srv/app", "NODE_ENV": "production"}}, ToolInfo{})
	if len(secrets) != 0 {
		t.Errorf("secrets = %q for variables that are none", secrets)
	}
	// As a URL writes it.
	_, secrets = summarizeArguments(map[string]any{"password": "a b/S3CRET"}, ToolInfo{})
	if got := withoutSecrets("GET /login?p=a+b%2FS3CRET failed", secrets); strings.Contains(got, "S3CRET") {
		t.Errorf("the URL form stays: %q (secrets %q)", got, secrets)
	}

	// What is not a secret is not taken for one: a header that names a type.
	_, calls = record(t)
	CallTool(context.Background(), "t_headers", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("unsupported type application/json"), nil
	}, map[string]any{"headers": map[string]any{"Accept": "application/json"}})
	if r := one(t, calls()); r.Error != "unsupported type application/json" {
		t.Errorf("error = %q", r.Error)
	}
}

// Whatever the resolver of this machine reads as the loopback address does
// not reach mux's own port: the request is refused, or it does not connect.
func TestOtherSpellingsOfLoopbackDoNotReachTheOwnPort(t *testing.T) {
	record(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	var n int
	fmt.Sscan(port, &n)
	SetOwnPort(n)
	defer SetOwnPort(0)

	client := &http.Client{Transport: Transport(nil), Timeout: 5 * time.Second}
	for _, host := range []string{"127.1", "2130706433", "0x7f000001", "0", "127.000.000.001", "１２７.0.0.1"} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+host+":"+port+"/mcp", nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
		if hits.Load() != 0 {
			t.Fatalf("a request to %q reached the listener", host)
		}
	}
	// Another port on the same machine is none of mux's business.
	SetOwnPort(n + 1)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	if resp, err := client.Do(req); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d on another port", hits.Load())
	}
}

// The journal and the export say the same about a call that wrote a file.
func TestTheExportCallsAWriteAWrite(t *testing.T) {
	rec := &recorder{}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(journalSampler{export: true}),
		sdktrace.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(&exportFilter{next: rec})),
	)
	previous := current.Load()
	tr := tp.Tracer(scopeName)
	current.Store(&tr)
	DeclareTool("voice_fetch", ToolInfo{Connection: "voice", Type: "elevenlabs", Access: activity.AccessRead})
	CallTool(context.Background(), "voice_fetch", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		FileWritten(ctx, "/home/u/out.mp3", 10)
		return mcp.NewToolResultText("saved"), nil
	}, nil)
	current.Store(previous)
	tp.Shutdown(context.Background())
	if len(rec.spans) != 1 {
		t.Fatalf("exported %d spans", len(rec.spans))
	}
	for _, kv := range rec.spans[0].Attributes() {
		if kv.Key == attrAccess && kv.Value.AsString() != activity.AccessWrite {
			t.Errorf("exported access = %q", kv.Value.AsString())
		}
		if kv.Key == attrEndGiven {
			t.Error("the mark of a given end is exported")
		}
	}
}

// A call that narrowed itself to a read and then wrote a file is a write.
func TestAFileWrittenAfterNarrowingToReadIsAWrite(t *testing.T) {
	_, calls := record(t)
	DeclareTool("box_exec", ToolInfo{Connection: "box", Type: "ssh", Access: activity.AccessWrite})
	CallTool(context.Background(), "box_exec", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		SetAccess(ctx, activity.AccessRead)
		FileWritten(ctx, "/home/u/out.txt", 10)
		return mcp.NewToolResultText("ok"), nil
	}, nil)
	if r := one(t, calls()); r.Access != activity.AccessWrite {
		t.Errorf("access = %q", r.Access)
	}
}

// The value of a secret argument is replaced in the URL of a request, in
// the error of an operation however it is ended, and in the other arguments
// of the same call — there before the patterns run, so that no half of it
// is left.
func TestSecretValuesStayOutOfRequestsOperationsAndOtherArguments(t *testing.T) {
	_, calls := record(t)
	client := &http.Client{Transport: Transport(nil), Timeout: 5 * time.Second}
	CallTool(context.Background(), "t_request", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Port 1 on loopback: nothing listens there.
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/v1/request-S3CRET/items", nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
		_, op := StartMail(ctx, "smtp", "mail.example", 587)
		op.Fail("rejected", "550 no such user request-S3CRET")
		_, op = StartDB(ctx, DBMariaDB, "shop", "db", 3306, "SELECT 1")
		op.End(errors.New("unknown column hunter;2S3CRETxyz"))
		return mcp.NewToolResultText("tried"), nil
	}, map[string]any{
		"token":    "request-S3CRET",
		"password": "hunter;2S3CRETxyz",
		"command":  "mysql -phunter;2S3CRETxyz shop",
		"args":     []any{"login", "request-S3CRET"},
		"body":     `{"auth":{"password":"document-S3CRET"}}`,
		"title":    "see document-S3CRET",
		"url":      "https://x-access-token:request-S3CRET@git.example/acme/app.git",
		"env_line": "DB_PASS=request-S3CRET-and-more ./x",
		"form":     "user=jane&api_key=form-S3CRET",
		"lines":    "\n{\"a\":1}\n{\"auth\":{\"token\":\"lines-S3CRET\"}}\n",
		"subject":  "about form-S3CRET and lines-S3CRET",
	})
	r := one(t, calls())
	line, _ := activity.Encode(r)
	if strings.Contains(string(line), "S3CRET") || len(r.Operations) != 3 {
		t.Errorf("record = %s", line)
	}
	// What stands around the value stays: the URL without its credential,
	// the name in front of the pair.
	for _, kept := range []string{"https://git.example/acme/app.git", "DB_PASS=" + redact.Mark + " ./x", "see " + redact.Mark} {
		if !strings.Contains(string(r.Arguments), kept) {
			t.Errorf("arguments lost %q: %s", kept, r.Arguments)
		}
	}
	for _, op := range r.Operations {
		if op.Kind != activity.KindHTTP && op.Error == "" {
			t.Errorf("operation %s lost its error", op.Kind)
		}
	}
	for tool, want := range map[string]bool{"p_logs": true, "p_migrations_apply": true, "p_sql_query": true, "p_functions_list": false} {
		if isDatabase("supabase", tool) != want {
			t.Errorf("isDatabase(supabase, %s) = %v", tool, !want)
		}
	}
	// A text that is recorded as its size is recorded with its own size.
	got, _ := summarizeArguments(map[string]any{"password": "secret-value", "text": strings.Repeat("secret-value ", 30)}, ToolInfo{})
	if !strings.Contains(got, "(390 characters)") {
		t.Errorf("summary = %s", got)
	}
	// A statement is read as it was written: a value that ends in a quote
	// does not turn its literals inside out.
	got, _ = summarizeArguments(map[string]any{"password": "secret1'", "query": "INSERT INTO t VALUES ('secret1''', 'John Doe')"}, ToolInfo{Type: "mariadb"})
	if strings.Contains(got, "John") || strings.Contains(got, "secret1") || !strings.Contains(got, "VALUES (?, ?)") {
		t.Errorf("summary = %s", got)
	}
}

// An operation recorded after the fact keeps the end it was given, however
// late the record is made; "names" keeps no text of a cut either.
func TestAGivenEndIsKeptAndACutSaysNothingInNamesMode(t *testing.T) {
	_, calls := record(t)
	CallTool(context.Background(), "t_late", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		RecordSSH(ctx, SSHRecord{Tool: "exec", Host: "h", Port: 22, Command: "true", Start: time.Now().Add(-10 * time.Second), Duration: time.Second})
		return mcp.NewToolResultText("ok"), nil
	}, nil)
	if op := one(t, calls()).Operations[0]; op.DurationMS != 1000 {
		t.Errorf("duration = %d ms, want the 1000 it was given", op.DurationMS)
	}

	_, calls = record(t)
	if err := SetArgumentsMode(ArgumentsNames); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	CallTool(context.Background(), "t_cut", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		Truncated(ctx, "said text at 1 KB")
		return mcp.NewToolResultText("ok"), nil
	}, nil)
	r := one(t, calls())
	if line, _ := activity.Encode(r); strings.Contains(string(line), "said text") || r.Result == nil || !r.Result.Truncated {
		t.Errorf("record = %s", line)
	}
}

// An error that is nothing but what the far side sent is not kept, and the
// record says so instead of saying nothing.
func TestAnErrorThatIsABodyIsNamedNotKept(t *testing.T) {
	_, calls := record(t)
	CallTool(context.Background(), "t_body", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError(`{"error":"customer Jane Doe, diagnosis F32.1"}`), nil
	}, nil)
	if r := one(t, calls()); strings.Contains(r.Error, "Jane") || !strings.Contains(r.Error, "no message") {
		t.Errorf("error = %q", r.Error)
	}
}

// A path with a query is no form, whatever words its segments are, and the
// word that stands for a known value does not reach a record — not through
// a URL that lower-cases it, not at the end of a text that was cut.
func TestAPathIsNoFormAndTheStandInStaysInside(t *testing.T) {
	_, secrets := summarizeArguments(map[string]any{
		"path":  "/v1/deployments/production/secrets?env=production",
		"query": "/rest/issues?key=PROJ-1234",
		"title": "about PROJ-1234 in production",
	}, ToolInfo{})
	if len(secrets) != 0 {
		t.Errorf("secrets = %q for paths with a query", secrets)
	}
	_, secrets = summarizeArguments(map[string]any{"body": "user=jane&password=form-S3CRET"}, ToolInfo{})
	if len(secrets) == 0 || secrets[0] != "form-S3CRET" {
		t.Errorf("secrets of a form body = %q", secrets)
	}

	if got := errorText("cannot connect to postgres://db/app", false, []string{"postgres"}); strings.Contains(strings.ToLower(got), secretToken[:6]) {
		t.Errorf("error = %q", got)
	}
	long := strings.Repeat("x", maxErrorText-8) + " S3CRETvalue and more"
	if got := errorText(long, false, []string{"S3CRETvalue"}); strings.Contains(got, secretToken[:4]) || strings.Contains(got, "S3CRET") {
		t.Errorf("a cut error ends in %q", got[len(got)-24:])
	}

	// With the walk used up by a long list, a password under its own name
	// is still remembered.
	many := make([]any, maxSecretNodes+1)
	for i := range many {
		many[i] = i
	}
	for i := 0; i < 20; i++ {
		_, secrets = summarizeArguments(map[string]any{"a": many, "b": many, "password": "top-S3CRET", "z": many}, ToolInfo{})
		if len(secrets) == 0 {
			t.Fatal("the password beside a long list was not remembered")
		}
	}
}

// A secret argument whose value is the name of a credential — the name of
// the secret to read — or the kind of authentication is not taken out of
// the other texts of the call: the patterns need the name to find the
// value behind it.
func TestANameGivenAsASecretValueDoesNotHideTheValueBehindIt(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"a list of secret names": {"secrets": []any{"DB_PASSWORD"}, "command": "DB_PASSWORD=hunter2S3 ./deploy.sh"},
		"the name of a secret":   {"secret_name": "DB_PASSWORD", "command": "DB_PASSWORD=hunter2S3 ./deploy.sh"},
		"the kind of auth":       {"auth": "password", "command": "psql \"host=db password=hunter2S3\""},
		"a program as password":  {"password": "docker", "command": "docker login -u x -p hunter2S3"},
	} {
		got, _ := summarizeArguments(args, ToolInfo{})
		if strings.Contains(got, "hunter2S3") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// A password that holds the word for one is a password.
	for _, value := range []string{"MyPassword2024", "supersecret", "mysqlroot", "secret_" + strings.Repeat("aB3", 14), "pi_3Abc_secret_9xYz"} {
		_, secrets := summarizeArguments(map[string]any{"password": value}, ToolInfo{})
		if len(secrets) == 0 || secrets[0] != value {
			t.Errorf("the password %q is not remembered: %q", value, secrets)
		}
	}
	// The fields of a form, whatever stands in their values and however
	// their names are written; and the query of a URL.
	for _, body := range []string{
		"redirect_uri=https://app.example/cb&client_secret=form-S3CRET",
		"client_secret=form-S3CRET&grant_type=client_credentials&scope=a/b",
		"user%5Bpassword%5D=form-S3CRET",
		"https://app.example/cb?state=1&access_token=form-S3CRET",
	} {
		_, secrets := summarizeArguments(map[string]any{"body": body}, ToolInfo{})
		if len(secrets) == 0 || secrets[0] != "form-S3CRET" {
			t.Errorf("secrets of %q = %q", body, secrets)
		}
	}
	// The word that stands for a known value passes for a credential
	// where a pattern asks for one, and for nothing with a case of its own.
	if secretToken != strings.ToLower(secretToken) || len(secretToken) < 20 {
		t.Errorf("the stand-in %q is not lower case or too short", secretToken)
	}
	if got := errorText("rejected: Bearer known-S3CRETab", false, []string{"known-S3CRET"}); strings.Contains(got, "ab") {
		t.Errorf("error = %q", got)
	}
	// Variables given as a list are read like those given as an object.
	_, secrets := summarizeArguments(map[string]any{"env": []any{"API_TOKEN=list-S3CRET", "DIR=/srv/app"}}, ToolInfo{})
	if len(secrets) != 1 || secrets[0] != "list-S3CRET" {
		t.Errorf("secrets of a list of variables = %q", secrets)
	}
}

// A name given as the value of a secret argument is left where it stands
// as a name, whatever its form, and replaced where it stands as a value.
func TestANameIsKeptWhereItStandsAsAName(t *testing.T) {
	for name, command := range map[string]string{
		"PGPASSWORD":                 "PGPASSWORD=hunter2S3 psql -h db",
		"PASSWORD":                   "PASSWORD=hunter2S3 ./run.sh",
		"db_password":                "db_password=hunter2S3 ./run.sh",
		"dbPassword":                 "java -DdbPassword=hunter2S3 -jar app.jar",
		"stripe_secret_key":          "stripe_secret_key=hunter2S3 ./run.sh",
		"db-password":                "deploy --db-password hunter2S3",
		"X-Api-Key":                  `curl -H "X-Api-Key: hunter2S3" https://h`,
		"spring.datasource.password": "java -jar app.jar --spring.datasource.password=hunter2S3",
	} {
		got, _ := summarizeArguments(map[string]any{"secret_name": name, "command": command}, ToolInfo{})
		if strings.Contains(got, "hunter2S3") {
			t.Errorf("%s: %s", name, got)
		}
	}
	// A password that holds the word for one is replaced where it is a
	// value — also in front of a colon, where a name could stand.
	for _, text := range []string{"invalid credential MyPassword2024", "login failed for MyPassword2024: denied", "https://app:MyPassword2024@db.example/shop"} {
		if got := errorText(text, false, []string{"MyPassword2024"}); strings.Contains(got, "MyPassword2024") {
			t.Errorf("error = %q", got)
		}
	}
	// A form whose value holds a "?" is a form.
	_, secrets := summarizeArguments(map[string]any{"body": "client_secret=form-S3CRET&redirect_uri=https://h/cb?x=1"}, ToolInfo{})
	if len(secrets) == 0 || secrets[0] != "form-S3CRET" {
		t.Errorf("secrets = %q", secrets)
	}
}

// A value of a secret argument that could be the name of a credential is
// left for the patterns to go by and goes afterwards, wherever it stands:
// neither the value behind a name nor a password that reads like a name
// stays in the record.
func TestAValueThatCouldBeANameGoesAfterThePatterns(t *testing.T) {
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	// A name: what stands behind it goes, in every way a name is written.
	for name, commands := range map[string][]string{
		"db_password": {
			`echo "db_password: hunter2S3" > c.yml`, "db_password = hunter2S3", `os.environ["db_password"]="hunter2S3"`,
			"db_password=hunter2S3 ./run.sh", `{"db_password":"hunter2S3"}`, "deploy --db_password hunter2S3",
		},
		"X-Api-Key":  {`curl -H "X-Api-Key:hunter2S3" https://h`, `curl -H "X-Api-Key: hunter2S3" https://h`},
		"PGPASSWORD": {"PGPASSWORD=hunter2S3 psql -h db", "export PGPASSWORD='hunter2S3'", "PGPASSWORD_OLD=hunter2S3 ./run.sh"},
	} {
		for _, command := range commands {
			for _, mode := range []string{ArgumentsSummary, ArgumentsFull} {
				SetArgumentsMode(mode)
				got, _ := summarizeArguments(map[string]any{"secret_name": name, "command": command}, ToolInfo{})
				if strings.Contains(got, "hunter2S3") {
					t.Errorf("%s, %s: %s", name, mode, got)
				}
			}
		}
	}
	// A password: it goes wherever it stands, also where a name could.
	for _, secret := range []string{"MyPassword2024", "secret_" + strings.Repeat("aB3", 14), "pi_3Abc_secret_9xYz", "ADMIN_PASS_2024"} {
		for _, text := range []string{
			"invalid credential " + secret,
			`invalid credential "` + secret + `": denied`,
			`Get "https://h.example/v1/` + secret + `": dial tcp: connection refused`,
			"login failed for " + secret + ": denied",
			secret + "=1 is not a valid setting",
			"unknown flag --" + secret,
			"https://app:" + secret + "@db.example/shop",
		} {
			if got := errorText(text, false, []string{secret}); strings.Contains(got, secret) {
				t.Errorf("error = %q", got)
			}
		}
		// Cut in the middle at the end of what is kept.
		long := strings.Repeat("x", maxErrorText-len(secret)/2-1) + " " + secret + " and more"
		if got := errorText(long, false, []string{secret}); strings.Contains(got, secret[:6]) {
			t.Errorf("a cut value stays: %q", got[len(got)-40:])
		}
	}
	// A token that comes back in the fragment of a URL.
	_, secrets := summarizeArguments(map[string]any{"url": "https://app.example/cb#access_token=frag-S3CRET&state=1"}, ToolInfo{})
	if len(secrets) == 0 || secrets[0] != "frag-S3CRET" {
		t.Errorf("secrets of a fragment = %q", secrets)
	}
}

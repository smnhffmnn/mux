package tools

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"github.com/go-sql-driver/mysql"
	"math"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// The query tool is announced as reading. A statement that begins like a
// read and is none must not get through it.
func TestQueryToolsRefuseWhatIsNotARead(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()

	pg := &fakeSQL{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	p := &PostgreSQL{db: sql.OpenDB(pg), database: "app"}
	defer p.Close()
	my := &fakeSQL{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	m := &MariaDB{db: sql.OpenDB(my), database: "shop", readOnly: true}
	defer m.Close()
	ch := &fakeSQL{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	c := &ClickHouse{db: sql.OpenDB(ch), defaultDatabase: "events"}
	defer c.Close()

	callPG := recordedCalls(t, "app-db", config.TypePostgreSQL, p.Tools())
	callMy := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())
	callCH := recordedCalls(t, "events", config.TypeClickHouse, c.Tools())

	// MariaDB writes a result to a file on the server with INTO OUTFILE,
	// read-only transaction or not. The word is refused wherever it stands:
	// where a comment ends is what cannot be told from outside.
	for _, statement := range []string{
		"SELECT * FROM users INTO OUTFILE '/tmp/x'",
		"SELECT * FROM users INTO /* hidden */ DUMPFILE '/tmp/x'",
		"SELECT 1--1 INTO OUTFILE '/tmp/x'",
		"SELECT 1 INTO/*!OUTFILE '/tmp/x'*/",
		"SELECT 1 /*M! INTO outfile '/tmp/x' */",
		"SELECT 1.INTO OUTFILE '/tmp/x'",
	} {
		isError, text := wrap(t, callMy)("query", map[string]any{"query": statement})
		if !isError || len(my.statements) != 0 {
			t.Errorf("mariadb ran %q (%s)", statement, text)
			my.statements = nil
		}
		if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeRefused || r.Refusal != telemetry.RefusedPolicy {
			t.Errorf("%q recorded as %s/%s", statement, r.Outcome, r.Refusal)
		}
	}

	// PostgreSQL prepares the statement, and a server prepares one. What
	// follows a semicolon never runs, however the text hides it.
	for _, statement := range []string{
		"SELECT 1; DELETE FROM users",
		"SELECT 1; COMMIT; DELETE FROM users",
		"SELECT 1 --\r; COMMIT; DELETE FROM users",
	} {
		isError, text := wrap(t, callPG)("query", map[string]any{"query": statement})
		if !isError || len(pg.statements) != 0 {
			t.Errorf("postgresql ran %q (%s)", statement, text)
			pg.statements = nil
		}
	}

	// What reads is not held up.
	for _, statement := range []string{"SELECT 'a;b' AS x", "SELECT 1;", "SHOW TABLES", "EXPLAIN SELECT 1"} {
		if isError, text := wrap(t, callMy)("query", map[string]any{"query": statement}); isError {
			t.Errorf("mariadb refused %q: %s", statement, text)
		}
	}
	if isError, text := wrap(t, callPG)("query", map[string]any{"query": "SELECT 1;"}); isError {
		t.Errorf("postgresql refused a statement with a closing semicolon: %s", text)
	}

	// Both run the statement in a read-only transaction: what begins like
	// a read and writes — WITH … DELETE, EXPLAIN ANALYZE DELETE — is
	// refused there, by the database.
	pg.statements, my.statements, pg.readOnly, my.readOnly, pg.prepared = nil, nil, 0, 0, 0
	wrap(t, callPG)("query", map[string]any{"query": "WITH d AS (DELETE FROM users RETURNING *) SELECT count(*) FROM d"})
	wrap(t, callMy)("query", map[string]any{"query": "SELECT 1"})
	if pg.readOnly != 1 || my.readOnly != 1 || pg.prepared != 1 {
		t.Errorf("read-only transactions begun: postgresql %d, mariadb %d, want 1 each; prepared on postgresql: %d, want 1", pg.readOnly, my.readOnly, pg.prepared)
	}
	_ = callCH
}

func wrap(t *testing.T, call func(string, map[string]any) *mcp.CallToolResult) func(string, map[string]any) (bool, string) {
	return func(tool string, args map[string]any) (bool, string) {
		res := call(tool, args)
		return res.IsError, resultText(t, res)
	}
}

// A result that breaks off is an error for every tool that returns rows, and
// a number that is not one does not empty the result.
func TestRowsThatBreakOffAndNumbersThatAreNone(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()

	broken := &fakeSQL{columns: []string{"name"}, rows: [][]driver.Value{{"users"}, {"orders"}}, rowsErr: errors.New("connection reset")}
	m := &MariaDB{db: sql.OpenDB(broken), database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())
	for _, tool := range []string{"list_tables", "query"} {
		res := call(tool, map[string]any{"query": "SELECT name FROM t"})
		if !res.IsError || !strings.Contains(resultText(t, res), "incomplete after 2 rows") {
			t.Errorf("%s returned a broken-off result as complete: %s", tool, resultText(t, res))
		}
		r := lastRecordedCall(t, store)
		if ops := operationsOfKind(r, activity.KindDB); len(ops) != 1 || ops[0].Error == "" || r.Outcome != activity.OutcomeError {
			t.Errorf("%s recorded as %s with %+v", tool, r.Outcome, r.Operations)
		}
	}

	nan := &fakeSQL{columns: []string{"avg", "max"}, rows: [][]driver.Value{{math.NaN(), math.Inf(1)}}}
	c := &ClickHouse{db: sql.OpenDB(nan), defaultDatabase: "events"}
	defer c.Close()
	res := recordedCalls(t, "events", config.TypeClickHouse, c.Tools())("query", map[string]any{"query": "SELECT avg(x), max(x) FROM t"})
	if text := resultText(t, res); res.IsError || !strings.Contains(text, `"NaN"`) || !strings.Contains(text, `"+Inf"`) {
		t.Errorf("result with NaN = %q (error %v)", text, res.IsError)
	}
}

// A tool that reads the far side and can be told where on this machine to
// put what it read is not announced as read-only, and a call that passes a
// path is recorded as a write. A blob is not a path: it lies in mux's store.
func TestAToolThatCanWriteAFileHereIsNotAnnouncedAsReadOnly(t *testing.T) {
	handler := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	}
	plain := ToolDef{Tool: mcp.NewTool("list", mcp.WithString("filter")), Handler: handler, Access: AccessRead}
	fetch := ToolDef{Tool: mcp.NewTool("get", mcp.WithString("path"), mcp.WithString("output_file")), Handler: handler, Access: AccessRead}
	dir := ToolDef{Tool: mcp.NewTool("export", mcp.WithString("output_dir")), Handler: handler, Access: AccessRead}
	write := ToolDef{Tool: mcp.NewTool("post", mcp.WithString("body")), Handler: handler, Access: AccessWrite}

	for _, tc := range []struct {
		def  ToolDef
		hint bool
	}{{plain, true}, {fetch, false}, {dir, false}, {write, false}} {
		hint := tc.def.Declare("rule_"+tc.def.Tool.Name, "c", "http").Annotations.ReadOnlyHint
		if hint == nil || *hint != tc.hint {
			t.Errorf("%s: readOnlyHint %v, want %v", tc.def.Tool.Name, hint, tc.hint)
		}
	}

	for _, tc := range []struct {
		def  ToolDef
		args map[string]any
		want string
	}{
		{fetch, map[string]any{"path": "/x"}, activity.AccessRead},
		{fetch, map[string]any{"path": "/x", "output_file": ""}, activity.AccessRead},
		{fetch, map[string]any{"path": "/x", "output_file": "blob"}, activity.AccessRead},
		{fetch, map[string]any{"path": "/x", "output_file": "/tmp/x.bin"}, activity.AccessWrite},
		{dir, map[string]any{"output_dir": "~/out"}, activity.AccessWrite},
		{plain, map[string]any{"output_file": "/tmp/x.bin"}, activity.AccessRead}, // not an argument of this tool
	} {
		if _, rec := recordToolCall(t, tc.def, tc.args); rec.Access != tc.want {
			t.Errorf("%s with %v recorded as %q, want %q", tc.def.Tool.Name, tc.args, rec.Access, tc.want)
		}
	}
}

// The name of a database is a name. One that reads like options — typed by
// its owner, or passed by an agent to connection_add — adds none to the
// connection.
func TestADatabaseNameCannotAddOptionsToTheConnection(t *testing.T) {
	m, err := NewMariaDB(config.Connection{Host: "127.0.0.1", Port: 1, User: "u", Password: "p@ss/word",
		Database: "db?allowAllFiles=true&multiStatements=true&connectionAttributes=a:b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// The driver is asked for nothing it was not configured with: the call
	// fails at the dial, not before, and never with a parse error of a DSN.
	if _, err := m.db.Query("SELECT 1"); err == nil || strings.Contains(err.Error(), "invalid DSN") {
		t.Errorf("query against a closed port: %v", err)
	}

	p, err := NewPostgreSQL(config.Connection{Host: "127.0.0.1", Port: 1, User: "u", Password: "p@ss/word",
		Database: "db?sslmode=verify-full&options=-c%20x=y"}, nil)
	if err != nil {
		t.Fatalf("a database name with a question mark was not accepted as a name: %v", err)
	}
	p.Close()
}

// What query cannot run because it runs read-only — a SELECT that locks, a
// function that writes, the EXPLAIN of a write — goes to execute on a
// connection that may write: there it returns its rows and counts as a
// write. On a read-only connection it runs nowhere.
func TestExecuteRunsTheStatementsQueryTurnsAway(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"id"}, rows: [][]driver.Value{{int64(7)}}}
	m := &MariaDB{db: sql.OpenDB(db), database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())

	res := call("execute", map[string]any{"query": "SELECT NEXTVAL(orders_seq)"})
	if res.IsError || !strings.Contains(strings.Join(strings.Fields(resultText(t, res)), ""), `"id":7`) {
		t.Fatalf("execute: %s", resultText(t, res))
	}
	r := lastRecordedCall(t, store)
	if r.Access != activity.AccessWrite || db.readOnly != 0 || len(operationsOfKind(r, activity.KindDB)) != 1 {
		t.Errorf("access %q, read-only transactions %d, operations %+v", r.Access, db.readOnly, r.Operations)
	}

	// The error of the read-only transaction says where the statement goes.
	db.err = &mysql.MySQLError{Number: 1792, Message: "Cannot execute statement in a READ ONLY transaction"}
	res = call("query", map[string]any{"query": "SELECT NEXTVAL(orders_seq)"})
	if !res.IsError || !strings.Contains(resultText(t, res), "goes to execute") {
		t.Errorf("query: %s", resultText(t, res))
	}
	m.readOnly = true
	res = call("query", map[string]any{"query": "SELECT NEXTVAL(orders_seq)"})
	if !res.IsError || strings.Contains(resultText(t, res), "goes to execute") || !strings.Contains(resultText(t, res), "configured read-only") {
		t.Errorf("query on a read-only connection: %s", resultText(t, res))
	}
}

// A list of numbers that holds none — a ClickHouse array with NaN — is
// written like a single one, not refused as a whole.
func TestAListWithNumbersThatAreNoneIsWritten(t *testing.T) {
	nan := math.NaN()
	got, err := json.Marshal(map[string]any{
		"a": jsonValue([]float64{1.5, nan, math.Inf(1)}),
		"b": jsonValue([]any{int64(1), []float32{float32(nan)}}),
		"c": jsonValue(map[string]float64{"x": nan}),
		"d": jsonValue(&nan),
		"e": jsonValue([]string{"plain"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"a":[1.5,"NaN","+Inf"],"b":[1,["NaN"]],"c":{"x":"NaN"},"d":"NaN","e":["plain"]}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Beginning a read-only transaction would commit a transaction the agent
// has open on the connection. query looks first, and leaves it alone.
func TestQueryDoesNotCommitAnOpenTransaction(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, inTransaction: true}
	m := &MariaDB{db: sql.OpenDB(db), database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())

	res := call("query", map[string]any{"query": "SELECT 1"})
	if !res.IsError || !strings.Contains(resultText(t, res), "a transaction is open") {
		t.Fatalf("query: %s", resultText(t, res))
	}
	if db.readOnly != 0 || len(db.statements) != 0 {
		t.Errorf("read-only transactions %d, statements %q", db.readOnly, db.statements)
	}
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeError || len(operationsOfKind(r, activity.KindDB)) != 0 {
		t.Errorf("outcome %q, operations %+v", r.Outcome, r.Operations)
	}
	// execute is where the statement goes then, and it returns the rows.
	res = call("execute", map[string]any{"query": "SELECT 1"})
	if res.IsError || !strings.Contains(resultText(t, res), `"id"`) {
		t.Errorf("execute: %s", resultText(t, res))
	}

	// Without one, query runs as ever; and a read-only connection has no
	// way to open one, so it is not asked.
	db.inTransaction = false
	if res = call("query", map[string]any{"query": "SELECT 1"}); res.IsError || db.readOnly != 1 {
		t.Errorf("query without a transaction: %s (read-only transactions: %d)", resultText(t, res), db.readOnly)
	}
}

// execute hands back rows for every statement that has them, however it
// begins.
func TestExecuteKnowsWhichStatementsHaveRows(t *testing.T) {
	for q, want := range map[string]bool{
		"SELECT 1": true, "  select 1": true, "/* c */ SELECT * FROM t FOR UPDATE": true, "-- c\nSELECT 1": true,
		"(SELECT v FROM t FOR UPDATE)": true, "DESC t": true, "DESCRIBE t": true, "SHOW TABLES": true,
		"EXPLAIN UPDATE t SET v=1": true, "WITH x AS (SELECT 1) SELECT * FROM x": true,
		"INSERT INTO t VALUES (1) RETURNING id": true, "DELETE FROM t RETURNING id": true,
		"INSERT INTO t VALUES (1)": false, "UPDATE t SET v=1": false, "DELETE FROM t": false,
		"CREATE TABLE selections (id int)": false, "SET @x = 1": false,
		// The word in a literal or a comment is not the clause.
		"INSERT INTO t VALUES ('returning customer')": false, "UPDATE t SET v=1 /* returning */": false,
		"UPDATE t SET note = \"returning\" WHERE id = 1": false,
		"INSERT INTO t (`returning`) VALUES (1)":         false,
		// A procedure may answer with several results, or fail behind
		// the first: it stays with the count.
		"CALL monthly_report()": false,
		// The statements that look after a table answer with one.
		"ANALYZE TABLE t": true, "CHECK TABLE t": true, "CHECKSUM TABLE t": true, "OPTIMIZE TABLE t": true,
		// A long write that returns what it wrote: the clause is found
		// behind any number of rows.
		"INSERT INTO t VALUES " + strings.Repeat("(1,'x'),", 2000) + "(2,'y') RETURNING id": true,
	} {
		if got := returnsRows(q); got != want {
			t.Errorf("returnsRows(%q) = %v, want %v", q, got, want)
		}
	}
}

// ClickHouse takes a WITH clause in front of an INSERT. Such a text is not
// a read, whatever its first word says.
func TestClickHouseQueryRefusesAnInsertBehindWith(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	c := &ClickHouse{db: sql.OpenDB(db), defaultDatabase: "logs"}
	call := recordedCalls(t, "logs", config.TypeClickHouse, c.Tools())
	for _, q := range []string{
		"WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x",
		"with x as (select 1)\ninsert into t select * from x",
		"WITH x AS (SELECT 1) /* */ INSERT/**/INTO t SELECT * FROM x",
	} {
		res := call("query", map[string]any{"query": q})
		if !res.IsError || !strings.Contains(resultText(t, res), "INSERT") {
			t.Errorf("%q: %s", q, resultText(t, res))
		}
		if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeRefused {
			t.Errorf("%q: outcome %q", q, r.Outcome)
		}
	}
	if len(db.statements) != 0 {
		t.Errorf("a refused statement reached the database: %q", db.statements)
	}
	// Whatever the first check takes for blank in front of the statement is
	// blank to this one too.
	for _, q := range []string{"\vWITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x", "\u00a0WITH x AS (SELECT 1) INSERT INTO t SELECT * FROM x"} {
		if isReadQuery(q) && !insertBehindWith(q) {
			t.Errorf("%q passes both checks", q)
		}
	}
	// A read that has the word in a literal is still a read where it does
	// not begin with WITH.
	if res := call("query", map[string]any{"query": "SELECT count() FROM system.query_log WHERE query LIKE '%INSERT%'"}); res.IsError {
		t.Errorf("a SELECT over the query log was refused: %s", resultText(t, res))
	}
}

// A column type that says how it is written stays what it is: an address is
// not a list of numbers.
func TestColumnTypesThatAreNoListsOfNumbers(t *testing.T) {
	ip := net.ParseIP("10.1.2.3").To4()
	got, err := json.Marshal(map[string]any{
		"ip":    jsonValue(ip),
		"ips":   jsonValue([]net.IP{ip}),
		"bytes": jsonValue([4]byte{1, 2, 3, 4}),
		"when":  jsonValue([]time.Time{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}),
		"f32":   jsonValue(float32(math.NaN())),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"bytes":[1,2,3,4],"f32":"NaN","ip":"10.1.2.3","ips":["10.1.2.3"],"when":["2026-01-02T03:04:05Z"]}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A host in brackets is the host; and the error of a connection that cannot
// be opened does not carry its password.
func TestAnIPv6HostInBracketsAndTheErrorOfOpening(t *testing.T) {
	for in, want := range map[string]string{"[::1]": "::1", "::1": "::1", "db.example": "db.example", "[": "[", "": ""} {
		if got := bareHost(in); got != want {
			t.Errorf("bareHost(%q) = %q, want %q", in, got, want)
		}
	}
	for _, host := range []string{"[::1]", "::1", "db.example"} {
		pg, err := NewPostgreSQL(config.Connection{Host: host, Port: 5432, User: "u", Password: "S3CRETpw", Database: "app"}, nil)
		if err != nil {
			t.Errorf("postgresql, host %q: %v", host, err)
			continue
		}
		pg.Close()
	}
	// A host that makes no URL: the error says so without the URL.
	if _, err := NewPostgreSQL(config.Connection{Host: "bad host%zz", Port: 5432, User: "u", Password: "S3CRETpw", Database: "app"}, nil); err != nil && strings.Contains(err.Error(), "S3CRETpw") {
		t.Errorf("the error carries the password: %v", err)
	}
}

// A connection that died while it lay in the pool does not fail a query:
// the look at the session is its first use, and the next connection is
// tried.
func TestQuerySurvivesADeadConnectionOfThePool(t *testing.T) {
	_, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, dead: 2}
	m := &MariaDB{db: sql.OpenDB(db), database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())
	if res := call("query", map[string]any{"query": "SELECT 1"}); res.IsError {
		t.Fatalf("query: %s", resultText(t, res))
	}
	if db.probes != 3 || db.readOnly != 1 {
		t.Errorf("looks %d, read-only transactions %d", db.probes, db.readOnly)
	}
	// A read-only connection is not looked at: it goes through the pool,
	// which retries by itself.
	db.probes = 0
	m.readOnly = true
	if res := call("query", map[string]any{"query": "SELECT 1"}); res.IsError || db.probes != 0 {
		t.Errorf("read-only connection: %s, looks %d", resultText(t, res), db.probes)
	}
}

// What execute hands back as rows fails when the statement fails behind
// them: the error is read, not dropped with the rows.
func TestExecuteReportsAnErrorBehindTheRows(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, rowsErr: errors.New("Error 1644: signalled")}
	m := &MariaDB{db: sql.OpenDB(db), database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())
	res := call("execute", map[string]any{"query": "SELECT audit(1)"})
	if !res.IsError || !strings.Contains(resultText(t, res), "1644") {
		t.Errorf("execute: %s", resultText(t, res))
	}
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeError {
		t.Errorf("outcome %q", r.Outcome)
	}
	db.rowsErr = nil
	res = call("execute", map[string]any{"query": "INSERT INTO t VALUES ('returning customer')"})
	if res.IsError || !strings.Contains(resultText(t, res), "Rows affected") {
		t.Errorf("execute of a write: %s", resultText(t, res))
	}
	res = call("execute", map[string]any{"query": "CALL cleanup()"})
	if res.IsError || !strings.Contains(resultText(t, res), "Rows affected") {
		t.Errorf("execute of a procedure: %s", resultText(t, res))
	}
	// A statement that had rows to return and returned none of any shape
	// says so, and does not answer with an empty list.
	db.columns, db.rows = nil, nil
	res = call("execute", map[string]any{"query": "SELECT audit(1)"})
	if res.IsError || !strings.Contains(resultText(t, res), "returned no rows") {
		t.Errorf("execute without a result: %s", resultText(t, res))
	}
}

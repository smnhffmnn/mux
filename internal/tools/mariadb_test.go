package tools

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// --- Helpers shared by the tests of the SQL types ---

// fakeSQL is a database behind database/sql that answers every statement
// with the rows, the count or the error it holds, so the handlers of the SQL
// types run without a server. It is its own connector: sql.OpenDB(f).
type fakeSQL struct {
	columns  []string
	rows     [][]driver.Value
	affected int64
	err      error
	// statements are the statements that reached the database.
	statements []string
	// readOnly counts the read-only transactions that were begun.
	readOnly int
	// rowsErr ends a result after its rows: the connection broke.
	rowsErr error
	// prepared counts the statements that were prepared.
	prepared int
	// inTransaction says that a transaction is open in the session.
	inTransaction bool
	// dead is how many of the next looks at a session find the connection
	// dead; probes counts the looks.
	dead, probes int
}

// fakeProbe answers "SELECT @@in_transaction".
type fakeProbe struct {
	open bool
	done bool
}

func (*fakeProbe) Columns() []string { return []string{"@@in_transaction"} }
func (*fakeProbe) Close() error      { return nil }
func (p *fakeProbe) Next(dest []driver.Value) error {
	if p.done {
		return io.EOF
	}
	p.done = true
	dest[0] = int64(0)
	if p.open {
		dest[0] = int64(1)
	}
	return nil
}

func (f *fakeSQL) Connect(context.Context) (driver.Conn, error) { return fakeSQLConn{f}, nil }
func (f *fakeSQL) Driver() driver.Driver                        { return fakeSQLDriver{} }

type fakeSQLDriver struct{}

func (fakeSQLDriver) Open(string) (driver.Conn, error) { return nil, errors.New("not used") }

type fakeSQLConn struct{ f *fakeSQL }

// Prepare accepts one statement, as a server does: a text that holds a
// second one is refused, which is what the query tool of PostgreSQL relies
// on.
func (c fakeSQLConn) Prepare(query string) (driver.Stmt, error) {
	if strings.Contains(strings.TrimRight(strings.TrimSpace(query), ";"), ";") {
		return nil, errors.New("cannot insert multiple commands into a prepared statement")
	}
	c.f.prepared++
	return fakeSQLStmt{conn: c, query: query}, nil
}

type fakeSQLStmt struct {
	conn  fakeSQLConn
	query string
}

func (s fakeSQLStmt) Close() error  { return nil }
func (s fakeSQLStmt) NumInput() int { return 0 }
func (s fakeSQLStmt) Exec([]driver.Value) (driver.Result, error) {
	return s.conn.ExecContext(context.Background(), s.query, nil)
}
func (s fakeSQLStmt) Query([]driver.Value) (driver.Rows, error) {
	return s.conn.QueryContext(context.Background(), s.query, nil)
}
func (c fakeSQLConn) Close() error              { return nil }
func (c fakeSQLConn) Begin() (driver.Tx, error) { return nil, errors.New("not used") }

// BeginTx accepts the read-only transaction the query tools run in, and
// nothing else.
func (c fakeSQLConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !opts.ReadOnly {
		return nil, errors.New("only read-only transactions are expected")
	}
	c.f.readOnly++
	return fakeSQLTx{}, nil
}

type fakeSQLTx struct{}

func (fakeSQLTx) Commit() error   { return nil }
func (fakeSQLTx) Rollback() error { return nil }

func (c fakeSQLConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if query == inTransactionProbe {
		// The look at the session before a query: not a statement of the
		// call, and answered whatever else the database holds.
		c.f.probes++
		if c.f.dead > 0 {
			// A connection that died while it lay idle in the pool.
			c.f.dead--
			return nil, driver.ErrBadConn
		}
		return &fakeProbe{open: c.f.inTransaction}, nil
	}
	c.f.statements = append(c.f.statements, query)
	if c.f.err != nil {
		return nil, c.f.err
	}
	return &fakeSQLRows{f: c.f}, nil
}

func (c fakeSQLConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.f.statements = append(c.f.statements, query)
	if c.f.err != nil {
		return nil, c.f.err
	}
	return driver.RowsAffected(c.f.affected), nil
}

type fakeSQLRows struct {
	f    *fakeSQL
	next int
}

func (r *fakeSQLRows) Columns() []string { return r.f.columns }
func (r *fakeSQLRows) Close() error      { return nil }

func (r *fakeSQLRows) Next(dest []driver.Value) error {
	if r.next >= len(r.f.rows) {
		if r.f.rowsErr != nil {
			return r.f.rowsErr
		}
		return io.EOF
	}
	copy(dest, r.f.rows[r.next])
	r.next++
	return nil
}

// recordedCalls declares the tools of a connection the way a registration
// does and returns a function that runs one of them as the server would:
// through the middleware that records the call.
func recordedCalls(t *testing.T, connName, connType string, defs []ToolDef) func(tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	registered := func(tool string) string { return config.SanitizeToolName(connName + "_" + tool) }
	handlers := map[string]server.ToolHandlerFunc{}
	for _, td := range defs {
		td.Declare(registered(td.Tool.Name), connName, connType)
		handlers[td.Tool.Name] = td.Handler
	}
	return func(tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		handler, ok := handlers[tool]
		if !ok {
			t.Fatalf("the connection has no tool %s", tool)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		res, err := telemetry.CallTool(ctx, registered(tool), handler, args)
		if err != nil {
			t.Fatalf("%s returned a Go error: %v", tool, err)
		}
		return res
	}
}

// lastRecordedCall returns the newest record of the journal.
func lastRecordedCall(t *testing.T, store *activity.Store) activity.Record {
	t.Helper()
	calls, err := store.Query(activity.Filter{}, 1)
	if err != nil || len(calls) != 1 {
		t.Fatalf("the journal holds %d record(s): %v", len(calls), err)
	}
	return calls[0]
}

// operationsOfKind returns the operations of one kind of a record.
func operationsOfKind(r activity.Record, kind string) []activity.Operation {
	var out []activity.Operation
	for _, op := range r.Operations {
		if op.Kind == kind {
			out = append(out, op)
		}
	}
	return out
}

// requireAccessDeclared fails for a tool that does not say whether it reads
// or writes.
func requireAccessDeclared(t *testing.T, defs []ToolDef) map[string]string {
	t.Helper()
	access := map[string]string{}
	for _, td := range defs {
		if td.Access != AccessRead && td.Access != AccessWrite {
			t.Errorf("%s declares access %q, want read or write", td.Tool.Name, td.Access)
		}
		access[td.Tool.Name] = td.Access
	}
	return access
}

// --- mariadb ---

func TestMariaDBToolsDeclareAccess(t *testing.T) {
	m, err := NewMariaDB(config.Connection{Host: "db.example.org", Port: 3306, User: "u", Password: "p", Database: "shop"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.database != "shop" || m.host != "db.example.org" || m.port != 3306 {
		t.Errorf("recorded as %s on %s:%d", m.database, m.host, m.port)
	}
	access := requireAccessDeclared(t, m.Tools())
	for tool, want := range map[string]string{"query": AccessRead, "execute": AccessWrite, "list_tables": AccessRead, "describe_table": AccessRead} {
		if access[tool] != want {
			t.Errorf("%s declares %q, want %q", tool, access[tool], want)
		}
	}
}

func TestMariaDBStatementsAreRecorded(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"id", "name"}, rows: [][]driver.Value{{int64(1), "Ada"}, {int64(2), "Bob"}}, affected: 3}
	m := &MariaDB{db: sql.OpenDB(db), database: "shop", host: "db.example.org", port: 3306}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())

	statement := func(r activity.Record) activity.Operation {
		t.Helper()
		ops := operationsOfKind(r, activity.KindDB)
		if len(ops) != 1 {
			t.Fatalf("%s: %d statements recorded, want 1: %+v", r.Tool, len(ops), r.Operations)
		}
		if ops[0].Target != "shop" {
			t.Errorf("%s: statement recorded against %q, want the database", r.Tool, ops[0].Target)
		}
		return ops[0]
	}

	// A query: the statement without its data.
	if res := call("query", map[string]any{"query": "SELECT id, name FROM customers WHERE name = 'Ada'"}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	r := lastRecordedCall(t, store)
	if op := statement(r); op.Name != "SELECT" || op.Detail != "SELECT id, name FROM customers WHERE name = ?" || op.Error != "" {
		t.Errorf("query recorded as %+v", op)
	}
	if r.Access != activity.AccessRead || r.Outcome != activity.OutcomeOK || r.Connection != "shop" {
		t.Errorf("query: access %q, outcome %q, connection %q", r.Access, r.Outcome, r.Connection)
	}

	// A write: with the rows it changed.
	if res := call("execute", map[string]any{"query": "UPDATE customers SET name = 'Eve' WHERE id = 7"}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	r = lastRecordedCall(t, store)
	if op := statement(r); op.Name != "UPDATE" || op.Rows == nil || *op.Rows != 3 || strings.Contains(op.Detail, "Eve") {
		t.Errorf("execute recorded as %+v", op)
	}
	if r.Access != activity.AccessWrite {
		t.Errorf("execute: access %q", r.Access)
	}

	// The statements mux writes itself.
	db.columns, db.rows = []string{"Tables_in_shop"}, [][]driver.Value{{"customers"}, {"orders"}}
	call("list_tables", nil)
	if op := statement(lastRecordedCall(t, store)); op.Name != "SHOW" || op.Rows == nil || *op.Rows != 2 {
		t.Errorf("list_tables recorded as %+v", op)
	}
	call("describe_table", map[string]any{"table": "customers"})
	if op := statement(lastRecordedCall(t, store)); op.Name != "DESCRIBE" || op.Detail != "DESCRIBE `customers`" {
		t.Errorf("describe_table recorded as %+v", op)
	}

	// A statement the database rejects: the operation carries the error.
	db.err = errors.New("Error 1146 (42S02): Table 'shop.nope' doesn't exist")
	if res := call("query", map[string]any{"query": "SELECT * FROM nope"}); !res.IsError {
		t.Fatal("a failed query came back as a result")
	}
	r = lastRecordedCall(t, store)
	if op := statement(r); !strings.Contains(op.Error, "Error 1146") || r.Outcome != activity.OutcomeError || r.UpstreamErrors != 1 {
		t.Errorf("failed query: operation %+v, outcome %q, upstream errors %d", op, r.Outcome, r.UpstreamErrors)
	}
}

func TestMariaDBRefusals(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{}
	m := &MariaDB{db: sql.OpenDB(db), readOnly: true, database: "shop"}
	defer m.Close()
	call := recordedCalls(t, "shop", config.TypeMariaDB, m.Tools())

	for _, c := range []struct {
		tool, statement, refusal, wording string
	}{
		{"execute", "DELETE FROM customers", telemetry.RefusedReadOnly, "read-only mode"},
		{"query", "DELETE FROM customers", telemetry.RefusedPolicy, "use execute for modifications"},
	} {
		res := call(c.tool, map[string]any{"query": c.statement})
		if !res.IsError || !strings.Contains(resultText(t, res), c.wording) {
			t.Errorf("%s: %s", c.tool, resultText(t, res))
		}
		r := lastRecordedCall(t, store)
		if r.Outcome != activity.OutcomeRefused || r.Refusal != c.refusal || len(operationsOfKind(r, activity.KindDB)) != 0 {
			t.Errorf("%s: outcome %q, refusal %q, operations %+v", c.tool, r.Outcome, r.Refusal, r.Operations)
		}
	}
	if len(db.statements) != 0 {
		t.Errorf("a refused statement reached the database: %q", db.statements)
	}
}

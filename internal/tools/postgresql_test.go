package tools

import (
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestPostgreSQLToolsDeclareAccess(t *testing.T) {
	p, err := NewPostgreSQL(config.Connection{Host: "pg.example.org", Port: 5432, User: "u", Password: "p", Database: "app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.database != "app" || p.host != "pg.example.org" || p.port != 5432 {
		t.Errorf("recorded as %s on %s:%d", p.database, p.host, p.port)
	}
	for tool, access := range requireAccessDeclared(t, p.Tools()) {
		if access != AccessRead {
			t.Errorf("%s declares %q: the type only reads", tool, access)
		}
	}
}

func TestPostgreSQLStatementsAreRecorded(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"table_name"}, rows: [][]driver.Value{{"public.users"}, {"public.orders"}, {"audit.events"}}}
	p := &PostgreSQL{db: sql.OpenDB(db), database: "app", host: "pg.example.org", port: 5432}
	defer p.Close()
	call := recordedCalls(t, "app-db", config.TypePostgreSQL, p.Tools())

	statement := func() activity.Operation {
		t.Helper()
		r := lastRecordedCall(t, store)
		ops := operationsOfKind(r, activity.KindDB)
		if len(ops) != 1 || ops[0].Target != "app" || r.Access != activity.AccessRead {
			t.Fatalf("%s: access %q, operations %+v", r.Tool, r.Access, r.Operations)
		}
		return ops[0]
	}

	if res := call("query", map[string]any{"query": "SELECT email FROM users WHERE id = 42"}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	if op := statement(); op.Name != "SELECT" || op.Detail != "SELECT email FROM users WHERE id = ?" {
		t.Errorf("query recorded as %+v", op)
	}

	call("list_tables", nil)
	if op := statement(); op.Name != "SELECT" || op.Rows == nil || *op.Rows != 3 || !strings.HasPrefix(op.Detail, "SELECT table_schema ||") {
		t.Errorf("list_tables recorded as %+v", op)
	}
	call("describe_table", map[string]any{"table": "audit.events"})
	if op := statement(); op.Name != "SELECT" || !strings.Contains(op.Detail, "information_schema.columns") {
		t.Errorf("describe_table recorded as %+v", op)
	}
}

func TestPostgreSQLRefusesWrites(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{}
	p := &PostgreSQL{db: sql.OpenDB(db), database: "app"}
	defer p.Close()
	call := recordedCalls(t, "app-db", config.TypePostgreSQL, p.Tools())

	res := call("query", map[string]any{"query": "UPDATE users SET email = 'x'"})
	if !res.IsError || resultText(t, res) != "only SELECT/SHOW/EXPLAIN/WITH queries allowed" {
		t.Errorf("result: %s", resultText(t, res))
	}
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeRefused || r.Refusal != telemetry.RefusedPolicy {
		t.Errorf("outcome %q, refusal %q", r.Outcome, r.Refusal)
	}
	if len(db.statements) != 0 {
		t.Errorf("a refused statement reached the database: %q", db.statements)
	}
}

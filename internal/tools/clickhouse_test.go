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

func TestClickHouseToolsDeclareAccess(t *testing.T) {
	c, err := NewClickHouse(config.Connection{Host: "ch.example.org", Port: 9000, User: "u", Password: "p", Database: "events"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.defaultDatabase != "events" || c.host != "ch.example.org" || c.port != 9000 {
		t.Errorf("recorded as %s on %s:%d", c.defaultDatabase, c.host, c.port)
	}
	for tool, access := range requireAccessDeclared(t, c.Tools()) {
		if access != AccessRead {
			t.Errorf("%s declares %q: the type only reads", tool, access)
		}
	}
}

func TestClickHouseStatementsAreRecorded(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{columns: []string{"name", "type"}, rows: [][]driver.Value{{"id", "UInt64"}, {"at", "DateTime"}}}
	c := &ClickHouse{db: sql.OpenDB(db), defaultDatabase: "events", host: "ch.example.org", port: 9000}
	defer c.Close()
	call := recordedCalls(t, "warehouse", config.TypeClickHouse, c.Tools())

	statement := func() activity.Operation {
		t.Helper()
		r := lastRecordedCall(t, store)
		ops := operationsOfKind(r, activity.KindDB)
		if len(ops) != 1 || r.Access != activity.AccessRead {
			t.Fatalf("%s: access %q, operations %+v", r.Tool, r.Access, r.Operations)
		}
		return ops[0]
	}

	if res := call("query", map[string]any{"query": "SELECT count() FROM visits WHERE user = 'ada'"}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	if op := statement(); op.Name != "SELECT" || op.Target != "events" || op.Detail != "SELECT count() FROM visits WHERE user = ?" {
		t.Errorf("query recorded as %+v", op)
	}

	// A tool that names its database records that one, not the default.
	call("describe_table", map[string]any{"table": "logs.requests"})
	if op := statement(); op.Target != "logs" || op.Rows == nil || *op.Rows != 2 || strings.Contains(op.Detail, "requests") {
		t.Errorf("describe_table recorded as %+v", op)
	}
	call("list_tables", map[string]any{"database": "logs"})
	if op := statement(); op.Target != "logs" {
		t.Errorf("list_tables recorded as %+v", op)
	}
	call("list_databases", nil)
	if op := statement(); op.Target != "events" || op.Name != "SELECT" {
		t.Errorf("list_databases recorded as %+v", op)
	}
}

func TestClickHouseRefusesWrites(t *testing.T) {
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	db := &fakeSQL{}
	c := &ClickHouse{db: sql.OpenDB(db), defaultDatabase: "events"}
	defer c.Close()
	call := recordedCalls(t, "warehouse", config.TypeClickHouse, c.Tools())

	res := call("query", map[string]any{"query": "ALTER TABLE visits DELETE WHERE 1"})
	if !res.IsError || resultText(t, res) != "only SELECT queries are allowed" {
		t.Errorf("result: %s", resultText(t, res))
	}
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeRefused || r.Refusal != telemetry.RefusedPolicy {
		t.Errorf("outcome %q, refusal %q", r.Outcome, r.Refusal)
	}
	if len(db.statements) != 0 {
		t.Errorf("a refused statement reached the database: %q", db.statements)
	}
}

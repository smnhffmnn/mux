package tools

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

// noNetwork is a dialer that reaches nothing: the Asana API has a fixed
// address, so a test sees the request the type makes and never an answer.
type noNetwork struct{}

func (noNetwork) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("no network in this test")
}

func TestAsana_AccessAndRecord(t *testing.T) {
	a, err := NewAsana(config.Connection{Token: "k"}, noNetwork{})
	if err != nil {
		t.Fatalf("NewAsana: %v", err)
	}
	requireAccess(t, a.Tools(), "create_task", "update_task")

	res, rec := recordToolCall(t, toolNamed(t, a.Tools(), "me"), nil)
	if !res.IsError || rec.Outcome != activity.OutcomeError || rec.Access != activity.AccessRead {
		t.Errorf("me: outcome %q, access %q", rec.Outcome, rec.Access)
	}
	// The request is in the record with what became of it.
	if len(rec.Operations) != 1 {
		t.Fatalf("operations = %+v, want the one request", rec.Operations)
	}
	op := rec.Operations[0]
	if op.Kind != activity.KindHTTP || op.Name != http.MethodGet || op.Target != "app.asana.com:443" || !strings.Contains(op.Error, "no network") {
		t.Errorf("operation = %+v", op)
	}

	// What a task says is content: the record keeps its size.
	_, rec = recordToolCall(t, toolNamed(t, a.Tools(), "create_task"), map[string]any{"name": "Call back", "notes": "alice asked about her invoice"})
	if rec.Access != activity.AccessWrite || strings.Contains(string(rec.Arguments), "invoice") {
		t.Errorf("create_task: access %q, arguments %s", rec.Access, rec.Arguments)
	}
}

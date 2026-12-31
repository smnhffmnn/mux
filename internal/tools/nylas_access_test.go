package tools

import (
	"net/http"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// Every tool the type can register, in each of its shapes, says whether it
// reads or writes.
func TestNylas_ToolsDeclareAccess(t *testing.T) {
	writes := []string{
		"archive_conversation", "delete_conversation", "move_conversation",
		"create_reply_draft", "create_forward_draft",
		"send_draft", "reply_send", "forward_send",
		"delete_grant", "api_request",
	}
	for name, ny := range map[string]*Nylas{
		"grant":            {},
		"grant, sending":   {allowSend: true},
		"grant, read-only": {readOnly: true},
		"application":      {appMode: true, allowSend: true},
		"application, r/o": {appMode: true, readOnly: true},
	} {
		t.Run(name, func(t *testing.T) { requireAccess(t, ny.Tools(), writes...) })
	}
}

func TestNylas_CallIsRecorded(t *testing.T) {
	f := newNylasFake(t)
	ny := newAppNylas(t, f, false, false)

	res, rec := recordToolCall(t, toolNamed(t, ny.Tools(), "api_get"), map[string]any{"path": "/v3/workspaces?limit=5"})
	if res.IsError {
		t.Fatalf("api_get: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// The gates of the pass-through are refusals: a send that belongs to the send
// tools, an event write that would mail without allow_send, a path outside
// the API. None of them reaches Nylas.
func TestNylas_PassThroughRefusals(t *testing.T) {
	f := newNylasFake(t)
	ny := newAppNylas(t, f, false, false)
	request := toolNamed(t, ny.Tools(), "api_request")

	for _, args := range []map[string]any{
		{"method": "POST", "path": "/v3/grants/grant-1/messages/send", "body": `{}`},
		{"method": "PUT", "path": "/v3/grants/grant-1/events/e1", "body": `{}`},
		{"method": "POST", "path": "/v3/../v2/grants", "body": `{}`},
		{"method": "POST", "path": "https://example.com/v3/grants", "body": `{}`},
	} {
		before := len(f.recorded("", ""))
		res, rec := recordToolCall(t, request, args)
		requireRefused(t, res, rec, telemetry.RefusedPolicy)
		if rec.Access != activity.AccessWrite {
			t.Errorf("%v: access %q", args["path"], rec.Access)
		}
		if len(f.recorded("", "")) != before {
			t.Errorf("%v: a refused request reached the API", args["path"])
		}
	}

	// A call without a path lacks an argument; no rule refused it.
	res, rec := recordToolCall(t, toolNamed(t, ny.Tools(), "api_get"), map[string]any{})
	if !res.IsError || rec.Outcome != activity.OutcomeError || rec.Refusal != "" {
		t.Errorf("no path: outcome %q, refusal %q", rec.Outcome, rec.Refusal)
	}
}

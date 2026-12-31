package tools

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// newRecordedGraph is a connection as NewMicrosoftGraph builds it — with the
// recorded transport — pointed at a server that answers every request with an
// empty collection, and signed in.
func newRecordedGraph(t *testing.T) (*MicrosoftGraph, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"value":[]}`))
	}))
	t.Cleanup(srv.Close)
	mg, err := NewMicrosoftGraph(config.Connection{Name: "t", ClientID: "app-id"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mg.baseURL = srv.URL
	mg.accessToken = "test-token"
	mg.tokenExpiry = time.Now().Add(time.Hour)
	return mg, &seen
}

func TestMicrosoftGraph_ToolsDeclareAccess(t *testing.T) {
	requireAccess(t, (&MicrosoftGraph{}).Tools(),
		"auth_login", "auth_poll",
		"archive_conversation", "delete_conversation",
		"create_reply_draft", "create_draft", "create_forward_draft", "send_draft",
		"cal_create_event", "cal_update_event", "cal_delete_event")
}

func TestMicrosoftGraph_CallIsRecorded(t *testing.T) {
	mg, seen := newRecordedGraph(t)
	res, rec := recordToolCall(t, toolNamed(t, mg.Tools(), "list_attachments"), map[string]any{"message_id": "m1"})
	if res.IsError {
		t.Fatalf("list_attachments: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	op := requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
	if !strings.Contains(op.Detail, "/me/messages/m1/attachments") {
		t.Errorf("operation = %+v", op)
	}
	if len(*seen) != 1 {
		t.Errorf("requests = %v", *seen)
	}
}

// A path in mux's own state directory is refused in both directions: as the
// destination of an attachment and as a file to attach. Neither reaches Graph.
func TestMicrosoftGraph_OwnStateIsRefused(t *testing.T) {
	state := useTestStateDir(t)
	mg, seen := newRecordedGraph(t)

	res, rec := recordToolCall(t, toolNamed(t, mg.Tools(), "get_attachment"), map[string]any{
		"message_id": "m1", "attachment_id": "a1", "output_file": filepath.Join(state, "planted.jsonl"),
	})
	requireRefused(t, res, rec, telemetry.RefusedPath)

	journal := filepath.Join(state, "activity.jsonl")
	if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, rec = recordToolCall(t, toolNamed(t, mg.Tools(), "create_draft"), map[string]any{
		"to": "a@example.com", "subject": "s", "body": "b", "attachments": []any{journal},
	})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if rec.Access != activity.AccessWrite {
		t.Errorf("create_draft access = %q", rec.Access)
	}
	if strings.Contains(string(rec.Arguments), `"b"`) {
		t.Errorf("the body is content and must not be recorded: %s", rec.Arguments)
	}
	if len(*seen) != 0 {
		t.Errorf("a refused call reached Graph: %v", *seen)
	}
}

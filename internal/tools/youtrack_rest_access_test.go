package tools

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestYouTrackREST_ToolsDeclareAccess(t *testing.T) {
	f := newYTFake(t)
	writes := []string{
		"create_issue", "update_issue", "add_comment", "update_comment", "delete_comment",
		"attach", "watch", "link_issues", "log_work", "run_command", "admin_request",
	}
	requireAccess(t, newTestYouTrack(t, f, nil).Tools(), writes...)
	requireAccess(t, newTestYouTrack(t, f, func(c *config.Connection) { c.ReadOnly = true }).Tools())
}

func TestYouTrackREST_CallIsRecorded(t *testing.T) {
	f := newYTFake(t)
	y := newTestYouTrack(t, f, nil)

	res, rec := recordToolCall(t, toolNamed(t, y.Tools(), "me"), nil)
	if res.IsError {
		t.Fatalf("me: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// The field guards and the confinement of the admin pass-through are
// refusals; a dry run of a command reads.
func TestYouTrackREST_GuardsAreRefusals(t *testing.T) {
	f := newYTFake(t)
	y := newTestYouTrack(t, f, nil)
	tools := y.Tools()

	res, rec := recordToolCall(t, toolNamed(t, tools, "update_issue"), map[string]any{
		"issue": "P-1", "fields": map[string]any{"Sprint priority": "2026.21"},
	})
	requireRefused(t, res, rec, telemetry.RefusedProtected)

	// Set-once: P-1 carries a department already.
	res, rec = recordToolCall(t, toolNamed(t, tools, "update_issue"), map[string]any{
		"issue": "P-1", "fields": map[string]any{"Department": "Sales"},
	})
	requireRefused(t, res, rec, telemetry.RefusedProtected)

	// A command that names the field is refused as typed; one that sets it
	// through a bare value is refused once YouTrack has parsed it.
	for _, command := range []string{"Sprint priority 2026.21", "High"} {
		res, rec = recordToolCall(t, toolNamed(t, tools, "run_command"), map[string]any{"issues": []any{"P-1"}, "command": command})
		requireRefused(t, res, rec, telemetry.RefusedProtected)
		if rec.Access != activity.AccessWrite {
			t.Errorf("run_command %q: access %q", command, rec.Access)
		}
	}
	if n := f.count(http.MethodPost, "/api/issues/P-1") + f.count(http.MethodPost, "/api/commands"); n != 0 {
		t.Errorf("%d guarded writes reached YouTrack", n)
	}

	// A dry run says what the guards would do and is not refused: nothing
	// was to be applied. It reads.
	res, rec = recordToolCall(t, toolNamed(t, tools, "run_command"), map[string]any{
		"issues": []any{"P-1"}, "command": "High", "dry_run": true,
	})
	if res.IsError || rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("dry run: outcome %q, access %q: %s", rec.Outcome, rec.Access, resultText(t, res))
	}

	res, rec = recordToolCall(t, toolNamed(t, tools, "admin_get"), map[string]any{"path": "/api/admin/projects/0-1/issues"})
	requireRefused(t, res, rec, telemetry.RefusedPolicy)
	res, rec = recordToolCall(t, toolNamed(t, tools, "admin_request"), map[string]any{"method": "POST", "path": "/api/issues", "body": `{}`})
	requireRefused(t, res, rec, telemetry.RefusedPolicy)
}

func TestYouTrackREST_AttachRefusesOwnState(t *testing.T) {
	state := useTestStateDir(t)
	f := newYTFake(t)
	y := newTestYouTrack(t, f, nil)
	journal := filepath.Join(state, "activity.jsonl")
	if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, rec := recordToolCall(t, toolNamed(t, y.Tools(), "attach"), map[string]any{"issue": "P-1", "file_paths": []any{journal}})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if !strings.Contains(resultText(t, res), "own directories") {
		t.Errorf("message = %s", resultText(t, res))
	}
	if f.count(http.MethodPost, "/attachments") != 0 {
		t.Error("a file from the state directory was uploaded")
	}
}

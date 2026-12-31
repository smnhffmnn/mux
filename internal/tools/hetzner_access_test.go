package tools

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestHetznerCloud_ToolsDeclareAccess(t *testing.T) {
	requireAccess(t, (&HetznerCloud{}).Tools(),
		"create", "update", "delete", "action",
		"set_records", "create_rrset", "update_rrset", "delete_rrset", "rrset_action",
		"import_zonefile", "api_request")
	requireAccess(t, (&HetznerCloud{readOnly: true}).Tools())
}

func TestHetznerCloud_CallIsRecorded(t *testing.T) {
	f := newHCFake(t)
	h := newTestHetznerCloud(t, f, nil)

	res, rec := recordToolCall(t, toolNamed(t, h.Tools(), "list"), map[string]any{"resource": "server"})
	if res.IsError {
		t.Fatalf("list: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// Each guard refuses with its own reason: the lifecycle switch, a protected
// resource, read_only, and the pass-through's confinement.
func TestHetznerCloud_GuardsAreRefusals(t *testing.T) {
	f := newHCFake(t)
	h := newTestHetznerCloud(t, f, func(c *config.Connection) { c.ProtectedResources = []string{"server:my-cell-*"} })
	tools := h.Tools()

	res, rec := recordToolCall(t, toolNamed(t, tools, "delete"), map[string]any{"resource": "ssh_key", "id": "42"})
	requireRefused(t, res, rec, telemetry.RefusedPolicy)

	res, rec = recordToolCall(t, toolNamed(t, tools, "update"), map[string]any{"resource": "server", "id": "my-cell-01", "body": map[string]any{"name": "x"}})
	requireRefused(t, res, rec, telemetry.RefusedProtected)

	// A write the registry does not know needs allow_lifecycle.
	res, rec = recordToolCall(t, toolNamed(t, tools, "api_request"), map[string]any{"method": "POST", "path": "/v1/unheard_of"})
	requireRefused(t, res, rec, telemetry.RefusedPolicy)

	res, rec = recordToolCall(t, toolNamed(t, tools, "api_request"), map[string]any{"method": "POST", "path": "/v1/../v2/servers"})
	requireRefused(t, res, rec, telemetry.RefusedPolicy)

	// With lifecycle on, an unknown write that names no resource cannot be
	// held against the protected list.
	open := newTestHetznerCloud(t, f, func(c *config.Connection) {
		c.AllowLifecycle = true
		c.ProtectedResources = []string{"server:my-cell-*"}
	})
	res, rec = recordToolCall(t, toolNamed(t, open.Tools(), "api_request"), map[string]any{"method": "POST", "path": "/v1/unheard_of"})
	requireRefused(t, res, rec, telemetry.RefusedProtected)

	// Read-only: the tool is not registered, and its handler refuses too.
	ro := newTestHetznerCloud(t, f, func(c *config.Connection) { c.ReadOnly = true })
	res, rec = recordToolCall(t, ToolDef{Tool: toolNamed(t, tools, "action").Tool, Handler: ro.handleAction, Access: AccessWrite},
		map[string]any{"resource": "server", "id": "2", "action": "poweron"})
	requireRefused(t, res, rec, telemetry.RefusedReadOnly)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		f.mu.Lock()
		for _, r := range f.requests {
			if r.Method == method {
				t.Errorf("a refused write reached the API: %s %s", r.Method, r.Path)
			}
		}
		f.mu.Unlock()
	}
}

// The pass-through reads the answer before it renders it; a file it writes is
// recorded on the call all the same, and a path in mux's own state directory
// is refused.
func TestHetznerCloud_OutputFile(t *testing.T) {
	state := useTestStateDir(t)
	f := newHCFake(t)
	h := newTestHetznerCloud(t, f, nil)
	apiGet := toolNamed(t, h.Tools(), "api_get")

	entries, restore := logging.Capture()
	defer restore()
	dest := filepath.Join(t.TempDir(), "servers.json")
	res, rec := recordToolCall(t, apiGet, map[string]any{"path": "/v1/servers", "output_file": dest})
	if res.IsError {
		t.Fatalf("api_get: %s", resultText(t, res))
	}
	var written *activity.Operation
	for i, op := range rec.Operations {
		if op.Kind == activity.KindFile {
			written = &rec.Operations[i]
		}
	}
	if written == nil || written.Target != dest || written.Bytes == 0 {
		t.Errorf("operations = %+v, want the file written", rec.Operations)
	}
	logged := 0
	for _, e := range entries() {
		if e.Component == "output" && e.Message == "file written" {
			logged++
		}
	}
	if logged != 1 {
		t.Errorf("%d \"file written\" records in the log, want one", logged)
	}

	res, rec = recordToolCall(t, apiGet, map[string]any{"path": "/v1/servers", "output_file": filepath.Join(state, "planted.jsonl")})
	requireRefused(t, res, rec, telemetry.RefusedPath)
}

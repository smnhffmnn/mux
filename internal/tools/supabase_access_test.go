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

func TestSupabase_ToolsDeclareAccess(t *testing.T) {
	f := newSBFake(t)
	requireAccess(t, newTestSupabase(t, f, nil).Tools(),
		"sql_query", "migrations_apply", "function_deploy", "function_delete", "secrets_set", "secrets_delete")
	// On a read-only connection sql_query remains: declared a write, and
	// narrowed by every call, which runs on the read-only endpoint.
	requireAccess(t, newTestSupabase(t, f, func(c *config.Connection) { c.ReadOnly = true }).Tools(), "sql_query")
}

func TestSupabase_CallIsRecorded(t *testing.T) {
	f := newSBFake(t)
	s := newTestSupabase(t, f, nil)

	res, rec := recordToolCall(t, toolNamed(t, s.Tools(), "project"), nil)
	if res.IsError {
		t.Fatalf("project: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// A statement on the read-only endpoint is a read, any other a write; the
// parameters are the statement's data and stay out of the record.
func TestSupabase_SQLAccess(t *testing.T) {
	f := newSBFake(t)
	s := newTestSupabase(t, f, nil)
	query := toolNamed(t, s.Tools(), "sql_query")

	_, rec := recordToolCall(t, query, map[string]any{"query": "select * from public.users where email = $1", "parameters": []any{"jane@example.com"}})
	if rec.Access != activity.AccessWrite {
		t.Errorf("sql_query: access %q", rec.Access)
	}
	if strings.Contains(string(rec.Arguments), "jane@example.com") {
		t.Errorf("the parameters were recorded: %s", rec.Arguments)
	}
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusCreated)

	_, rec = recordToolCall(t, query, map[string]any{"query": "select 1", "read_only": true})
	if rec.Access != activity.AccessRead {
		t.Errorf("sql_query read_only=true: access %q", rec.Access)
	}

	ro := newTestSupabase(t, f, func(c *config.Connection) { c.ReadOnly = true })
	res, rec := recordToolCall(t, toolNamed(t, ro.Tools(), "sql_query"), map[string]any{"query": "delete from public.users", "read_only": false})
	requireRefused(t, res, rec, telemetry.RefusedReadOnly)
}

func TestSupabase_SecretsAreNotRecorded(t *testing.T) {
	f := newSBFake(t)
	s := newTestSupabase(t, f, nil)
	set := toolNamed(t, s.Tools(), "secrets_set")

	res, rec := recordToolCall(t, set, map[string]any{"secrets": map[string]any{"OPENAI_API_KEY": "sk-live-0123456789abcdef"}})
	if res.IsError || rec.Access != activity.AccessWrite {
		t.Fatalf("secrets_set: access %q: %s", rec.Access, resultText(t, res))
	}
	if args := string(rec.Arguments); strings.Contains(args, "sk-live") || strings.Contains(args, "OPENAI_API_KEY") {
		t.Errorf("the secrets were recorded: %s", args)
	}

	// Supabase's own names are protected; a malformed name is merely wrong.
	res, rec = recordToolCall(t, set, map[string]any{"secrets": map[string]any{"SUPABASE_URL": "x"}})
	requireRefused(t, res, rec, telemetry.RefusedProtected)
	res, rec = recordToolCall(t, set, map[string]any{"secrets": map[string]any{"9LIVES": "x"}})
	if !res.IsError || rec.Outcome != activity.OutcomeError {
		t.Errorf("malformed name: outcome %q", rec.Outcome)
	}
	if n := f.count(http.MethodPost, "/secrets"); n != 1 {
		t.Errorf("%d secret writes reached the API, want the one that was allowed", n)
	}
}

// The local paths the tools take: a file that is not a dotenv file and a path
// in mux's own state directory are refused; a function's files written to an
// output_dir are recorded.
func TestSupabase_LocalPaths(t *testing.T) {
	state := useTestStateDir(t)
	f := newSBFake(t)
	s := newTestSupabase(t, f, nil)
	tools := s.Tools()

	key := filepath.Join(t.TempDir(), "id_rsa")
	if err := os.WriteFile(key, []byte("KEY=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, rec := recordToolCall(t, toolNamed(t, tools, "secrets_set"), map[string]any{"env_file": key})
	requireRefused(t, res, rec, telemetry.RefusedPath)

	planted := filepath.Join(state, "prod.env")
	if err := os.WriteFile(planted, []byte("KEY=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, rec = recordToolCall(t, toolNamed(t, tools, "secrets_set"), map[string]any{"env_file": planted})
	requireRefused(t, res, rec, telemetry.RefusedPath)

	// The state directory as a project root, and as a place to write to.
	writeTree(t, state, map[string]string{"supabase/functions/hook/index.ts": "export {}\n", "supabase/migrations/20260101000000_init.sql": "select 1;\n"})
	for tool, args := range map[string]map[string]any{
		"function_deploy":    {"path": state, "slug": "hook", "dry_run": true},
		"migrations_pending": {"path": state},
		"migrations_apply":   {"path": state, "dry_run": true},
		"function_get":       {"slug": "hook", "output_dir": state},
	} {
		res, rec := recordToolCall(t, toolNamed(t, tools, tool), args)
		requireRefused(t, res, rec, telemetry.RefusedPath)
		if !strings.Contains(resultText(t, res), "own directories") {
			t.Errorf("%s: %s", tool, resultText(t, res))
		}
	}
	if n := f.count(http.MethodPost, "/secrets") + f.count(http.MethodPost, "/functions/deploy"); n != 0 {
		t.Errorf("%d refused writes reached the API", n)
	}

	dir := filepath.Join(t.TempDir(), "out")
	res, rec = recordToolCall(t, toolNamed(t, tools, "function_get"), map[string]any{"slug": "hook", "output_dir": dir})
	// With a directory to write to, the call is a write.
	if res.IsError || rec.Access != activity.AccessWrite {
		t.Fatalf("function_get: access %q: %s", rec.Access, resultText(t, res))
	}
	files := 0
	for _, op := range rec.Operations {
		if op.Kind == activity.KindFile {
			files++
			if !strings.HasPrefix(op.Target, dir) || op.Bytes == 0 {
				t.Errorf("file operation = %+v", op)
			}
		}
	}
	if files == 0 {
		t.Errorf("no file written in the record: %+v", rec.Operations)
	}
}

// A dry run of a deploy or of migrations changes nothing and is recorded as
// a read.
func TestSupabase_DryRunReads(t *testing.T) {
	f := newSBFake(t)
	s := newTestSupabase(t, f, nil)
	root := t.TempDir()
	writeTree(t, root, map[string]string{"supabase/functions/hook/index.ts": "export {}\n", "supabase/migrations/20260101000000_init.sql": "select 1;\n"})

	for tool, args := range map[string]map[string]any{
		"function_deploy":  {"path": root, "slug": "hook", "dry_run": true},
		"migrations_apply": {"path": root, "dry_run": true},
	} {
		res, rec := recordToolCall(t, toolNamed(t, s.Tools(), tool), args)
		if res.IsError || rec.Access != activity.AccessRead {
			t.Errorf("%s dry run: access %q: %s", tool, rec.Access, resultText(t, res))
		}
	}
}

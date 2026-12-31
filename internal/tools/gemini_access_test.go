package tools

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// newTestGemini connects the type to a fake API that lists one model and
// answers every generation with a text and an image.
func newTestGemini(t *testing.T) (*Gemini, *int) {
	t.Helper()
	var generations int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"models":[{"name":"models/m","displayName":"M"}]}`))
			return
		}
		generations++
		image := base64.StdEncoding.EncodeToString([]byte("not a png"))
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"done"},{"inlineData":{"mimeType":"image/png","data":"` + image + `"}}]}}]}`))
	}))
	t.Cleanup(srv.Close)
	g, err := NewGemini(config.Connection{URL: srv.URL, Token: "k"}, nil)
	if err != nil {
		t.Fatalf("NewGemini: %v", err)
	}
	return g, &generations
}

func TestGemini_AccessAndRecord(t *testing.T) {
	g, _ := newTestGemini(t)
	requireAccess(t, g.Tools(), "generate")

	res, rec := recordToolCall(t, toolNamed(t, g.Tools(), "list_models"), nil)
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("list_models: %q, access %q", resultText(t, res), rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// An image written under output_dir is a file an agent left on the machine
// running mux: it is in the record of the call and in the log.
func TestGemini_ImagesWrittenAreRecorded(t *testing.T) {
	g, _ := newTestGemini(t)
	entries, restore := logging.Capture()
	defer restore()
	dir := filepath.Join(t.TempDir(), "out")

	res, rec := recordToolCall(t, toolNamed(t, g.Tools(), "generate"), map[string]any{
		"model": "m", "prompt": "a red square", "output_dir": dir,
	})
	if res.IsError {
		t.Fatal(resultText(t, res))
	}
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusOK)
	if strings.Contains(string(rec.Arguments), "red square") {
		t.Errorf("the prompt was recorded: %s", rec.Arguments)
	}

	written, err := filepath.Glob(filepath.Join(dir, "*.png"))
	if err != nil || len(written) != 1 {
		t.Fatalf("images in output_dir: %v (%v), want one", written, err)
	}
	var file *activity.Operation
	for i, op := range rec.Operations {
		if op.Kind == activity.KindFile {
			file = &rec.Operations[i]
		}
	}
	if file == nil || file.Target != written[0] || file.Bytes != int64(len("not a png")) {
		t.Errorf("file operation = %+v, want %s with %d bytes", file, written[0], len("not a png"))
	}
	var logged int
	for _, e := range entries() {
		if e.Component != "output" || e.Message != "file written" {
			continue
		}
		logged++
		if path, _ := e.Attr("path"); path != written[0] {
			t.Errorf("logged path = %v, want %s", path, written[0])
		}
		if n, _ := e.Attr("bytes"); n != int64(len("not a png")) {
			t.Errorf("logged bytes = %v (%T)", n, n)
		}
	}
	if logged != 1 {
		t.Errorf("%d \"file written\" records in the log, want one", logged)
	}
}

// Neither an image read from mux's state directory nor one written into it,
// and no generation is paid for to find that out.
func TestGemini_StateDirectoryIsRefused(t *testing.T) {
	state := useTestStateDir(t)
	journal := filepath.Join(state, "activity.jsonl")
	if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, generations := newTestGemini(t)
	generate := toolNamed(t, g.Tools(), "generate")

	res, rec := recordToolCall(t, generate, map[string]any{"model": "m", "prompt": "describe", "images": journal})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if text := resultText(t, res); !strings.Contains(text, "images") || !strings.Contains(text, "own directories") {
		t.Errorf("images: %q", text)
	}

	res, rec = recordToolCall(t, generate, map[string]any{"model": "m", "prompt": "draw", "output_dir": filepath.Join(state, "images")})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if text := resultText(t, res); !strings.Contains(text, "output_dir") || !strings.Contains(text, "own directories") {
		t.Errorf("output_dir: %q", text)
	}
	if *generations != 0 {
		t.Errorf("%d generations were requested", *generations)
	}
}

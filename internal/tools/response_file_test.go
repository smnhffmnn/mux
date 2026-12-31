package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// savedPath extracts the file path a save-to-file result reports.
func savedPath(t *testing.T, text string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if p, ok := strings.CutPrefix(line, "Saved to: "); ok {
			return strings.TrimSpace(p)
		}
	}
	t.Fatalf("no %q line in result:\n%s", "Saved to: ", text)
	return ""
}

func responseWithBody(contentType string, body []byte) *http.Response {
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	if contentType != "" {
		resp.Header.Set("Content-Type", contentType)
	}
	return resp
}

func TestValidateOutputFile(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "taken.mp3")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	if _, err := validateOutputFile(context.Background(), "relative/path.mp3"); err == nil {
		t.Error("relative path should be rejected before the request is sent")
	}
	if _, err := validateOutputFile(context.Background(), existing); err == nil {
		t.Error("existing file should be rejected before the request is sent")
	}
	fresh := filepath.Join(t.TempDir(), "sub", "new.mp3")
	got, err := validateOutputFile(context.Background(), fresh)
	if err != nil {
		t.Errorf("fresh path rejected: %v", err)
	}
	if got != fresh {
		t.Errorf("cleaned path = %q, want %q", got, fresh)
	}
}

func TestSniffContentType(t *testing.T) {
	mp3 := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), bytes.Repeat([]byte{0x11}, 600)...)

	cases := []struct {
		name        string
		contentType string
		body        []byte
		want        string
	}{
		{"declared type wins", "audio/mpeg", []byte(`{"not":"audio"}`), "audio/mpeg"},
		{"sniffs mp3", "", mp3, "audio/mpeg"},
		{"sniffs text", "", []byte(`{"ok":true}`), "text/plain; charset=utf-8"},
		{"empty body", "", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := responseWithBody(tc.contentType, tc.body)
			if got := sniffContentType(resp); got != tc.want {
				t.Errorf("sniffContentType() = %q, want %q", got, tc.want)
			}
			// Whatever was peeked must still be readable.
			rest, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body after sniff: %v", err)
			}
			if !bytes.Equal(rest, tc.body) {
				t.Errorf("body after sniff = %d bytes, want %d", len(rest), len(tc.body))
			}
		})
	}
}

func TestBinaryResponseExt(t *testing.T) {
	cases := []struct {
		contentType string
		wantExt     string
		wantBinary  bool
	}{
		{"audio/mpeg", ".mp3", true},
		{"audio/mpeg; charset=utf-8", ".mp3", true},
		{"AUDIO/MPEG", ".mp3", true},
		{"audio/ogg", ".ogg", true},
		{"audio/x-wav", ".wav", true},
		{"audio/webm", ".webm", true},
		{"application/octet-stream", ".bin", true},
		{"audio/../../etc/passwd", ".bin", true},
		{"application/json", "", false},
		{"application/json; charset=utf-8", "", false},
		// Broken parameter: the media type still parses and must stay textual.
		{`application/json; charset="utf-8`, "", false},
		{"application/json; boundary", "", false},
		{"application/x-ndjson", "", false},
		{"application/yaml", "", false},
		{"application/problem+json", "", false},
		{"text/plain", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		ext, binary := binaryResponseExt(tc.contentType)
		if binary != tc.wantBinary || ext != tc.wantExt {
			t.Errorf("binaryResponseExt(%q) = (%q, %v), want (%q, %v)",
				tc.contentType, ext, binary, tc.wantExt, tc.wantBinary)
		}
	}
}

// fileRecords captures the log for the test and returns a function that
// reports the files recorded as written since: "<path> <bytes>" each.
func fileRecords(t *testing.T) func() []string {
	t.Helper()
	entries, restore := logging.Capture()
	t.Cleanup(restore)
	return func() []string {
		var out []string
		for _, e := range entries() {
			if e.Component != "output" || e.Message != "file written" {
				continue
			}
			path, _ := e.Attr("path")
			n, _ := e.Attr("bytes")
			out = append(out, fmt.Sprintf("%v %v", path, n))
		}
		return out
	}
}

// failingReader yields some bytes and then an error, like a body that breaks
// off mid-transfer.
type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errors.New("connection reset")
}

func TestWriteOutputFile(t *testing.T) {
	written := fileRecords(t)
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	dir := t.TempDir()
	dest := filepath.Join(dir, "new", "report.pdf")
	broken := filepath.Join(dir, "broken.bin")

	// The calls run inside a tool call, as they do in a handler.
	telemetry.CallTool(context.Background(), "t_write", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// A new file in a directory that does not exist yet.
		path, n, err := writeOutputFile(ctx, dest, strings.NewReader("content"))
		if err != nil || path != dest || n != 7 {
			t.Fatalf("writeOutputFile = %q, %d, %v", path, n, err)
		}
		if got, _ := os.ReadFile(dest); string(got) != "content" {
			t.Fatalf("file holds %q", got)
		}

		// The write itself refuses an existing file — the early check in
		// validateOutputFile may be seconds old by now.
		if _, _, err := writeOutputFile(ctx, dest, strings.NewReader("other")); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("an existing file must be refused, got %v", err)
		}
		if got, _ := os.ReadFile(dest); string(got) != "content" {
			t.Errorf("the existing file was changed: %q", got)
		}

		// A source that breaks off leaves no half-written file behind, so
		// a retry with the same path is not blocked.
		if _, _, err := writeOutputFile(ctx, broken, &failingReader{}); err == nil || !strings.Contains(err.Error(), "write file") {
			t.Fatalf("a failing source must be an error, got %v", err)
		}
		if _, err := os.Stat(broken); err == nil {
			t.Errorf("the half-written file was left behind")
		}

		if _, _, err := writeOutputFile(ctx, "relative.txt", strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "absolute path") {
			t.Fatalf("a relative path must be refused, got %v", err)
		}
		return mcp.NewToolResultText("done"), nil
	}, nil)

	// One file was written: one line in the log, one operation of the call.
	if got := written(); len(got) != 1 || got[0] != dest+" 7" {
		t.Errorf("log = %q, want one record for %s", got, dest)
	}
	calls, _ := store.Query(activity.Filter{}, 10)
	if len(calls) != 1 || len(calls[0].Operations) != 1 {
		t.Fatalf("activity = %+v", calls)
	}
	if op := calls[0].Operations[0]; op.Kind != activity.KindFile || op.Target != dest || op.Bytes != 7 {
		t.Errorf("operation = %+v", op)
	}
}

// A tool may write wherever mux may — except into mux's own state directory,
// where a written file could pass for a record of the journal.
func TestOutputFileInTheStateDirectoryIsRefused(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.MkdirAll(config.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	target := filepath.Join(config.StateDir(), "activity.jsonl.3")

	if _, err := validateOutputFile(context.Background(), target); err == nil || !strings.Contains(err.Error(), "own directories") {
		t.Errorf("validateOutputFile accepted %s: %v", target, err)
	}
	res, _ := telemetry.CallTool(context.Background(), "t_forge", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if _, _, err := writeOutputFile(ctx, target, strings.NewReader("{}")); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("written"), nil
	}, nil)
	if !res.IsError {
		t.Fatal("a file was written into the state directory")
	}
	if _, err := os.Stat(target); err == nil {
		t.Errorf("%s exists", target)
	}
	calls, _ := store.Query(activity.Filter{}, 10)
	if len(calls) != 1 || calls[0].Outcome != activity.OutcomeRefused || calls[0].Refusal != telemetry.RefusedPath {
		t.Errorf("activity = %+v", calls)
	}
	// Next to the state directory is as free as anywhere else.
	if _, err := validateOutputFile(context.Background(), filepath.Join(state, "elsewhere.txt")); err != nil {
		t.Errorf("a path outside the state directory was refused: %v", err)
	}
}

// The rule holds for the file itself, under whatever name it is reached: a
// hard link elsewhere, a link to a directory inside, a file that is yet to
// be created below such a link.
func TestOwnFilesAreRecognizedThroughLinks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, dir := range []string{config.StateDir(), filepath.Join(config.StateDir(), "blobs"), config.Dir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	journal := filepath.Join(config.StateDir(), "activity.jsonl")
	secrets := filepath.Join(config.Dir(), "secrets.toml")
	for _, f := range []string{journal, secrets} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	elsewhere := t.TempDir()

	hard := filepath.Join(elsewhere, "innocent.txt")
	if err := os.Link(journal, hard); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	soft := filepath.Join(elsewhere, "link-to-secrets")
	if err := os.Symlink(secrets, soft); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	dirLink := filepath.Join(elsewhere, "dir")
	if err := os.Symlink(filepath.Join(config.StateDir(), "blobs"), dirLink); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		journal, secrets, hard, soft,
		filepath.Join(config.Dir(), "config.toml"),             // not there yet
		filepath.Join(dirLink, "new-file"),                     // not there yet, below a link
		filepath.Join(config.StateDir(), "..", "mux", "x.log"), // by a detour
	} {
		if !insideOwnFiles(path) {
			t.Errorf("%s is not recognized as one of mux's own files", path)
		}
	}
	for _, path := range []string{
		filepath.Join(elsewhere, "report.txt"),
		filepath.Join(defaultOutputDir(), "result.json"), // where results go by default
	} {
		if insideOwnFiles(path) {
			t.Errorf("%s is taken for one of mux's own files", path)
		}
	}
}

// The rule for mux's own directories holds where they do not exist yet, for
// a configuration loaded from elsewhere, and leaves the output directory
// usable where state and configuration share a directory.
func TestOwnDirectoriesThatDoNotExistYetAndTheSharedOne(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	// Nothing exists: the first file in either directory is not a tool's.
	for _, p := range []string{
		filepath.Join(config.Dir(), "config.toml"),
		filepath.Join(config.StateDir(), "activity.jsonl"),
	} {
		if !insideOwnFiles(p) {
			t.Errorf("%s is not taken for one of mux's own files", p)
		}
	}
	if insideOwnFiles(filepath.Join(root, "elsewhere", "report.pdf")) {
		t.Error("a file elsewhere is taken for one of mux's own")
	}

	// One directory for both: results stay usable, the rest stays closed.
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "cfg"))
	if p := filepath.Join(defaultOutputDir(), "r.bin"); insideOwnFiles(p) {
		t.Errorf("%s, in the output directory, is refused", p)
	}
	if p := filepath.Join(config.StateDir(), "activity.jsonl"); !insideOwnFiles(p) {
		t.Errorf("%s is not refused", p)
	}
}

// The rule for mux's own directories holds for a path in another case, for
// a hard link and for a configuration given by a relative path.
func TestOwnDirectoriesByAnotherCaseByHardLinkAndByRelativeConfig(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))

	// Before the directory exists it is protected under any case of its
	// name — on a file system that ignores case, "MUX" would become it —
	// and so is the directory itself.
	dir := config.Dir()
	other := filepath.Join(filepath.Dir(dir), strings.ToUpper(filepath.Base(dir)))
	for _, p := range []string{filepath.Join(other, "config.toml"), dir, other} {
		if !insideOwnFiles(p) {
			t.Errorf("%s is not taken for one of mux's own files", p)
		}
	}

	// A hard link to the journal is the journal, also in the output
	// directory.
	state := config.StateDir()
	out := defaultOutputDir()
	for _, d := range []string{state, out} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	journal := filepath.Join(state, "activity.jsonl")
	if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(out, "hard")
	if err := os.Link(journal, link); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	if !insideOwnFiles(link) {
		t.Error("a hard link to the journal in the output directory is not refused")
	}
	if insideOwnFiles(filepath.Join(out, "result.bin")) {
		t.Error("a file of the output directory is refused")
	}

	// A configuration named by a relative path that is not there yet.
	t.Chdir(root)
	if _, err := config.Load("rel.toml"); err != nil {
		t.Fatal(err)
	}
	if got := config.LoadedPath(); got != filepath.Join(root, "rel.toml") {
		t.Fatalf("LoadedPath = %q", got)
	}
	if !insideOwnFiles(filepath.Join(root, "rel.toml")) {
		t.Error("the configuration that the next start loads is not refused")
	}
}

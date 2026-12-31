package logging

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/journal"
)

type nilError struct{}

func (e *nilError) Error() string { return e.missing() }
func (e *nilError) missing() string {
	var p *struct{ s string }
	return p.s
}

// A record must not be what brings its caller down: values that panic when
// asked what they are get written as what they are.
func TestValuesThatCannotSayWhatTheyAreDoNotPanic(t *testing.T) {
	reset(t)
	path, err := Setup(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	logger := For("test")
	var u *url.URL
	var e *nilError
	logger.Info("nil stringer", "url", u)
	logger.Info("nil error", Err(e))
	logger.Info("nil error as a value", "cause", error(e))
	logger.Info("an error with a credential", Err(errors.New(`Get "https://user:hunter2@example.com/x?key=abc": refused`)))

	entries := readLog(t, path)
	if len(entries) != 4 {
		t.Fatalf("%d records, want 4", len(entries))
	}
	text := entries[3].Text(TextOptions{})
	if strings.Contains(text, "hunter2") || strings.Contains(text, "abc") || !strings.Contains(text, "example.com/x") {
		t.Errorf("error text in the log: %s", text)
	}
}

// A record is one line of a bounded file. One that would not fit is written
// without its attributes, not dropped.
func TestARecordTooLongForALineIsWrittenWithoutItsAttributes(t *testing.T) {
	reset(t)
	path, err := Setup(Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	logger := For("test")

	list := make([]string, 5000)
	for i := range list {
		list[i] = strings.Repeat("r", 400)
	}
	logger.Info("long list", "recipients", list)

	control := strings.Repeat("\x01", maxValue)
	logger.Info("values that grow when encoded", "a", control, "b", control, "c", control, "d", control, "e", control, "f", control)

	entries := readLog(t, path)
	if len(entries) != 2 {
		t.Fatalf("%d records in the file, want 2", len(entries))
	}
	for _, e := range entries {
		if e.Message == "long list" {
			got, _ := e.Attr("recipients")
			if items, ok := got.([]any); !ok || len(items) != maxListItems+1 {
				t.Errorf("list = %T with %d items", got, len(items))
			}
		}
		if e.Message == "values that grow when encoded" {
			if _, ok := e.Attr("attributes_dropped"); !ok {
				t.Errorf("attributes = %v", e.Attrs)
			}
		}
	}
}

// The limits of the file come with the configuration. The records written
// before it is read must not rotate a file by a limit that is not its own.
func TestTheFirstRecordsDoNotRotateByTheDefault(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	big := strings.Repeat(`{"time":"2026-01-01T00:00:00Z","level":"INFO","msg":"old"}`+"\n", 1+journal.DefaultMaxSize/58)
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	For("mux").Info("starting")
	if _, err := os.Stat(journal.Generation(path, 1)); err == nil {
		t.Fatal("the log was rotated before its limits were known")
	}
	Configure(Settings{Journal: journal.Options{MaxSize: 50 * 1024 * 1024}})
	For("mux").Info("configured")
	if _, err := os.Stat(journal.Generation(path, 1)); err == nil {
		t.Fatal("the log was rotated below its configured limit")
	}
}

// The old text log is moved aside once. A legacy file that is there already
// is the old log; nothing replaces it.
func TestTheLegacyLogIsNeverReplaced(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	path, legacy := filepath.Join(dir, FileName), filepath.Join(dir, LegacyFileName)
	if err := os.WriteFile(legacy, []byte("the original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("2026/01/02 15:03:11 [4409] [mux] a later text line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(legacy); string(b) != "the original\n" {
		t.Errorf("legacy file = %q", b)
	}
}

package blob

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/smnhffmnn/mux/internal/logging"
)

// records returns the records of the blob store with the given message.
func records(entries []logging.Entry, message string) []logging.Entry {
	return recordsOf(entries, "blob", message)
}

func recordsOf(entries []logging.Entry, component, message string) []logging.Entry {
	var out []logging.Entry
	for _, e := range entries {
		if e.Component == component && e.Message == message {
			out = append(out, e)
		}
	}
	return out
}

func wantAttr(t *testing.T, e logging.Entry, key string, want any) {
	t.Helper()
	if got, ok := e.Attr(key); !ok || got != want {
		t.Errorf("%q: %s = %v (%T, present %v), want %v (%T)", e.Message, key, got, got, ok, want, want)
	}
}

func TestStoreLogsWhatHappensToABlob(t *testing.T) {
	s, c := newTestStore(t, Options{TTL: time.Minute})
	entries, restore := logging.Capture()
	defer restore()

	file, err := s.Put(strings.NewReader("hello"), Meta{Name: "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	tree, err := s.PutTree(bytes.NewReader(tarArchive(t, true, []entry{{name: "dir/b.txt", body: "tree"}})), Meta{})
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.Put(strings.NewReader("x"), Meta{})
	if err != nil {
		t.Fatal(err)
	}

	s.Delete(file.ID)
	s.Delete(file.ID) // already gone: nothing happens, nothing is logged
	s.Consume(tree.ID)
	c.t = c.t.Add(time.Minute)
	s.Sweep()

	got := entries()
	stored := records(got, "blob stored")
	if len(stored) != 3 {
		t.Fatalf("%d records of a stored blob, want 3", len(stored))
	}
	for _, e := range stored {
		if e.Level != slog.LevelDebug {
			t.Errorf("blob stored: level = %v, want debug", e.Level)
		}
	}
	wantAttr(t, stored[0], "id", file.ID)
	wantAttr(t, stored[0], "bytes", int64(5))
	wantAttr(t, stored[0], "name", "a.txt")
	if _, ok := stored[0].Attr("tree"); ok {
		t.Error("a file blob is not marked as a tree")
	}
	wantAttr(t, stored[1], "id", tree.ID)
	wantAttr(t, stored[1], "bytes", int64(4))
	wantAttr(t, stored[1], "tree", true)
	if _, ok := stored[1].Attr("name"); ok {
		t.Error("a blob stored without a name carries no name")
	}

	deleted := records(got, "blob deleted")
	if len(deleted) != 3 {
		t.Fatalf("%d records of a deleted blob, want 3", len(deleted))
	}
	for i, want := range []struct{ id, reason string }{
		{file.ID, "deleted"},
		{tree.ID, "consumed"},
		{old.ID, "expired"},
	} {
		if deleted[i].Level != slog.LevelDebug {
			t.Errorf("blob deleted: level = %v, want debug", deleted[i].Level)
		}
		wantAttr(t, deleted[i], "id", want.id)
		wantAttr(t, deleted[i], "reason", want.reason)
	}
}

func TestEvictionIsLogged(t *testing.T) {
	s, c := newTestStore(t, Options{MaxTotal: 1000, MaxBlob: 1000})
	entries, restore := logging.Capture()
	defer restore()

	var ids []string
	for i := 0; i < 3; i++ {
		info, err := s.Put(bytes.NewReader(make([]byte, 400)), Meta{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, info.ID)
		c.t = c.t.Add(time.Second)
	}

	got := entries()
	evicted := records(got, "blobs evicted to make room")
	if len(evicted) != 1 {
		t.Fatalf("%d eviction records, want 1", len(evicted))
	}
	if evicted[0].Level != slog.LevelInfo {
		t.Errorf("level = %v, want info", evicted[0].Level)
	}
	wantAttr(t, evicted[0], "count", int64(1))
	wantAttr(t, evicted[0], "bytes", int64(400))

	deleted := records(got, "blob deleted")
	if len(deleted) != 1 {
		t.Fatalf("%d records of a deleted blob, want 1", len(deleted))
	}
	wantAttr(t, deleted[0], "id", ids[0])
	wantAttr(t, deleted[0], "reason", "evicted")
}

func TestBlobThatCannotBeRemovedIsLogged(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the process cannot write to")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "gone-0123")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	entries, restore := logging.Capture()
	defer restore()

	reap([]removed{{id: "0123", path: path, reason: reasonExpired}})

	got := records(entries(), "could not remove a deleted blob from disk")
	if len(got) != 1 {
		t.Fatalf("%d records, want 1", len(got))
	}
	if got[0].Level != slog.LevelWarn {
		t.Errorf("level = %v, want warn", got[0].Level)
	}
	wantAttr(t, got[0], "id", "0123")
	wantAttr(t, got[0], "path", path)
	if msg, ok := got[0].Attr("err"); !ok || msg == "" {
		t.Errorf("err = %v (present %v), want the cause", msg, ok)
	}
}

func TestGuardLogsARefusedRequest(t *testing.T) {
	_, srv := newServer(t, Options{})
	cases := []struct {
		name   string
		header map[string]string
		host   string
		reason string // empty: the request passes
	}{
		{"plain curl", nil, "", ""},
		{"rebound host", nil, "attacker.example:7700", "host is not loopback"},
		{"cross-site origin", map[string]string{"Origin": "https://evil.example"}, "", "cross-site origin"},
		{"cross-site fetch", map[string]string{"Sec-Fetch-Site": "cross-site"}, "", "cross-site fetch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entries, restore := logging.Capture()
			defer restore()
			// Each case is the first refusal in a while.
			resetRefusals()

			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/blob?name=secret.txt", nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			do(t, req)

			// The guard stands in front of routes of several packages and
			// speaks for the listener.
			got := recordsOf(entries(), "mux", "request refused")
			if tc.reason == "" {
				if len(got) != 0 {
					t.Fatalf("a request that passes the guard logged %d refusals", len(got))
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("%d refusal records, want 1", len(got))
			}
			if got[0].Level != slog.LevelWarn {
				t.Errorf("level = %v, want warn", got[0].Level)
			}
			wantAttr(t, got[0], "reason", tc.reason)
			wantAttr(t, got[0], "method", http.MethodGet)
			wantAttr(t, got[0], "path", "/blob")
			// Nothing of the request beyond method and path: no query, no
			// header value, no host.
			for _, a := range got[0].Attrs {
				for _, foreign := range []string{"secret.txt", "evil.example", "attacker.example"} {
					if strings.Contains(fmt.Sprint(a.Value), foreign) {
						t.Errorf("attribute %s carries %q from the request", a.Key, foreign)
					}
				}
			}
		})
	}
}

// A page can send refused requests by the thousand. They are counted, not
// logged one by one: the log holds more than the last minute of a flood.
func TestRefusedRequestsDoNotFloodTheLog(t *testing.T) {
	entries, restore := logging.Capture()
	defer restore()
	resetRefusals()

	guarded := Guard(func(http.ResponseWriter, *http.Request) { t.Error("a refused request was served") })
	for i := 0; i < 500; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7700/audit/"+strings.Repeat("A", 8000), nil)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		guarded(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("request %d = %d", i, rec.Code)
		}
	}
	got := recordsOf(entries(), "mux", "request refused")
	if len(got) != 1 {
		t.Fatalf("%d records for 500 refused requests, want 1", len(got))
	}
	if path, _ := got[0].Attr("path"); len(path.(string)) > maxLoggedPath+8 {
		t.Errorf("a path of %d bytes was logged", len(path.(string)))
	}
	refusals.mu.Lock()
	counted := refusals.byRule["cross-site fetch"].since
	refusals.mu.Unlock()
	if counted != 499 {
		t.Errorf("%d refusals counted for the next report, want 499", counted)
	}

	// Another rule is another matter: it is not hidden behind the flood.
	req := httptest.NewRequest(http.MethodGet, "http://attacker.example:7700/audit/ssh", nil)
	guarded(httptest.NewRecorder(), req)
	got = recordsOf(entries(), "mux", "request refused")
	if len(got) != 2 {
		t.Fatalf("%d records after a refusal for another reason, want 2", len(got))
	}
	if reason, _ := got[1].Attr("reason"); reason != "host is not loopback" {
		t.Errorf("reason = %v", reason)
	}

	// After its minute the rule reports again, and says how many it kept
	// to itself — also when the clock of the machine was set back.
	refusals.mu.Lock()
	refusals.byRule["cross-site fetch"].last = time.Now().Add(-2 * time.Minute)
	refusals.mu.Unlock()
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7700/audit/ssh", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	guarded(httptest.NewRecorder(), req)
	got = recordsOf(entries(), "mux", "request refused")
	if len(got) != 3 {
		t.Fatalf("%d records after the minute, want 3", len(got))
	}
	if more, _ := got[2].Attr("more_since_last_report"); fmt.Sprint(more) != "499" {
		t.Errorf("more_since_last_report = %v", more)
	}
}

// resetRefusals makes the next refusal of every rule the first in a while.
func resetRefusals() {
	refusals.mu.Lock()
	refusals.byRule = nil
	refusals.mu.Unlock()
}

// /mcp answers a client under whatever name it reached the listener, and
// not a page from another site.
func TestPageGuardStopsAPageAndNotAClient(t *testing.T) {
	resetRefusals()
	served := 0
	h := PageGuard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
	do := func(host string, header ...string) int {
		req := httptest.NewRequest(http.MethodPost, "http://"+host+"/mcp", nil)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		name   string
		host   string
		header []string
		want   int
	}{
		{"a client on loopback", "127.0.0.1:7700", nil, 200},
		{"a client from a container", "host.docker.internal:7700", nil, 200},
		{"a local web app", "localhost:7700", []string{"Origin", "http://localhost:3000"}, 200},
		// As a browser sends it: the same site by name, another by address.
		{"a local web app, same site", "localhost:7700", []string{"Origin", "http://localhost:3000", "Sec-Fetch-Site", "same-site"}, 200},
		{"a local web app, by address", "127.0.0.1:7700", []string{"Origin", "http://localhost:3000", "Sec-Fetch-Site", "cross-site"}, 200},
		{"a browser extension", "127.0.0.1:7700", []string{"Origin", "chrome-extension://abcdefgh"}, 403},
		{"a page rebound to the listener", "evil.example:7700", []string{"Origin", "http://evil.example:7700"}, 403},
		{"a page from another site", "127.0.0.1:7700", []string{"Origin", "https://evil.example"}, 403},
		{"a cross-site fetch", "127.0.0.1:7700", []string{"Sec-Fetch-Site", "cross-site"}, 403},
	} {
		if got := do(tc.host, tc.header...); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if served != 5 {
		t.Errorf("%d requests served, want 5", served)
	}
}

package tools

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

func TestMeilisearch_AccessAndRecord(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hits":[{"title":"A","path":"a.md","content":"text"}]}`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	m, err := NewMeilisearch(config.Connection{Host: u.Hostname(), Port: port, Database: "docs"}, nil)
	if err != nil {
		t.Fatalf("NewMeilisearch: %v", err)
	}
	// Both tools send a POST, and both only read: a search is a POST in
	// Meilisearch's API.
	requireAccess(t, m.Tools())

	res, rec := recordToolCall(t, toolNamed(t, m.Tools(), "read"), map[string]any{"path": "a.md"})
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("read: %q, access %q", resultText(t, res), rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusOK)
}

package tools

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

func TestBrave_AccessAndRecord(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"web":{"results":[]}}`))
	}))
	defer srv.Close()
	b, err := NewBrave(config.Connection{URL: srv.URL, Token: "k"}, nil)
	if err != nil {
		t.Fatalf("NewBrave: %v", err)
	}
	requireAccess(t, b.Tools())

	res, rec := recordToolCall(t, toolNamed(t, b.Tools(), "web_search"), map[string]any{"query": "where does alice live"})
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("web_search: %q, access %q", resultText(t, res), rec.Access)
	}
	// The search terms travel in the query string: the recorded URL names the
	// parameter and not its value.
	op := requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
	if strings.Contains(op.Detail, "alice") || !strings.Contains(op.Detail, "q=") {
		t.Errorf("recorded URL = %q", op.Detail)
	}
}

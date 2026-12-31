package tools

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

func TestYouTrackAgile_AccessAndRecord(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"1","name":"Sprint 1"}`))
	}))
	defer srv.Close()
	y, err := NewYouTrackAgile(config.Connection{URL: srv.URL, Token: "k", Database: "board"}, nil)
	if err != nil {
		t.Fatalf("NewYouTrackAgile: %v", err)
	}
	requireAccess(t, y.Tools())

	res, rec := recordToolCall(t, toolNamed(t, y.Tools(), "get_current_sprint"), nil)
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("get_current_sprint: %q, access %q", resultText(t, res), rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

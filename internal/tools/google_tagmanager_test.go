package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

// newTestGTM connects the type to a fake Tag Manager API that answers like
// Google's: 403 unless the sign-in asked for the scope the method needs.
func newTestGTM(t *testing.T) (*GoogleTagManager, *[]string) {
	t.Helper()
	const auth = "https://www.googleapis.com/auth/tagmanager."
	google := newFakeGoogle(t)
	var calls []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		need := "edit.containers"
		switch {
		case strings.HasSuffix(r.URL.Path, ":create_version"):
			need = "edit.containerversions"
		case strings.HasSuffix(r.URL.Path, ":publish"):
			need = "publish"
		}
		if !slices.Contains(strings.Fields(google.scopes[len(google.scopes)-1]), auth+need) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"Request had insufficient authentication scopes."}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(api.Close)
	g, err := NewGoogleTagManager(config.Connection{Name: "gtm", Type: config.TypeGoogleTagManager, Token: google.keyFile()}, nil)
	if err != nil {
		t.Fatalf("NewGoogleTagManager: %v", err)
	}
	g.baseURL = api.URL
	return g, &calls
}

func TestGTM_EveryToolHasItsScope(t *testing.T) {
	g, calls := newTestGTM(t)
	const ws = "accounts/1/containers/2/workspaces/3"
	args := map[string]any{
		"account_id": "1", "container_path": "accounts/1/containers/2", "workspace_path": ws,
		"tag_path": ws + "/tags/4", "version_path": "accounts/1/containers/2/versions/5",
		"tag_body": "{}", "trigger_body": "{}", "variable_body": "{}", "name": "v1",
	}
	for _, td := range g.Tools() {
		res, err := td.Handler(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
		if err != nil || res.IsError {
			t.Errorf("%s: %v %+v", td.Tool.Name, err, res)
		}
	}
	if !slices.Contains(*calls, "POST /"+ws+":create_version") {
		t.Errorf("create_version was not called: %v", *calls)
	}
}

func TestGTM_RejectedTokenIsReplaced(t *testing.T) {
	g, _ := newTestGTM(t)
	var tokens []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer api.Close()
	g.baseURL = api.URL
	for range 2 {
		if _, _, err := g.doGTM(context.Background(), http.MethodGet, "accounts", nil); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"Bearer access-1", "Bearer access-2"}; !slices.Equal(tokens, want) {
		t.Errorf("tokens = %v, want %v", tokens, want)
	}
}

// The connection test used to report every failure except an HTTP 401 as
// "Connected".
func TestGTM_ProbeReportsFailures(t *testing.T) {
	g, _ := newTestGTM(t)
	if account, err := g.Probe(context.Background()); err != nil || account != testGoogleEmail {
		t.Errorf("Probe = %q, %v", account, err)
	}

	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer forbidden.Close()
	g.baseURL = forbidden.URL
	if _, err := g.Probe(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("Probe on HTTP 403: err = %v", err)
	}
}

func TestGTM_AccessAndRecord(t *testing.T) {
	g, _ := newTestGTM(t)
	requireAccess(t, g.Tools(), "create_tag", "update_tag", "delete_tag", "create_trigger", "create_variable", "create_version", "publish_version")

	// The first call signs in: the sign-in is a request of that call like the
	// one to the API.
	res, rec := recordToolCall(t, toolNamed(t, g.Tools(), "list_accounts"), nil)
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("list_accounts: %q, access %q", resultText(t, res), rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusOK)
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)

	_, rec = recordToolCall(t, toolNamed(t, g.Tools(), "delete_tag"), map[string]any{"tag_path": "accounts/1/containers/2/workspaces/3/tags/4"})
	requireHTTPOperation(t, rec, http.MethodDelete, http.StatusOK)
	if rec.Access != activity.AccessWrite || len(rec.Operations) != 1 {
		t.Errorf("delete_tag: access %q, %d operations (the token is still good)", rec.Access, len(rec.Operations))
	}
}

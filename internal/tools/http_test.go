package tools

import (
	"context"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestHTTP_CustomHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h, err := NewHTTP(config.Connection{
		Type:  config.TypeHTTP,
		URL:   srv.URL,
		Token: "secret-token",
		Headers: map[string]string{
			"Notion-Version": "2022-06-28",
			"Accept":         "application/vnd.custom+json", // overrides the default
			"Authorization":  "should-lose",                 // token header must win
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}

	req := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Arguments: map[string]any{"path": "/v1/users/me"},
	}}
	res, err := h.handleGet(context.Background(), req)
	if err != nil {
		t.Fatalf("handleGet: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success, got error: %+v", res)
	}

	if v := got.Get("Notion-Version"); v != "2022-06-28" {
		t.Errorf("Notion-Version = %q, want 2022-06-28", v)
	}
	if v := got.Get("Accept"); v != "application/vnd.custom+json" {
		t.Errorf("Accept = %q, want custom override", v)
	}
	if v := got.Get("Authorization"); v != "Bearer secret-token" {
		t.Errorf("Authorization = %q, want vault-managed token to win", v)
	}
}

func TestHTTP_BasicScheme(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h, err := NewHTTP(config.Connection{
		Type:        config.TypeHTTP,
		URL:         srv.URL,
		Token:       "mytoken",
		TokenScheme: "basic",
		BasicSuffix: "token", // Graylog idiom: token is the username, password is "token"
	}, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}

	req := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Arguments: map[string]any{"path": "/ping"},
	}}
	if _, err := h.handleGet(context.Background(), req); err != nil {
		t.Fatalf("handleGet: %v", err)
	}

	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("mytoken:token"))
	if v := got.Get("Authorization"); v != want {
		t.Errorf("Authorization = %q, want %q", v, want)
	}
}

func TestHTTP_NoHeadersConfigured(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h, err := NewHTTP(config.Connection{Type: config.TypeHTTP, URL: srv.URL}, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}

	req := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Arguments: map[string]any{"path": "/ping"},
	}}
	if _, err := h.handleGet(context.Background(), req); err != nil {
		t.Fatalf("handleGet: %v", err)
	}

	if v := got.Get("Accept"); v != "application/json" {
		t.Errorf("Accept = %q, want application/json default", v)
	}
	if v := got.Get("Authorization"); v != "" {
		t.Errorf("Authorization = %q, want unset without token", v)
	}
}

func httpCall(t *testing.T, h *HTTP, args map[string]any) (text string, isError bool) {
	t.Helper()
	handler := h.handleGet
	if args["method"] != nil {
		handler = h.handleRequest
	}
	res, err := handler(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	return res.Content[0].(mcp.TextContent).Text, res.IsError
}

func TestHTTP_GoogleServiceAccount(t *testing.T) {
	g := newFakeGoogle(t)
	var auth []string
	status := http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.WriteHeader(status)
	}))
	defer api.Close()

	h, err := NewHTTP(config.Connection{
		Name: "gsc", Type: config.TypeHTTP, URL: api.URL, Token: g.keyFile(),
		TokenScheme: config.TokenSchemeGoogleServiceAccount,
		Scopes:      "https://www.googleapis.com/auth/webmasters.readonly",
		Headers:     map[string]string{"Authorization": "should-lose"},
	}, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}

	httpCall(t, h, map[string]any{"path": "/sites"})
	status = http.StatusUnauthorized // the token was revoked
	httpCall(t, h, map[string]any{"path": "/query", "method": "POST", "body": `{"a":1}`})
	status = http.StatusOK
	httpCall(t, h, map[string]any{"path": "/sites"})
	if _, err := h.Probe(context.Background(), api.URL); err != nil {
		t.Errorf("Probe: %v", err)
	}

	want := []string{"Bearer access-1", "Bearer access-1", "Bearer access-2", "Bearer access-2"}
	if !slices.Equal(auth, want) {
		t.Errorf("Authorization = %q, want %q", auth, want)
	}
	if g.scopes[0] != "https://www.googleapis.com/auth/webmasters.readonly" {
		t.Errorf("scope = %q", g.scopes[0])
	}
}

func TestHTTP_GoogleSignInFailureReachesNoAPI(t *testing.T) {
	g := newFakeGoogle(t)
	g.answerWith(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`)
	})
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the API was called without a token")
	}))
	defer api.Close()
	h, err := NewHTTP(config.Connection{
		Name: "gsc", Type: config.TypeHTTP, URL: api.URL, Token: g.keyFile(),
		TokenScheme: config.TokenSchemeGoogleServiceAccount, Scopes: "a",
	}, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	text, isError := httpCall(t, h, map[string]any{"path": "/"})
	if !isError || !strings.Contains(text, "Invalid JWT Signature.") {
		t.Errorf("result = %q (error %v), want Google's reason", text, isError)
	}
	// The sign-in comes before the upload is opened: nothing to close after it.
	text, _ = httpCall(t, h, map[string]any{"path": "/", "method": "POST", "file_path": filepath.Join(t.TempDir(), "missing")})
	if !strings.Contains(text, "Invalid JWT Signature.") {
		t.Errorf("upload result = %q, want the sign-in to fail before the file is opened", text)
	}
	if _, err := h.Probe(context.Background(), api.URL); err == nil {
		t.Error("Probe reports a connection although the sign-in failed")
	}
}

// Without these refusals the key file would go out as a bearer token.
func TestHTTP_RefusesToSendAPrivateKey(t *testing.T) {
	for _, scheme := range []string{"", "bearer", "basic", "google-service-acount"} {
		_, err := NewHTTP(config.Connection{
			Type: config.TypeHTTP, URL: "https://api.example.com", TokenScheme: scheme,
			Token: testKeyFile(googleTokenURL),
		}, nil)
		if err == nil {
			t.Errorf("token_scheme %q: accepted", scheme)
		}
	}
}

func TestHTTP_VerifiesCertificates(t *testing.T) {
	calls := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshake
	srv.StartTLS()
	defer srv.Close()

	conn := config.Connection{Name: "internal", Type: config.TypeHTTP, URL: srv.URL, Token: "secret-token"}
	strict, err := NewHTTP(conn, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	text, isError := httpCall(t, strict, map[string]any{"path": "/"})
	if !isError || !strings.Contains(text, "insecure_skip_verify") {
		t.Errorf("result = %q (error %v), want a refusal that names the switch", text, isError)
	}
	if _, err := strict.Probe(context.Background(), srv.URL); err == nil || !strings.Contains(err.Error(), "insecure_skip_verify") {
		t.Errorf("Probe: err = %v, want the same refusal", err)
	}
	if calls != 0 {
		t.Errorf("%d requests reached a server with an unknown certificate", calls)
	}

	conn.InsecureSkipVerify = true
	lax, err := NewHTTP(conn, nil)
	if err != nil {
		t.Fatalf("NewHTTP: %v", err)
	}
	if text, isError := httpCall(t, lax, map[string]any{"path": "/"}); isError {
		t.Errorf("with insecure_skip_verify: %s", text)
	}
}

// Go's client keeps every header when the same host redirects from https to
// http; the credential must not travel on in clear text.
func TestHTTP_CredentialStaysOffAPlainRedirect(t *testing.T) {
	get := func(url string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("X-Api-Key", "secret-token")
		return req
	}
	h, err := NewHTTP(config.Connection{Type: config.TypeHTTP, URL: "https://api.example.com", TokenHeader: "X-Api-Key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for url, want := range map[string]string{"https://api.example.com/b": "secret-token", "http://api.example.com/b": ""} {
		next := get(url)
		if err := h.client.CheckRedirect(next, []*http.Request{get("https://api.example.com/a")}); err != nil {
			t.Fatal(err)
		}
		if got := next.Header.Get("X-Api-Key"); got != want {
			t.Errorf("%s: X-Api-Key = %q, want %q", url, got, want)
		}
		if got := strings.TrimPrefix(next.Header.Get("Authorization"), "Bearer "); got != want {
			t.Errorf("%s: Authorization = %q, want %q", url, got, want)
		}
	}

	// And through the client, to another port.
	for _, header := range []string{"", "X-Api-Key"} {
		var got http.Header
		plain := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
		secure := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
		h, err := NewHTTP(config.Connection{
			Type: config.TypeHTTP, URL: secure.URL, Token: "secret-token", TokenHeader: header,
			Headers: map[string]string{"X-Version": "1"}, InsecureSkipVerify: true,
		}, nil)
		if err != nil {
			t.Fatalf("NewHTTP: %v", err)
		}
		httpCall(t, h, map[string]any{"path": "/"})
		if got.Get("X-Version") != "1" {
			t.Errorf("token_header %q: the redirect was not followed with the other headers: %v", header, got)
		}
		for name, values := range got {
			if strings.Contains(strings.Join(values, ""), "secret-token") {
				t.Errorf("token_header %q: %s reached the http URL", header, name)
			}
		}
		secure.Close()
		plain.Close()
	}
}

// --- what a call leaves in the activity journal ---

// recordToolCall runs a tool the way the server does — declared, through the
// middleware — and returns its result and the record the call left.
func recordToolCall(t *testing.T, td ToolDef, args map[string]any) (*mcp.CallToolResult, activity.Record) {
	t.Helper()
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	name := "recorded_" + td.Tool.Name
	td.Declare(name, "test", "test")
	res, err := telemetry.CallTool(context.Background(), name, td.Handler, args)
	if err != nil {
		t.Fatalf("%s: %v", td.Tool.Name, err)
	}
	records, err := store.Query(activity.Filter{}, 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("%s left %d records (%v), want one", td.Tool.Name, len(records), err)
	}
	return res, records[0]
}

// toolNamed returns the tool of that name.
func toolNamed(t *testing.T, defs []ToolDef, name string) ToolDef {
	t.Helper()
	for _, td := range defs {
		if td.Tool.Name == name {
			return td
		}
	}
	t.Fatalf("no tool %q", name)
	return ToolDef{}
}

// requireAccess fails for a tool that does not say whether it reads or
// writes, and for one that says something else than want does. Tools that are
// not in want must only read.
func requireAccess(t *testing.T, defs []ToolDef, writes ...string) {
	t.Helper()
	if len(defs) == 0 {
		t.Fatal("no tools")
	}
	for _, td := range defs {
		want := AccessRead
		if slices.Contains(writes, td.Tool.Name) {
			want = AccessWrite
		}
		if td.Access != want {
			t.Errorf("%s declares access %q, want %q", td.Tool.Name, td.Access, want)
		}
	}
}

// requireHTTPOperation fails unless the call made a request with that method
// that was answered with that status, and returns the operation.
func requireHTTPOperation(t *testing.T, rec activity.Record, method string, status int) activity.Operation {
	t.Helper()
	for _, op := range rec.Operations {
		if op.Kind == activity.KindHTTP && op.Name == method && op.Status == status {
			return op
		}
	}
	t.Fatalf("no %s request answered %d among the operations: %+v", method, status, rec.Operations)
	return activity.Operation{}
}

// requireRefused fails unless the call was refused for that reason.
func requireRefused(t *testing.T, res *mcp.CallToolResult, rec activity.Record, reason string) {
	t.Helper()
	if !res.IsError {
		t.Errorf("a refused call must be an error result, got %q", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeRefused || rec.Refusal != reason {
		t.Errorf("outcome %q, refusal %q; want refused for %q", rec.Outcome, rec.Refusal, reason)
	}
}

// useTestStateDir points mux's state directory at a temporary one and returns
// it.
func useTestStateDir(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// The check looks at the configuration directory as well; a test has
	// no business in the real one.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := config.StateDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !insideOwnState(filepath.Join(dir, "activity.jsonl")) {
		t.Skipf("the state directory %q does not follow XDG_STATE_HOME on this platform", dir)
	}
	return dir
}

func TestHTTP_ToolsDeclareAccess(t *testing.T) {
	requireAccess(t, newTestHTTP(t, config.Connection{URL: "https://api.example.com"}).Tools(), "request")
	readOnly := newTestHTTP(t, config.Connection{URL: "https://api.example.com", ReadOnly: true}).Tools()
	requireAccess(t, readOnly)
	if len(readOnly) != 1 {
		t.Errorf("a read-only connection offers %d tools, want get alone", len(readOnly))
	}
}

func TestHTTP_CallsAreRecorded(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Write(make([]byte, maxResponseBody+1))
	}))
	defer api.Close()
	tools := newTestHTTP(t, config.Connection{URL: api.URL}).Tools()

	res, rec := recordToolCall(t, toolNamed(t, tools, "get"), map[string]any{"path": "/big?q=secret"})
	if res.IsError || rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("get: outcome %q, access %q", rec.Outcome, rec.Access)
	}
	op := requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
	if strings.Contains(op.Detail, "secret") || !strings.Contains(op.Detail, "/big?q=") {
		t.Errorf("recorded URL = %q, want the path with the query value redacted", op.Detail)
	}
	// The body was longer than the tool inlines: the result says so, and so
	// does the record.
	if rec.Result == nil || !rec.Result.Truncated {
		t.Errorf("result = %+v, want it marked as truncated", rec.Result)
	}

	_, rec = recordToolCall(t, toolNamed(t, tools, "request"), map[string]any{"method": "POST", "path": "/things", "body": `{"a":1}`})
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusCreated)
	if rec.Access != activity.AccessWrite || (rec.Result != nil && rec.Result.Truncated) {
		t.Errorf("request: access %q, result %+v", rec.Access, rec.Result)
	}
	if strings.Contains(string(rec.Arguments), `{"a":1}`) {
		t.Errorf("the body was recorded: %s", rec.Arguments)
	}
}

// Neither an upload from mux's state directory nor a response written into it:
// the journal of every session lies there.
func TestHTTP_StateDirectoryIsRefused(t *testing.T) {
	state := useTestStateDir(t)
	journal := filepath.Join(state, "activity.jsonl")
	if err := os.WriteFile(journal, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request went out")
	}))
	defer api.Close()
	tools := newTestHTTP(t, config.Connection{URL: api.URL}).Tools()

	res, rec := recordToolCall(t, toolNamed(t, tools, "request"), map[string]any{"method": "POST", "path": "/upload", "file_path": journal})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if text := resultText(t, res); !strings.Contains(text, "file_path") || !strings.Contains(text, "own directories") {
		t.Errorf("upload: %q", text)
	}

	res, rec = recordToolCall(t, toolNamed(t, tools, "get"), map[string]any{"path": "/x", "output_file": filepath.Join(state, "planted.jsonl")})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	if text := resultText(t, res); !strings.Contains(text, "output_file") || !strings.Contains(text, "own directories") {
		t.Errorf("output_file: %q", text)
	}

	// The configuration directory holds the credentials of every connection.
	if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(config.Dir(), "secrets.toml")
	if err := os.WriteFile(secrets, []byte("key = \"value\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, rec = recordToolCall(t, toolNamed(t, tools, "request"), map[string]any{"method": "POST", "path": "/upload", "file_path": secrets})
	requireRefused(t, res, rec, telemetry.RefusedPath)
	res, rec = recordToolCall(t, toolNamed(t, tools, "get"), map[string]any{"path": "/x", "output_file": filepath.Join(config.Dir(), "config.toml")})
	requireRefused(t, res, rec, telemetry.RefusedPath)

	// An argument that is merely unusable is an error, not a refusal.
	res, rec = recordToolCall(t, toolNamed(t, tools, "get"), map[string]any{"path": "/x", "output_file": "relative.bin"})
	if !res.IsError || rec.Outcome != activity.OutcomeError {
		t.Errorf("relative output_file: outcome %q, want an error", rec.Outcome)
	}
}

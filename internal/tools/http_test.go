package tools

import (
	"context"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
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

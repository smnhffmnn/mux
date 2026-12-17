package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/config"
)

// A proxy has no Google sign-in, and an unknown scheme used to mean bearer:
// either way the private key would have gone to the upstream server.
func TestProxyMountRefusesToSendAPrivateKey(t *testing.T) {
	const key = `{"type":"service_account","client_email":"a@b","private_key":"-----BEGIN PRIVATE KEY-----"}`
	for _, scheme := range []string{"", config.TokenSchemeBasic, config.TokenSchemeGoogleServiceAccount, "bearr"} {
		conn := config.Connection{Name: "p", Type: config.TypeProxy, URL: "https://mcp.example.com", TokenScheme: scheme, Scopes: "a"}
		_, err := newProxyTokenMount(conn, key, nil)
		if err == nil {
			t.Errorf("token_scheme %q: mounted", scheme)
		} else if strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("token_scheme %q: the error quotes the key: %v", scheme, err)
		}
	}
	for _, scheme := range []string{"", config.TokenSchemeBearer, config.TokenSchemeBasic} {
		conn := config.Connection{Name: "p", Type: config.TypeProxy, URL: "https://mcp.example.com", TokenScheme: scheme}
		if m, err := newProxyTokenMount(conn, "abc", nil); err != nil || m.Token == nil {
			t.Errorf("token_scheme %q: mount %+v, err %v", scheme, m, err)
		}
	}
}

// tokenUpstream is an MCP server with one tool, ping, that keeps the
// Authorization header of every request.
func tokenUpstream(t *testing.T) (url string, seen func() []string) {
	t.Helper()
	upstream := server.NewMCPServer("upstream", "0.0.0")
	upstream.AddTool(mcp.NewTool("ping"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("pong"), nil
	})
	handler := server.NewStreamableHTTPServer(upstream)
	var mu sync.Mutex
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp", func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(auth)
	}
}

func callTool(t *testing.T, s *server.MCPServer, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	tool := s.GetTool(name)
	if tool == nil {
		t.Fatalf("tool %s is not registered", name)
	}
	res, err := tool.Handler(context.Background(), mcp.CallToolRequest{Params: mcp.CallToolParams{Name: name, Arguments: args}})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

// A mounted proxy takes a new token without a restart, so secret_set is the
// one way past newProxyTokenMount: it has to refuse a private key by itself.
func TestSecretSetOnAMountedProxy(t *testing.T) {
	isolateSecretStore(t)
	url, seen := tokenUpstream(t)
	cfg := &config.Config{Connections: []config.Connection{{Name: "up", Type: config.TypeProxy, URL: url, Token: "first"}}}
	s := server.NewMCPServer("mux-test", "0.0.0")
	book := newToolBook()
	registerProxies(context.Background(), s, cfg, nil, book)
	registerConfigTools(s, cfg, nil, book)

	const key = `{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----"}`
	if res := callTool(t, s, "secret_set", map[string]any{"key": "up-token", "value": key}); !res.IsError {
		t.Error("secret_set stored a private key as the token of a proxy")
	}
	callTool(t, s, "up_ping", nil)
	if res := callTool(t, s, "secret_set", map[string]any{"key": "up-token", "value": "second"}); res.IsError {
		t.Errorf("secret_set refused a plain token: %+v", res.Content)
	}
	callTool(t, s, "up_ping", nil)

	auth := seen()
	if last := auth[len(auth)-1]; last != "Bearer second" {
		t.Errorf("after the rotation: Authorization = %q", last)
	}
	for _, a := range auth {
		if a != "Bearer first" && a != "Bearer second" {
			t.Errorf("upstream received %q", a)
		}
	}
}

// A proxy mounted at startup is removed by the reloader like any other
// connection; its tools used to stay until the process ended.
func TestStartupProxyIsRemovedByTheReloader(t *testing.T) {
	url, _ := tokenUpstream(t)
	// The second name starts like the first: its tools must stay.
	cfg := &config.Config{Connections: []config.Connection{
		{Name: "up", Type: config.TypeProxy, URL: url, Token: "a"},
		{Name: "up two", Type: config.TypeProxy, URL: url, Token: "a"},
	}}
	s := server.NewMCPServer("mux-test", "0.0.0")
	book := newToolBook()
	registerProxies(context.Background(), s, cfg, nil, book)
	if s.GetTool("up_ping") == nil || s.GetTool("up_two_ping") == nil {
		t.Fatal("proxies not mounted at startup")
	}
	newSimpleReloader(s, cfg, nil, book).UnloadConnection("up")
	if s.GetTool("up_ping") != nil {
		t.Error("up_ping is still registered")
	}
	if s.GetTool("up_two_ping") == nil {
		t.Error("the tools of another connection were removed")
	}
}

// A connection that counts as configured only with its token registers once
// the vault that holds the token is open.
func TestVaultUnlockRegistersConnectionsThatNeedAToken(t *testing.T) {
	isolateSecretStore(t)
	cfg := &config.Config{Connections: []config.Connection{{
		Name: "cloud", Type: config.TypeHetznerCloud, URL: "https://api.hetzner.cloud",
	}}}
	s := server.NewMCPServer("mux-test", "0.0.0")
	book := newToolBook()
	registerConnections(s, cfg, nil, book)
	if names := connectionTools(s, "cloud"); len(names) != 0 {
		t.Fatalf("registered without a token: %v", names)
	}
	if err := config.SaveSecret("cloud-token", "abc"); err != nil {
		t.Fatal(err)
	}
	retryAfterVaultUnlock(context.Background(), s, cfg, nil, book)
	if names := connectionTools(s, "cloud"); len(names) == 0 {
		t.Error("not registered after the unlock")
	}
}

// The retry runs on every unlock and leaves alone what is registered, also
// when the tool names are not simply the connection's name plus "_".
func TestVaultUnlockDoesNotMountAProxyTwice(t *testing.T) {
	isolateSecretStore(t)
	url, seen := tokenUpstream(t)
	cfg := &config.Config{Connections: []config.Connection{{Name: "up two", Type: config.TypeProxy, URL: url, Token: "a"}}}
	if err := config.SaveSecret("up two-token", "a"); err != nil {
		t.Fatal(err)
	}
	s := server.NewMCPServer("mux-test", "0.0.0")
	book := newToolBook()
	registerProxies(context.Background(), s, cfg, nil, book)
	before := len(seen())
	if before == 0 {
		t.Fatal("not mounted at startup")
	}
	retryAfterVaultUnlock(context.Background(), s, cfg, nil, book)
	if after := len(seen()); after != before {
		t.Errorf("%d requests to the upstream after the unlock, want none", after-before)
	}
}

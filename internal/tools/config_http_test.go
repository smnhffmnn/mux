package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/config"
)

func TestConnectionAddGoogleServiceAccount(t *testing.T) {
	isolateConfigDir(t)
	ct := NewConfigTools(&config.Config{}, nil)
	const scope = "https://www.googleapis.com/auth/webmasters.readonly"

	add := func(args map[string]any) (string, bool) {
		t.Helper()
		res, err := ct.handleConnectionAdd(context.Background(), toolRequest(args))
		if err != nil {
			t.Fatal(err)
		}
		return resultText(t, res), res.IsError
	}

	refused := []struct {
		name string
		args map[string]any
		want string
	}{
		{"unknown scheme", map[string]any{"type": config.TypeHTTP, "url": "https://x.example", "token_scheme": "digest"}, "invalid token_scheme"},
		{"no scopes", map[string]any{"type": config.TypeHTTP, "url": "https://x.example", "token_scheme": "google-service-account"}, "requires scopes"},
		{"scopes elsewhere", map[string]any{"type": config.TypeMariaDB, "host": "x", "scopes": scope}, "scopes applies to"},
		{"scheme elsewhere", map[string]any{"type": config.TypeMariaDB, "host": "x", "token_scheme": "basic"}, "token_scheme applies to"},
		{"switch elsewhere", map[string]any{"type": config.TypeProxy, "url": "https://x.example", "insecure_skip_verify": true}, "applies to type \"http\" only"},
	}
	for _, tc := range refused {
		tc.args["name"] = "refused"
		if text, isErr := add(tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, text, tc.want)
		}
	}
	if ct.cfg.FindAnyConnection("refused") != nil {
		t.Error("a refused connection was stored")
	}

	text, isErr := add(map[string]any{
		"name": "gsc", "type": config.TypeHTTP, "url": "https://searchconsole.googleapis.com",
		"token_scheme": "google-service-account", "scopes": scope,
	})
	if isErr || !strings.Contains(text, "gsc-token") {
		t.Fatalf("add: %q, want the name of the secret to store", text)
	}
	if text, isErr := add(map[string]any{"name": "lab", "type": config.TypeHTTP, "url": "https://lab.internal", "insecure_skip_verify": true}); isErr {
		t.Fatal(text)
	}

	// What was saved is what a restart reads.
	saved, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c := saved.FindAnyConnection("gsc"); c == nil || c.TokenScheme != config.TokenSchemeGoogleServiceAccount || c.Scopes != scope {
		t.Errorf("gsc after reload = %+v", c)
	}
	if c := saved.FindAnyConnection("lab"); c == nil || !c.InsecureSkipVerify {
		t.Errorf("lab after reload = %+v", c)
	}

	res, err := ct.handleConnectionList(context.Background(), toolRequest(nil))
	if err != nil {
		t.Fatal(err)
	}
	listed := resultText(t, res)
	for _, want := range []string{`"token_scheme": "google-service-account"`, `"scopes": "` + scope + `"`, `"insecure_skip_verify": true`} {
		if !strings.Contains(listed, want) {
			t.Errorf("connection_list lacks %s", want)
		}
	}
}

// secret_set checks a token against its connection before it stores it, and
// connection_add a token that was stored before the connection existed.
func TestSecretSetChecksTheToken(t *testing.T) {
	isolateConfigDir(t)
	const scope = "https://www.googleapis.com/auth/webmasters.readonly"
	ct := NewConfigTools(&config.Config{Connections: []config.Connection{
		{Name: "api", Type: config.TypeHTTP, URL: "https://api.example.com", Token: "old"},
		{Name: "gsc", Type: config.TypeHTTP, URL: "https://searchconsole.googleapis.com", TokenScheme: config.TokenSchemeGoogleServiceAccount, Scopes: scope},
		{Name: "gtm", Type: config.TypeGoogleTagManager},
	}}, nil)
	keyFile := testKeyFile(googleTokenURL)

	cases := []struct {
		key, value, want string // want: part of the error, "" for stored
	}{
		{"api-token", keyFile, "private key"},
		{"api-token", "new", ""},
		{"gsc-token", "/home/jane/key.json", "not its path"},
		{"gsc-token", keyFile, ""},
		{"gtm-token", "{}", "client_email"},
		{"gtm-token", keyFile, ""},
		{"later-token", keyFile, ""},
		{"later-password", "x", ""},
	}
	for _, tc := range cases {
		res, err := ct.handleSecretSet(context.Background(), toolRequest(map[string]any{"key": tc.key, "value": tc.value}))
		if err != nil {
			t.Fatal(err)
		}
		text := resultText(t, res)
		stored, _ := config.GetSecret(tc.key)
		switch {
		case tc.want == "" && (res.IsError || stored != tc.value):
			t.Errorf("%s: %q, want it stored", tc.key, text)
		case tc.want != "" && (!res.IsError || !strings.Contains(text, tc.want) || stored == tc.value):
			t.Errorf("%s: %q, want it refused with %q", tc.key, text, tc.want)
		}
		if strings.Contains(text, "BEGIN") {
			t.Errorf("%s: the result quotes the key", tc.key)
		}
	}

	res, err := ct.handleConnectionAdd(context.Background(), toolRequest(map[string]any{"name": "later", "type": config.TypeHTTP, "url": "https://api.example.com"}))
	if err != nil {
		t.Fatal(err)
	}
	if text := resultText(t, res); !res.IsError || !strings.Contains(text, "private key") {
		t.Errorf("connection_add with a stored key file and no scheme: %q", text)
	}
}

package config

import (
	"strings"
	"testing"
)

func TestValidateTokenAuth(t *testing.T) {
	const (
		scope   = "https://www.googleapis.com/auth/webmasters.readonly"
		api     = "https://searchconsole.googleapis.com"
		keyFile = `{"type":"service_account","client_email":"a@b","private_key":"-----BEGIN PRIVATE KEY-----"}`
	)
	google := func(change func(*Connection)) Connection {
		c := Connection{Type: TypeHTTP, URL: api, TokenScheme: TokenSchemeGoogleServiceAccount, Scopes: scope, Token: keyFile}
		if change != nil {
			change(&c)
		}
		return c
	}
	cases := []struct {
		name string
		conn Connection
		want string // substring of the error, "" for ok
	}{
		{"no scheme", Connection{Type: TypeHTTP, Token: "abc"}, ""},
		{"bearer", Connection{Type: TypeHTTP, TokenScheme: "bearer", Token: "abc"}, ""},
		{"basic on a proxy", Connection{Type: TypeProxy, TokenScheme: "basic", Token: "abc"}, ""},
		{"JSON token without a private key", Connection{Type: TypeHTTP, Token: `{"a":1}`}, ""},
		{"other type ignores the fields", Connection{Type: TypeGoogleTagManager, TokenScheme: "nonsense", Token: keyFile}, ""},
		{"typo", Connection{Type: TypeHTTP, TokenScheme: "google-service-acount", Token: keyFile}, "invalid token_scheme"},
		{"typo on a proxy", Connection{Type: TypeProxy, TokenScheme: "bearr"}, "invalid token_scheme"},
		{"key file without the scheme", Connection{Type: TypeHTTP, Token: keyFile}, "private key"},
		{"key file as basic username", Connection{Type: TypeHTTP, TokenScheme: "basic", Token: keyFile}, "private key"},
		{"key file with a byte order mark", Connection{Type: TypeHTTP, Token: "\ufeff" + keyFile}, "private key"},
		{"key without its file", Connection{Type: TypeHTTP, Token: "-----BEGIN RSA PRIVATE KEY-----"}, "private key"},
		{"key file with a bare key", Connection{Type: TypeHTTP, Token: `{"private_key":"MIIEv"}`}, "private key"},
		{"key file on a proxy", Connection{Type: TypeProxy, Token: keyFile}, "private key"},

		{"google", google(nil), ""},
		{"google before the key is stored", google(func(c *Connection) { c.Token = "" }), ""},
		{"google against a local emulator", google(func(c *Connection) { c.URL = "http://127.0.0.1:8080" }), ""},
		{"google on a proxy", google(func(c *Connection) { c.Type = TypeProxy }), `type "http" only`},
		{"google without scopes", google(func(c *Connection) { c.Scopes = " " }), "requires scopes"},
		{"google with token_header", google(func(c *Connection) { c.TokenHeader = "x-goog-api-key" }), "token_header"},
		{"google without certificate check", google(func(c *Connection) { c.InsecureSkipVerify = true }), "contradict"},
		{"google over http", google(func(c *Connection) { c.URL = "http://searchconsole.googleapis.com" }), "must be https"},
		{"google without url", google(func(c *Connection) { c.URL = "" }), "absolute https URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTokenAuth(tc.conn)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// A scheme written by hand in config.toml used to be compared as it was:
// "Basic" fell through to bearer.
func TestApplyConnectionDefaults_TokenScheme(t *testing.T) {
	c := Connection{Type: TypeHTTP, TokenScheme: " Basic "}
	ApplyConnectionDefaults(&c)
	if c.TokenScheme != TokenSchemeBasic {
		t.Errorf("token_scheme = %q, want %q", c.TokenScheme, TokenSchemeBasic)
	}
}

func TestEnabled_GoogleServiceAccountNeedsTheKey(t *testing.T) {
	c := Connection{Type: TypeHTTP, URL: "https://searchconsole.googleapis.com", TokenScheme: TokenSchemeGoogleServiceAccount}
	if c.Enabled() {
		t.Error("enabled without the key")
	}
	c.Token = "{}"
	if !c.Enabled() {
		t.Error("not enabled with url and key")
	}
	plain := Connection{Type: TypeHTTP, URL: "https://api.example.com"}
	if !plain.Enabled() {
		t.Error("a plain http connection needs no token")
	}
}

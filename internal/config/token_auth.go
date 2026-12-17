package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Token schemes: how the secret {name}-token of an http or proxy connection
// becomes the credential of a request. Empty means bearer.
const (
	TokenSchemeBearer = "bearer"
	TokenSchemeBasic  = "basic"
	// TokenSchemeGoogleServiceAccount (http only): the token is the JSON key
	// file of a Google service account. It never leaves mux; requests carry
	// the short-lived access tokens mux signs in for with it.
	TokenSchemeGoogleServiceAccount = "google-service-account"
)

// HTTPOnlyFields are the config keys that only the http type reads. Set on
// another type they would be stored and never used, which hides a typo in
// the type.
var HTTPOnlyFields = []string{"insecure_skip_verify"}

// ReadsTokenScheme reports whether a connection type reads token_scheme. The
// other types have their own, fixed authentication.
func ReadsTokenScheme(typ string) bool {
	return typ == TypeHTTP || IsProxyType(typ)
}

// ReadsScopes reports whether a connection type reads the scopes field.
func ReadsScopes(typ string) bool {
	return typ == TypeHTTP || typ == TypeMicrosoftGraph || IsProxyType(typ)
}

// ValidateTokenAuth checks how an http or proxy connection sends its token.
// Everything that registers, mounts or saves such a connection, or gives it a
// new token, calls it,
// because the fallback for an unrecognized scheme used to be bearer: with a
// service account key as the token, one typo in token_scheme would send the
// private key to the API.
func ValidateTokenAuth(c Connection) error {
	if !ReadsTokenScheme(c.Type) {
		return nil
	}
	switch c.TokenScheme {
	case TokenSchemeGoogleServiceAccount:
		return validateGoogleServiceAccount(c)
	case "", TokenSchemeBearer, TokenSchemeBasic:
		if holdsPrivateKey(c.Token) {
			return fmt.Errorf("the token holds a private key, which would be sent to the server as it is — the JSON key file of a Google service account needs type %q with token_scheme = %q", TypeHTTP, TokenSchemeGoogleServiceAccount)
		}
		return nil
	default:
		return fmt.Errorf("invalid token_scheme %q: must be %q, %q or (type %s) %q", c.TokenScheme, TokenSchemeBearer, TokenSchemeBasic, TypeHTTP, TokenSchemeGoogleServiceAccount)
	}
}

func validateGoogleServiceAccount(c Connection) error {
	scheme := "token_scheme=" + TokenSchemeGoogleServiceAccount
	switch {
	case c.Type != TypeHTTP:
		return fmt.Errorf("%s applies to type %q only, not %q", scheme, TypeHTTP, c.Type)
	case strings.TrimSpace(c.Scopes) == "":
		return fmt.Errorf("%s requires scopes: the OAuth scopes of the API, separated by spaces (e.g. https://www.googleapis.com/auth/webmasters.readonly)", scheme)
	case c.TokenHeader != "":
		return fmt.Errorf("%s ignores token_header (the access token always goes into the Authorization header) — set only one", scheme)
	case c.InsecureSkipVerify:
		return fmt.Errorf("%s and insecure_skip_verify contradict each other: the access token must not go to a server whose certificate nobody checked", scheme)
	}
	if err := RequireSecureURL(c.URL); err != nil {
		return fmt.Errorf("%s: %w", scheme, err)
	}
	return nil
}

// RequireSecureURL accepts an absolute https URL. Plain http is allowed for
// loopback hosts only (tests, emulators): anywhere else the credential would
// travel in clear text.
func RequireSecureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("url %q must be an absolute https URL", raw)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("url %q must be https — the credential would travel in clear text", raw)
}

// holdsPrivateKey reports whether a token is, or contains, a private key, as
// the JSON key files Google issues do. The PEM marker alone decides first: a
// byte order mark or a stray character around the JSON must not keep the key
// from being recognized.
func holdsPrivateKey(token string) bool {
	if strings.Contains(token, "PRIVATE KEY-----") {
		return true
	}
	var file struct {
		PrivateKey string `json:"private_key"`
	}
	return json.Unmarshal([]byte(token), &file) == nil && file.PrivateKey != ""
}

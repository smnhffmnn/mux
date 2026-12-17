package tools

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testGoogleEmail = "reader@project.iam.gserviceaccount.com"
	testGoogleKeyID = "key-1"
)

// testGoogleKey is generated once: RSA keys are slow to make.
var testGoogleKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// fakeGoogle is a token endpoint that checks what Google checks: the grant,
// the signature of the assertion, its audience and its time window.
type fakeGoogle struct {
	*httptest.Server
	t         *testing.T
	expiresIn int

	mu     sync.Mutex
	scopes []string       // of every sign-in, in order
	claims map[string]any // of the last one
	header map[string]any
	answer http.HandlerFunc // replaces the normal answer when set
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	g := &fakeGoogle{t: t, expiresIn: 3600}
	g.Server = httptest.NewServer(http.HandlerFunc(g.token))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGoogle) signIns() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.scopes)
}

func (g *fakeGoogle) answerWith(h http.HandlerFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answer = h
}

func (g *fakeGoogle) token(w http.ResponseWriter, r *http.Request) {
	header, claims, err := verifyAssertion(r.FormValue("assertion"))
	if err == nil && r.FormValue("grant_type") != googleJWTGrant {
		err = fmt.Errorf("grant_type = %q", r.FormValue("grant_type"))
	}
	if err == nil && claims["aud"] != g.URL+"/token" {
		err = fmt.Errorf("aud = %v", claims["aud"])
	}
	if err != nil {
		g.t.Errorf("token request: %v", err)
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	scope, _ := claims["scope"].(string)
	g.scopes = append(g.scopes, scope)
	g.header, g.claims = header, claims
	n, answer := len(g.scopes), g.answer
	g.mu.Unlock()
	if answer != nil {
		answer(w, r)
		return
	}
	fmt.Fprintf(w, `{"access_token":"access-%d","expires_in":%d,"token_type":"Bearer"}`, n, g.expiresIn)
}

func verifyAssertion(jwt string) (header, claims map[string]any, err error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, nil, fmt.Errorf("assertion has %d parts", len(parts))
	}
	var raw [3][]byte
	for i, p := range parts {
		if raw[i], err = base64.RawURLEncoding.DecodeString(p); err != nil {
			return nil, nil, err
		}
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testGoogleKey().PublicKey, crypto.SHA256, digest[:], raw[2]); err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(raw[0], &header); err != nil {
		return nil, nil, err
	}
	return header, claims, json.Unmarshal(raw[1], &claims)
}

// keyFile is the JSON key as the Google Cloud console hands it out, pointing
// at the fake token endpoint.
func (g *fakeGoogle) keyFile() string { return testKeyFile(g.URL + "/token") }

func testKeyFile(tokenURI string) string {
	der, err := x509.MarshalPKCS8PrivateKey(testGoogleKey())
	if err != nil {
		panic(err)
	}
	b, _ := json.Marshal(map[string]string{
		"type":           "service_account",
		"client_email":   testGoogleEmail,
		"private_key_id": testGoogleKeyID,
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":      tokenURI,
	})
	return string(b)
}

func (g *fakeGoogle) source(scopes string) *googleTokenSource {
	g.t.Helper()
	s, err := newGoogleTokenSource("test", g.keyFile(), scopes, &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		g.t.Fatalf("newGoogleTokenSource: %v", err)
	}
	return s
}

func mustToken(t *testing.T, s *googleTokenSource) string {
	t.Helper()
	token, err := s.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	return token
}

func TestGoogleAuth_Assertion(t *testing.T) {
	g := newFakeGoogle(t)
	s := g.source(" scope-a \n scope-b ")
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	if token := mustToken(t, s); token != "access-1" {
		t.Errorf("token = %q", token)
	}
	if g.header["alg"] != "RS256" || g.header["kid"] != testGoogleKeyID {
		t.Errorf("header = %v", g.header)
	}
	if g.claims["iss"] != testGoogleEmail || g.claims["scope"] != "scope-a scope-b" {
		t.Errorf("claims = %v", g.claims)
	}
	iat, exp := int64(g.claims["iat"].(float64)), int64(g.claims["exp"].(float64))
	// Backdated: a clock ahead of Google's must not sign "in the future".
	if iat >= now.Unix() || exp <= now.Unix() || exp-iat > 3600 {
		t.Errorf("iat %d, exp %d at %d: want a window of at most an hour around now", iat, exp, now.Unix())
	}
}

func TestGoogleAuth_TokenIsKeptUntilShortlyBeforeItExpires(t *testing.T) {
	g := newFakeGoogle(t)
	s := g.source("a")
	now := time.Now()
	s.now = func() time.Time { return now }

	steps := []struct {
		after time.Duration
		want  string
	}{
		{0, "access-1"},
		{58 * time.Minute, "access-1"},
		{59*time.Minute + 30*time.Second, "access-2"}, // the last minute is not used
	}
	start := now
	for _, step := range steps {
		now = start.Add(step.after)
		if got := mustToken(t, s); got != step.want {
			t.Errorf("after %s: token = %q, want %q", step.after, got, step.want)
		}
	}
}

// Subtracting the full minute would expire such a token on arrival and sign
// in for every request.
func TestGoogleAuth_ShortLivedTokenIsUsedForHalfItsLife(t *testing.T) {
	g := newFakeGoogle(t)
	g.expiresIn = 40
	s := g.source("a")
	start := time.Now()
	now := start
	s.now = func() time.Time { return now }
	for _, step := range []struct {
		after time.Duration
		want  string
	}{{0, "access-1"}, {19 * time.Second, "access-1"}, {21 * time.Second, "access-2"}} {
		now = start.Add(step.after)
		if got := mustToken(t, s); got != step.want {
			t.Errorf("after %s: token = %q, want %q", step.after, got, step.want)
		}
	}
}

func TestGoogleAuth_Reject(t *testing.T) {
	g := newFakeGoogle(t)
	s := g.source("a")
	first := mustToken(t, s)
	s.Reject(first)
	second := mustToken(t, s)
	if second == first {
		t.Fatal("a rejected token was handed out again")
	}
	s.Reject(first) // late answer to a request made with the old token
	if got := mustToken(t, s); got != second {
		t.Errorf("token = %q, want %q kept", got, second)
	}
}

func TestGoogleAuth_ConcurrentCallsSignInOnce(t *testing.T) {
	g := newFakeGoogle(t)
	s := g.source("a")
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := s.Token(context.Background()); err != nil {
				t.Errorf("Token: %v", err)
			}
		})
	}
	wg.Wait()
	if n := g.signIns(); n != 1 {
		t.Errorf("%d sign-ins, want 1", n)
	}
}

// A call that waits for another call's sign-in ends with its own context.
func TestGoogleAuth_WaitingCallCanBeCancelled(t *testing.T) {
	g := newFakeGoogle(t)
	entered, release := make(chan struct{}), make(chan struct{})
	g.answerWith(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		fmt.Fprint(w, `{"access_token":"slow","expires_in":3600}`)
	})
	s := g.source("a")
	done := make(chan string)
	go func() {
		token, _ := s.Token(context.Background())
		done <- token
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Token(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	s.Reject("old") // must not wait either
	close(release)
	if token := <-done; token != "slow" {
		t.Errorf("token = %q, want the slow sign-in to finish", token)
	}
}

// arrivalCounter notices calls to Token: each reads the clock once on arrival,
// before it waits for another call's sign-in.
type arrivalCounter chan struct{}

func arrivals(s *googleTokenSource) arrivalCounter {
	c := make(arrivalCounter, 100)
	s.now = func() time.Time {
		c <- struct{}{}
		return time.Now()
	}
	return c
}

func (c arrivalCounter) wait(n int) {
	for range n {
		<-c
	}
}

func (c arrivalCounter) forget() { c.wait(len(c)) }

// Calls queued behind a sign-in share its failure. With one attempt each, a
// token endpoint that does not answer would cost them a timeout per call in
// front of them.
func TestGoogleAuth_WaitingCallsShareAFailure(t *testing.T) {
	const waiting = 5
	g := newFakeGoogle(t)
	entered, release := make(chan struct{}, waiting+1), make(chan struct{})
	g.answerWith(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	s := g.source("a")
	arrived := arrivals(s)
	var wg sync.WaitGroup
	call := func() {
		if _, err := s.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "503") {
			t.Errorf("err = %v, want the HTTP 503", err)
		}
	}
	wg.Go(call)
	<-entered
	arrived.forget()
	for range waiting {
		wg.Go(call)
	}
	arrived.wait(waiting)
	close(release)
	wg.Wait()
	if n := g.signIns(); n != 1 {
		t.Errorf("%d sign-ins, want 1", n)
	}

	g.answerWith(nil)
	mustToken(t, s) // a call that arrives later tries again
}

// A caller that gave up says nothing about the token endpoint: the calls
// behind it sign in themselves.
func TestGoogleAuth_CancelledSignInIsNotShared(t *testing.T) {
	g := newFakeGoogle(t)
	entered, release := make(chan struct{}), make(chan struct{})
	g.answerWith(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	})
	s := g.source("a")
	arrived := arrivals(s)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error)
	go func() {
		_, err := s.Token(ctx)
		first <- err
	}()
	<-entered
	arrived.forget()

	second := make(chan string)
	go func() {
		token, _ := s.Token(context.Background())
		second <- token
	}()
	arrived.wait(1)
	g.answerWith(nil)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first call: err = %v, want context.Canceled", err)
	}
	if token := <-second; token == "" {
		t.Error("the waiting call failed with the cancelled one")
	}
	close(release)
}

func TestGoogleAuth_SignInErrors(t *testing.T) {
	cases := []struct {
		name   string
		answer http.HandlerFunc
		want   string
	}{
		{"google's own error", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid_scope","error_description":"Invalid OAuth scope."}`)
		}, "HTTP 400: invalid_scope: Invalid OAuth scope."},
		{"error page", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "<html>", http.StatusBadGateway)
		}, "HTTP 502"},
		{"no token", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"id_token":"secret-id"}`) }, "without an access_token"},
		{"no JSON", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `secret-text`) }, "other than JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGoogle(t)
			g.answerWith(tc.answer)
			s := g.source("a")
			_, err := s.Token(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), testGoogleEmail) {
				t.Fatalf("err = %v, want %q and the account", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error quotes the answer of a successful exchange: %v", err)
			}
			g.answerWith(nil)
			mustToken(t, s) // a failure is not remembered
		})
	}
}

// The assertion is as good as a token: a redirect must not carry it on.
func TestGoogleAuth_AssertionIsNotRedirected(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect target was called with %d bytes", r.ContentLength)
	}))
	defer other.Close()
	g := newFakeGoogle(t)
	g.answerWith(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := g.source("a").Token(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Errorf("err = %v, want HTTP 307", err)
	}
}

func TestGoogleAuth_KeyFile(t *testing.T) {
	valid := testKeyFile("https://oauth2.googleapis.com/token")
	with := func(field, value string) string {
		var m map[string]string
		if err := json.Unmarshal([]byte(valid), &m); err != nil {
			t.Fatal(err)
		}
		m[field] = value
		b, _ := json.Marshal(m)
		return string(b)
	}
	pkcs1 := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testGoogleKey())}))
	cases := []struct {
		name, key, want string
	}{
		{"as issued", valid, ""},
		{"PKCS#1 key", with("private_key", pkcs1), ""},
		{"no token_uri", with("token_uri", ""), ""},
		{"nothing stored", "", "is missing"},
		{"a path", "/home/jane/secret-key.json", "not its path"},
		{"an OAuth client", `{"type":"authorized_user","client_id":"x"}`, `type "authorized_user"`},
		{"no address", with("client_email", ""), "client_email"},
		{"no key", with("private_key", ""), "private_key"},
		{"key is no PEM", with("private_key", "secret-key"), "not a PEM block"},
		{"broken PEM", with("private_key", "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----\n"), "cannot be parsed"},
		{"token_uri in clear text", with("token_uri", "http://oauth2.example.com/token"), "must be https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newGoogleTokenSource("gsc", tc.key, "a", &http.Client{})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if s.tokenURL != googleTokenURL {
					t.Errorf("token URL = %q", s.tokenURL)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error quotes the secret: %v", err)
			}
		})
	}
}

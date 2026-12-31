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
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
)

const (
	googleTokenURL     = "https://oauth2.googleapis.com/token"
	googleJWTGrant     = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	googleTokenMaxBody = 64 * 1024

	// googleAssertionLife is the lifetime of the signed assertion; Google
	// accepts at most one hour.
	googleAssertionLife = time.Hour
	// googleClockSkew backdates the assertion, so a clock slightly ahead of
	// Google's does not produce one "issued in the future".
	googleClockSkew = 10 * time.Second
	// googleRefreshEarly is how long before its expiry a token is replaced,
	// so it does not run out on the way to the API. A token that lives less
	// than twice as long is replaced at half its life.
	googleRefreshEarly = time.Minute
)

var googleAuthLog = logging.For("google-auth")

// googleTokenSource signs in as a Google service account: it exchanges an
// assertion signed with the account's private key for an access token
// (RFC 7523) and hands that token out until shortly before it expires.
type googleTokenSource struct {
	name     string // connection name, for the log
	client   *http.Client
	email    string
	keyID    string
	key      *rsa.PrivateKey
	tokenURL string
	scope    string
	now      func() time.Time

	// turn holds one slot, taken for the length of a sign-in. A channel
	// instead of a mutex, so that a call waiting for another call's sign-in
	// still ends with its own context.
	turn chan struct{}

	mu       sync.Mutex // guards the fields below; never held during a request
	token    string
	expiry   time.Time
	failure  error     // of the last sign-in, if it failed
	failedAt time.Time // when it did
}

// newGoogleTokenSource reads the JSON key file of a service account. client
// must verify certificates — the assertion is worth an access token to
// whoever receives it. Errors never quote the key.
func newGoogleTokenSource(name, keyJSON, scopes string, client *http.Client) (*googleTokenSource, error) {
	var file struct {
		Type         string `json:"type"`
		ClientEmail  string `json:"client_email"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		TokenURI     string `json:"token_uri"`
	}
	if strings.TrimSpace(keyJSON) == "" {
		return nil, fmt.Errorf("service account key is missing: store the contents of the JSON key file as %s-token", name)
	}
	if err := json.Unmarshal([]byte(keyJSON), &file); err != nil {
		return nil, errors.New("service account key is not valid JSON: the token must be the contents of the JSON key file, not its path")
	}
	if file.Type != "" && file.Type != "service_account" {
		return nil, fmt.Errorf("JSON key is of type %q, want \"service_account\"", file.Type)
	}
	if file.ClientEmail == "" || file.PrivateKey == "" {
		return nil, errors.New("service account key must contain client_email and private_key")
	}
	key, err := parseRSAPrivateKey(file.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("service account key: %w", err)
	}
	if file.TokenURI == "" {
		file.TokenURI = googleTokenURL
	}
	if err := config.RequireSecureURL(file.TokenURI); err != nil {
		return nil, fmt.Errorf("service account key: token_uri: %w", err)
	}

	own := *client
	// The assertion goes to the token endpoint and nowhere else: a 307
	// would repeat it at the redirect target.
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &googleTokenSource{
		name:     name,
		client:   &own,
		email:    file.ClientEmail,
		keyID:    file.PrivateKeyID,
		key:      key,
		tokenURL: file.TokenURI,
		scope:    strings.Join(strings.Fields(scopes), " "),
		now:      time.Now,
		turn:     make(chan struct{}, 1),
	}, nil
}

// Token returns a valid access token, signing in when there is none. Calls
// that arrive during a sign-in wait for it and share its outcome.
func (s *googleTokenSource) Token(ctx context.Context) (string, error) {
	arrived := s.now()
	if token, _ := s.known(arrived); token != "" {
		return token, nil
	}
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return "", fmt.Errorf("google sign-in: %w", ctx.Err())
	}
	if token, err := s.known(arrived); token != "" || err != nil {
		return token, err
	}

	token, life, err := s.signIn(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		googleAuthLog.WarnContext(ctx, "sign-in failed", "connection", s.name, "account", s.email, logging.Err(err))
		err = fmt.Errorf("google sign-in as %s: %w", s.email, err)
		if ctx.Err() == nil { // a cancelled call says nothing about the next one
			s.failure, s.failedAt = err, s.now()
		}
		return "", err
	}
	googleAuthLog.InfoContext(ctx, "signed in", "connection", s.name, "account", s.email, "valid_for", life)
	s.token, s.expiry = token, s.now().Add(life-min(googleRefreshEarly, life/2))
	s.failure = nil
	return token, nil
}

// known returns what a call that arrived at the given time need not sign in
// for: the current token, or the failure of a sign-in it has waited for.
// Without the latter, calls queued behind a token endpoint that does not
// answer would each wait for a timeout of their own, one after the other.
func (s *googleTokenSource) known(arrived time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.now().Before(s.expiry) {
		return s.token, nil
	}
	if s.failure != nil && s.failedAt.After(arrived) {
		return "", s.failure
	}
	return "", nil
}

// Reject drops a token the API answered with 401, so that the next call signs
// in again instead of repeating a revoked token until it expires. A token
// another call has replaced in the meantime stays.
func (s *googleTokenSource) Reject(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token = ""
	}
}

func (s *googleTokenSource) signIn(ctx context.Context) (token string, life time.Duration, err error) {
	assertion, err := s.assertion()
	if err != nil {
		return "", 0, err
	}
	form := url.Values{"grant_type": {googleJWTGrant}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, googleTokenMaxBody))
	if err != nil {
		return "", 0, fmt.Errorf("read token response: %w", err)
	}

	var answer struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	parseErr := json.Unmarshal(body, &answer)
	if resp.StatusCode != http.StatusOK {
		if parseErr == nil && answer.Error != "" {
			return "", 0, fmt.Errorf("HTTP %d: %s: %s", resp.StatusCode, answer.Error, answer.Description)
		}
		return "", 0, fmt.Errorf("token endpoint answered HTTP %d", resp.StatusCode)
	}
	// From here on the body may hold a token: it is never quoted.
	if parseErr != nil {
		return "", 0, errors.New("token endpoint answered with something other than JSON")
	}
	if answer.AccessToken == "" {
		return "", 0, errors.New("token endpoint answered without an access_token")
	}
	return answer.AccessToken, time.Duration(answer.ExpiresIn) * time.Second, nil
}

// assertion builds the signed JWT that stands for the service account.
func (s *googleTokenSource) assertion() (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if s.keyID != "" {
		header["kid"] = s.keyID
	}
	issued := s.now().Add(-googleClockSkew)
	claims := map[string]any{
		"iss":   s.email,
		"scope": s.scope,
		"aud":   s.tokenURL,
		"iat":   issued.Unix(),
		"exp":   issued.Add(googleAssertionLife).Unix(),
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	unsigned := enc.EncodeToString(headerJSON) + "." + enc.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign assertion: %w", err)
	}
	return unsigned + "." + enc.EncodeToString(sig), nil
}

// parseRSAPrivateKey reads a PEM key in PKCS#8 (what Google issues) or
// PKCS#1 form.
func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("private_key is not a PEM block")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("private_key cannot be parsed")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private_key is not an RSA key")
	}
	return key, nil
}

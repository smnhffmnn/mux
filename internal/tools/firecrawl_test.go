package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
)

// fakeFirecrawl stands in for the Firecrawl API. It records the one request a
// tool call makes and answers with the configured status and body. A request
// outside /v2 fails the test: v1 is gone, no tool may reach for it.
type fakeFirecrawl struct {
	srv *httptest.Server

	status int
	body   string

	mu     sync.Mutex // guards what the handler records
	calls  int
	method string
	path   string // escaped, as sent
	auth   string
	sent   map[string]any // decoded JSON request body, nil when there was none
}

func newFakeFirecrawl(t *testing.T) (*fakeFirecrawl, *Firecrawl) {
	t.Helper()
	f := &fakeFirecrawl{status: http.StatusOK, body: `{"success":true}`}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		f.method = r.Method
		f.path = r.URL.EscapedPath()
		f.auth = r.Header.Get("Authorization")
		f.sent = nil
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			if err := json.Unmarshal(raw, &f.sent); err != nil {
				t.Errorf("request body is not JSON: %v\n%s", err, raw)
			}
		}
		if !strings.HasPrefix(f.path, "/v2/") {
			t.Errorf("request to %s — every call must go to /v2", f.path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(f.srv.Close)

	// A trailing slash on the configured URL must not double up in the path.
	fc, err := NewFirecrawl(config.Connection{URL: f.srv.URL + "/", Token: "fc-test"}, nil)
	if err != nil {
		t.Fatalf("NewFirecrawl: %v", err)
	}
	return f, fc
}

// wantRequest checks method and path of the recorded call and that it carried
// the API key.
func (f *fakeFirecrawl) wantRequest(t *testing.T, method, path string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != 1 {
		t.Fatalf("API calls = %d, want 1", f.calls)
	}
	if f.method != method || f.path != path {
		t.Errorf("request = %s %s, want %s %s", f.method, f.path, method, path)
	}
	if f.auth != "Bearer fc-test" {
		t.Errorf("Authorization = %q, want the API key as bearer token", f.auth)
	}
}

// wantSent compares the request body with want, both as decoded JSON.
func (f *fakeFirecrawl) wantSent(t *testing.T, want string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expectation: %v", err)
	}
	if !reflect.DeepEqual(f.sent, w) {
		got, _ := json.Marshal(f.sent)
		t.Errorf("request body\n got: %s\nwant: %s", got, want)
	}
}

// wantNoCall checks that the tool turned the arguments away itself.
func (f *fakeFirecrawl) wantNoCall(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !res.IsError {
		t.Errorf("no error, result: %s", resultText(t, res))
	}
	if f.calls != 0 {
		t.Errorf("API was called %d times", f.calls)
	}
}

// sentField returns one field of the recorded request body.
func (f *fakeFirecrawl) sentField(key string) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.sent[key]
	return v, ok
}

func firecrawlTool(t *testing.T, fc *Firecrawl, name string) ToolDef {
	t.Helper()
	for _, def := range fc.Tools() {
		if def.Tool.Name == name {
			return def
		}
	}
	t.Fatalf("no tool %q", name)
	return ToolDef{}
}

func callFirecrawl(t *testing.T, fc *Firecrawl, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := firecrawlTool(t, fc, name).Handler(context.Background(), toolRequest(args))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

func TestFirecrawlScrape_MarkdownByDefault(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"data":{"markdown":"# Title\n\nText","metadata":{"statusCode":200}}}`

	res := callFirecrawl(t, fc, "scrape", map[string]any{"url": "https://example.com/a"})

	f.wantRequest(t, http.MethodPost, "/v2/scrape")
	f.wantSent(t, `{"url":"https://example.com/a","formats":[{"type":"markdown"}],"maxAge":0}`)
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, res))
	}
	if got := resultText(t, res); got != "# Title\n\nText" {
		t.Errorf("result = %q, want the markdown alone", got)
	}
}

func TestFirecrawlScrape_OtherFormatsReturnTheWholeResponse(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"data":{"markdown":"# Title","links":["https://example.com/b"],"screenshot":"https://storage.example/shot.png"}}`

	res := callFirecrawl(t, fc, "scrape", map[string]any{
		"url":             "https://example.com/a",
		"formats":         "markdown, links,screenshot@fullPage",
		"onlyMainContent": false,
		"maxAge":          float64(3600000),
	})

	f.wantRequest(t, http.MethodPost, "/v2/scrape")
	f.wantSent(t, `{
		"url": "https://example.com/a",
		"formats": [{"type":"markdown"},{"type":"links"},{"type":"screenshot","fullPage":true}],
		"onlyMainContent": false,
		"maxAge": 3600000
	}`)
	// The links were asked for: the markdown alone would drop them.
	if got := resultText(t, res); got != f.body {
		t.Errorf("result = %q, want the response as it came", got)
	}
}

func TestFirecrawlScrape_RejectsBeforeCalling(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"no url":          {},
		"negative maxAge": {"url": "https://example.com", "maxAge": float64(-1)},
	} {
		t.Run(name, func(t *testing.T) {
			f, fc := newFakeFirecrawl(t)
			f.wantNoCall(t, callFirecrawl(t, fc, "scrape", args))
		})
	}
}

// The API caps maxAge at seven days; a number beyond int64 must not reach it
// as whatever the conversion makes of it.
func TestFirecrawlScrape_MaxAgeIsCapped(t *testing.T) {
	f, fc := newFakeFirecrawl(t)

	callFirecrawl(t, fc, "scrape", map[string]any{"url": "https://example.com", "maxAge": 1e20})

	if got, _ := f.sentField("maxAge"); got != float64(7*24*60*60*1000) {
		t.Errorf("maxAge = %v, want seven days in milliseconds", got)
	}
}

func TestFirecrawlFormats(t *testing.T) {
	md := map[string]any{"type": "markdown"}
	for _, tc := range []struct {
		list         string
		want         []map[string]any
		markdownOnly bool
	}{
		{"", []map[string]any{md}, true},
		{" , ", []map[string]any{md}, true},
		{"markdown", []map[string]any{md}, true},
		{"html", []map[string]any{{"type": "html"}}, false},
		{"markdown,rawHtml", []map[string]any{md, {"type": "rawHtml"}}, false},
		{"screenshot", []map[string]any{{"type": "screenshot"}}, false},
		{"screenshot@fullPage", []map[string]any{{"type": "screenshot", "fullPage": true}}, false},
		// A format the tool description does not list goes through as named.
		{"summary, branding", []map[string]any{{"type": "summary"}, {"type": "branding"}}, false},
	} {
		got, markdownOnly := firecrawlFormats(tc.list)
		if !reflect.DeepEqual(got, tc.want) || markdownOnly != tc.markdownOnly {
			t.Errorf("firecrawlFormats(%q) = %v, %v — want %v, %v", tc.list, got, markdownOnly, tc.want, tc.markdownOnly)
		}
	}
}

func TestFirecrawlSearch(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	// v2 groups the results by source; v1 had them directly in data.
	f.body = `{"success":true,"data":{"web":[{"title":"A","description":"d","url":"https://example.com","markdown":"# A"}]}}`

	res := callFirecrawl(t, fc, "search", map[string]any{"query": "mux mcp gateway"})

	f.wantRequest(t, http.MethodPost, "/v2/search")
	// The limit is sent although the caller named none: the API's own
	// default is 10, the tool promises 5.
	f.wantSent(t, `{
		"query": "mux mcp gateway",
		"limit": 5,
		"scrapeOptions": {"formats":[{"type":"markdown"}],"maxAge":0}
	}`)
	if got := resultText(t, res); got != f.body {
		t.Errorf("result = %q, want the response as it came", got)
	}

	callFirecrawl(t, fc, "search", map[string]any{"query": "mux", "limit": float64(2)})
	if got, _ := f.sentField("limit"); got != float64(2) {
		t.Errorf("limit = %v, want the caller's 2", got)
	}
}

func TestFirecrawlCrawl(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"id":"0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d","url":"https://api.firecrawl.dev/v2/crawl/0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d"}`

	res := callFirecrawl(t, fc, "crawl", map[string]any{"url": "https://example.com/docs"})

	f.wantRequest(t, http.MethodPost, "/v2/crawl")
	// Without a limit of its own the call would run up to the API's default
	// of 10,000 pages. No maxDepth: no path restriction of any kind.
	f.wantSent(t, `{
		"url": "https://example.com/docs",
		"limit": 10,
		"scrapeOptions": {"formats":[{"type":"markdown"}],"maxAge":0}
	}`)
	if got := resultText(t, res); got != f.body {
		t.Errorf("result = %q, want the response as it came", got)
	}
}

func TestFirecrawlCrawl_MaxDepthBecomesIncludePaths(t *testing.T) {
	f, fc := newFakeFirecrawl(t)

	callFirecrawl(t, fc, "crawl", map[string]any{
		"url":      "https://example.com/docs",
		"limit":    float64(25),
		"maxDepth": float64(1),
	})

	f.wantRequest(t, http.MethodPost, "/v2/crawl")
	if _, ok := f.sentField("maxDepth"); ok {
		t.Error("maxDepth was sent — v2 has no such option")
	}
	// One segment for /docs itself plus the one maxDepth allows below it.
	f.wantSent(t, `{
		"url": "https://example.com/docs",
		"limit": 25,
		"includePaths": ["^(/+[^/]+){0,2}/*$", "^(/+[^/]+){0,2}/+index\\.(html|php)/*$"],
		"scrapeOptions": {"formats":[{"type":"markdown"}],"maxAge":0}
	}`)
}

// A maxDepth that is not a whole number from 1 to 100 is turned away before
// the call.
func TestFirecrawlCrawl_MaxDepthBounds(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"fraction":           {"url": "https://example.com", "maxDepth": 0.5},
		"one and a half":     {"url": "https://example.com", "maxDepth": 1.5},
		"zero":               {"url": "https://example.com", "maxDepth": float64(0)},
		"negative":           {"url": "https://example.com", "maxDepth": float64(-1)},
		"above the bound":    {"url": "https://example.com", "maxDepth": float64(101)},
		"beyond int":         {"url": "https://example.com", "maxDepth": 1e19},
		"url does not parse": {"url": "https://exa mple.com/%zz", "maxDepth": float64(1)},
	} {
		t.Run(name, func(t *testing.T) {
			f, fc := newFakeFirecrawl(t)
			f.wantNoCall(t, callFirecrawl(t, fc, "crawl", args))
		})
	}

	f, fc := newFakeFirecrawl(t)
	callFirecrawl(t, fc, "crawl", map[string]any{"url": "https://example.com", "maxDepth": float64(100)})
	f.wantRequest(t, http.MethodPost, "/v2/crawl")
	if _, ok := f.sentField("includePaths"); !ok {
		t.Error("maxDepth 100 was not applied")
	}
}

// The patterns are matched by Firecrawl against the pathname of every URL, the
// starting URL included. The depth counts from the starting URL, as Firecrawl
// sees that URL.
func TestFirecrawlDepthPaths(t *testing.T) {
	for _, tc := range []struct {
		start    string
		maxDepth int
		in, out  []string
	}{
		{
			start: "https://example.com", maxDepth: 2,
			in:  []string{"", "/", "/a", "/a/", "/a/b", "/a/b/", "/a/b/index.html", "/a/b/index.php", "/index.html"},
			out: []string{"/a/b/c", "/a/b/c/index.html", "/a/b/page.html/x"},
		},
		{
			// The starting URL lies deeper than maxDepth and must still pass.
			start: "https://example.com/docs/guide/", maxDepth: 1,
			in:  []string{"/docs/guide/", "/docs/guide", "/docs/guide/intro", "/docs", "/docs/guide/intro/index.html"},
			out: []string{"/docs/guide/intro/part-1"},
		},
		{
			// index.html in the starting URL is not a segment of its own.
			start: "https://example.com/docs/index.html", maxDepth: 1,
			in:  []string{"/docs/index.html", "/docs/a", "/docs/a/index.php"},
			out: []string{"/docs/a/b"},
		},
		{
			// index.php in the middle of the starting URL is a segment, as it
			// is for the patterns: one level below the start has to pass.
			start: "https://example.com/index.php/docs", maxDepth: 1,
			in:  []string{"/index.php/docs", "/index.php/docs/a"},
			out: []string{"/index.php/docs/a/b"},
		},
		{
			// Without scheme the API reads http://: the host is no segment.
			start: "example.com/docs", maxDepth: 1,
			in:  []string{"/docs", "/docs/a"},
			out: []string{"/docs/a/b"},
		},
		{
			// host:port without scheme — not a scheme "example.com".
			start: "example.com:8080/docs/guide", maxDepth: 1,
			in:  []string{"/docs/guide", "/docs/guide/a"},
			out: []string{"/docs/guide/a/b"},
		},
		{
			start: "localhost:3000", maxDepth: 1,
			in:  []string{"/", "/a"},
			out: []string{"/a/b"},
		},
		{
			// An encoded slash stays inside its segment.
			start: "https://example.com/a%2Fb", maxDepth: 1,
			in:  []string{"/a%2Fb", "/a%2Fb/c"},
			out: []string{"/a%2Fb/c/d"},
		},
	} {
		patterns, err := firecrawlDepthPaths(tc.start, tc.maxDepth)
		if err != nil {
			t.Fatalf("%s: %v", tc.start, err)
		}
		matches := func(path string) bool {
			for _, p := range patterns {
				if regexp.MustCompile(p).MatchString(path) {
					return true
				}
			}
			return false
		}
		for _, path := range tc.in {
			if !matches(path) {
				t.Errorf("start %s, maxDepth %d: %q is shut out by %v", tc.start, tc.maxDepth, path, patterns)
			}
		}
		for _, path := range tc.out {
			if matches(path) {
				t.Errorf("start %s, maxDepth %d: %q passes %v", tc.start, tc.maxDepth, path, patterns)
			}
		}
	}

	if _, err := firecrawlDepthPaths("https://exa mple.com/%zz", 1); err == nil {
		t.Error("an unparseable URL gave no error")
	}
}

func TestFirecrawlCrawlStatus(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"status":"completed","total":1,"completed":1,"creditsUsed":1,"data":[{"markdown":"# A"}]}`

	res := callFirecrawl(t, fc, "crawl_status", map[string]any{"id": "0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d"})

	f.wantRequest(t, http.MethodGet, "/v2/crawl/0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d")
	if f.sent != nil {
		t.Errorf("GET carried a body: %v", f.sent)
	}
	if got := resultText(t, res); got != f.body {
		t.Errorf("result = %q, want the response as it came", got)
	}
}

// An id that could leave its path segment or add a query never reaches the API.
func TestFirecrawlCrawlStatus_RejectsWhatIsNoID(t *testing.T) {
	for _, id := range []string{"", "..", ".", "active", "0196f0a1", "../team/credit-usage", "0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d?skip=10", "a/b", "a b", "a%2Fb", "a#b"} {
		f, fc := newFakeFirecrawl(t)
		f.wantNoCall(t, callFirecrawl(t, fc, "crawl_status", map[string]any{"id": id}))
	}
}

func TestFirecrawlMap(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	// v2 answers with objects; v1 had plain URL strings.
	f.body = `{"success":true,"links":[{"url":"https://example.com/a","title":"A","description":"About A"},{"url":"https://example.com/b"}]}`

	res := callFirecrawl(t, fc, "map", map[string]any{"url": "https://example.com"})

	f.wantRequest(t, http.MethodPost, "/v2/map")
	f.wantSent(t, `{"url":"https://example.com"}`)
	if got := resultText(t, res); got != f.body {
		t.Errorf("result = %q, want the response as it came", got)
	}
}

func TestFirecrawlUsage(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"data":{"remainingCredits":40,"planCredits":500,"billingPeriodStart":"2026-12-01T00:00:00Z","billingPeriodEnd":"2026-12-31T23:59:59Z"}}`

	res := callFirecrawl(t, fc, "usage", nil)

	f.wantRequest(t, http.MethodGet, "/v2/team/credit-usage")
	var got map[string]any
	if err := json.Unmarshal([]byte(resultText(t, res)), &got); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	for key, want := range map[string]any{
		"remainingCredits": float64(40),
		"planCredits":      float64(500),
		"usedCredits":      float64(460),
		"percentUsed":      "92.0%",
		"billingPeriodEnd": "2026-12-31T23:59:59Z",
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	if _, ok := got["warning"]; !ok {
		t.Error("8% of the credits left and no warning")
	}
}

// The API describes the credit fields as numbers, not integers.
func TestFirecrawlUsage_FractionalCredits(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"data":{"remainingCredits":12.5,"planCredits":50}}`

	res := callFirecrawl(t, fc, "usage", nil)

	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(t, res))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(resultText(t, res)), &got); err != nil {
		t.Fatalf("result is not JSON: %v", err)
	}
	if got["remainingCredits"] != 12.5 || got["usedCredits"] != 37.5 || got["percentUsed"] != "75.0%" {
		t.Errorf("result = %v", got)
	}
}

// What the API refuses comes back as a tool error carrying its status and its
// own words.
func TestFirecrawl_APIErrorIsAToolError(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"scrape", map[string]any{"url": "https://example.com"}},
		{"search", map[string]any{"query": "q"}},
		{"crawl", map[string]any{"url": "https://example.com"}},
		{"crawl_status", map[string]any{"id": "0196f0a1-7c3e-7b52-9d2a-4f1c8e6a0b3d"}},
		{"map", map[string]any{"url": "https://example.com"}},
		{"usage", nil},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			f, fc := newFakeFirecrawl(t)
			f.status = http.StatusPaymentRequired
			f.body = `{"success":false,"error":"Insufficient credits"}`

			res := callFirecrawl(t, fc, tc.tool, tc.args)

			if !res.IsError {
				t.Fatalf("no error, result: %s", resultText(t, res))
			}
			text := resultText(t, res)
			if !strings.Contains(text, "HTTP 402") || !strings.Contains(text, "Insufficient credits") {
				t.Errorf("error = %q, want status and the API's message", text)
			}
		})
	}
}

func TestNewFirecrawl(t *testing.T) {
	if _, err := NewFirecrawl(config.Connection{}, nil); err == nil {
		t.Error("a connection without API key was accepted")
	}
	fc, err := NewFirecrawl(config.Connection{Token: "fc-test"}, nil)
	if err != nil {
		t.Fatalf("NewFirecrawl: %v", err)
	}
	if fc.baseURL != "https://api.firecrawl.dev" {
		t.Errorf("default base URL = %q", fc.baseURL)
	}
}

// The reading of the connection test's probe status. The test itself lives in
// the desktop build, which CI does not compile; its judgement is here.
func TestFirecrawlProbeResult(t *testing.T) {
	if FirecrawlProbePath != "/v2/scrape" {
		t.Errorf("probe path = %q", FirecrawlProbePath)
	}
	for _, tc := range []struct {
		status    int
		connected bool
		message   string
	}{
		{http.StatusOK, true, "Connected"},
		// Rate-limited: URL and key were accepted.
		{http.StatusTooManyRequests, true, "Connected"},
		{http.StatusUnauthorized, false, "check your API key"},
		{http.StatusPaymentRequired, false, "check the credits"},
		// v1 after the shutdown, or an instance that never served v2.
		{http.StatusGone, false, "No Firecrawl API v2"},
		{http.StatusNotFound, false, "No Firecrawl API v2"},
	} {
		connected, message := FirecrawlProbeResult(tc.status)
		if connected != tc.connected || !strings.Contains(message, tc.message) {
			t.Errorf("HTTP %d: connected=%v, %q — want connected=%v and %q in the message", tc.status, connected, message, tc.connected, tc.message)
		}
	}
}

func TestFirecrawl_AccessAndRecord(t *testing.T) {
	f, fc := newFakeFirecrawl(t)
	f.body = `{"success":true,"data":{"remainingCredits":40,"planCredits":500}}`
	// A crawl is a job that keeps running at the provider after the call.
	requireAccess(t, fc.Tools(), "crawl")

	res, rec := recordToolCall(t, toolNamed(t, fc.Tools(), "usage"), nil)
	if res.IsError || rec.Access != activity.AccessRead {
		t.Errorf("usage: %q, access %q", resultText(t, res), rec.Access)
	}
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

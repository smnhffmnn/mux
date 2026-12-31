package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

const firecrawlMaxBody = 512 * 1024 // 512 KB

// FirecrawlDefaultURL is the hosted API, used where a connection names no URL.
const FirecrawlDefaultURL = "https://api.firecrawl.dev"

// firecrawlAPI is the version prefix of every call. Firecrawl answers v1
// with HTTP 410 from 2026-12-10 on; a self-hosted instance has to serve v2.
const firecrawlAPI = "/v2"

// FirecrawlProbePath is the call the desktop app's connection test makes: a
// scrape, on the same API version as the tools.
const FirecrawlProbePath = firecrawlAPI + "/scrape"

// Defaults this connector sends itself, because the tool descriptions promise
// them and the API's own defaults are different (search: 10 results, crawl:
// 10,000 pages).
const (
	firecrawlSearchLimit = 5
	firecrawlCrawlLimit  = 10
)

// firecrawlFresh is the maxAge sent where the caller names none: no cached
// copy. v2 would otherwise hand out a page up to two days old (v1 never did
// unless asked), and an agent reading a page expects the page as it is now.
// Scrape and crawl kept to it in live calls; search still answered one result
// of five from its own index (metadata.cacheState "hit", 2026-12-03).
const firecrawlFresh = 0

// firecrawlMaxAge is the oldest cached copy the API hands out: it caps maxAge
// at seven days itself. Capping here as well keeps the number inside int64.
const firecrawlMaxAge = 7 * 24 * 60 * 60 * 1000 // milliseconds

// firecrawlMaxDepth bounds the crawl tool's maxDepth. The depth ends up as a
// repeat count in a regular expression, and regex engines refuse large counts;
// nothing real lies a hundred path segments below its starting URL.
const firecrawlMaxDepth = 100

// firecrawlHasScheme is Firecrawl's own test for "this URL names its
// protocol" (protocolIncluded in its URL validation): without it, the API
// reads the URL as http://.
var firecrawlHasScheme = regexp.MustCompile(`^[^.:]+://`)

// firecrawlCrawlID is the form of a crawl job id, a UUID. The check keeps an
// id from leaving its path segment ("/", "..") or adding a query, and from
// naming a sibling endpoint such as /crawl/active.
var firecrawlCrawlID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// Firecrawl wraps the Firecrawl REST API (v2) as MCP tools.
type Firecrawl struct {
	client  *http.Client
	baseURL string
	apiKey  string
}

// NewFirecrawl creates a Firecrawl connection from config.
func NewFirecrawl(conn config.Connection, dialer Dialer) (*Firecrawl, error) {
	if conn.Token == "" {
		return nil, fmt.Errorf("firecrawl: API key is required")
	}

	baseURL := strings.TrimRight(conn.URL, "/")
	if baseURL == "" {
		baseURL = FirecrawlDefaultURL
	}

	transport := &http.Transport{
		// Longer than the 60 s Firecrawl itself gives a scrape or a search,
		// so that its own timeout answer (HTTP 408) arrives instead of ours.
		ResponseHeaderTimeout: 90 * time.Second,
		TLSClientConfig:       &tls.Config{},
	}
	if dialer != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	return &Firecrawl{
		client: &http.Client{
			Transport: telemetry.Transport(transport),
			Timeout:   120 * time.Second,
		},
		baseURL: baseURL,
		apiKey:  conn.Token,
	}, nil
}

// Tools returns the MCP tools for the Firecrawl connection.
func (f *Firecrawl) Tools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("scrape",
				mcp.WithDescription("Scrape a single URL. Returns the page as clean markdown; with any other format requested, the API's JSON response with the formats as fields of data."),
				mcp.WithString("url", mcp.Required(), mcp.Description("The URL to scrape")),
				mcp.WithString("formats", mcp.Description("Comma-separated output formats: markdown, summary, html, rawHtml, links, images, screenshot, screenshot@fullPage. Default: markdown")),
				mcp.WithBoolean("onlyMainContent", mcp.Description("Extract only the main content, excluding headers, navs, footers. Default: true")),
				mcp.WithNumber("maxAge", mcp.Description("Accept a cached copy of the page that is at most this many milliseconds old (faster; at most 7 days). Default: 0 — always scrape the page afresh")),
			),
			Handler: f.handleScrape,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("search",
				mcp.WithDescription("Search the web using Firecrawl and return results with full page content. The results are in data.web, each with title, description, url and the page as markdown."),
				mcp.WithString("query", mcp.Required(), mcp.Description("Search query")),
				mcp.WithNumber("limit", mcp.Description("Maximum number of results (default: 5)")),
			),
			Handler: f.handleSearch,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("crawl",
				mcp.WithDescription("Start crawling a website from a URL. Returns a crawl job ID for status polling."),
				mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL to crawl")),
				mcp.WithNumber("limit", mcp.Description("Maximum number of pages to crawl (default: 10)")),
				mcp.WithNumber("maxDepth", mcp.Description("Only crawl pages at most this many path segments below the starting URL (start https://example.com/docs, maxDepth 1: /docs/a, not /docs/a/b). A whole number from 1 to 100. Default: no depth limit")),
			),
			Handler: f.handleCrawl,
			Access:  AccessWrite, // starts a job that keeps running after the call
		},
		{
			Tool: mcp.NewTool("crawl_status",
				mcp.WithDescription("Check the status of a crawl job and retrieve results."),
				mcp.WithString("id", mcp.Required(), mcp.Description("Crawl job ID returned by the crawl tool")),
			),
			Handler: f.handleCrawlStatus,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("map",
				mcp.WithDescription("Discover URLs on a website. Returns the links found starting from the given URL, each as an object with url and, where known, title and description."),
				mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL to map")),
			),
			Handler: f.handleMap,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("usage",
				mcp.WithDescription("Show Firecrawl credit usage for the current billing period."),
			),
			Handler: f.handleUsage,
			Access:  AccessRead,
		},
	}
}

func (f *Firecrawl) doJSON(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, f.baseURL+path, reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+f.apiKey)

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	data, marker, err := readBodyLimited(resp, firecrawlMaxBody, "firecrawl-response.json", "firecrawl")
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	if marker != "" {
		// The body was longer than this connector inlines: the first bytes
		// come back as before, the marker names the blob with all of it.
		data = append(data, marker...)
	}

	return data, resp.StatusCode, nil
}

func (f *Firecrawl) handleScrape(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	target, _ := req.RequireString("url")
	if target == "" {
		return mcp.NewToolResultError("url is required"), nil
	}

	formatList, _ := req.GetArguments()["formats"].(string)
	formats, markdownOnly := firecrawlFormats(formatList)

	payload := map[string]any{
		"url":     target,
		"formats": formats,
		"maxAge":  firecrawlFresh,
	}

	if onlyMain, ok := req.GetArguments()["onlyMainContent"].(bool); ok {
		payload["onlyMainContent"] = onlyMain
	}
	if maxAge, ok := req.GetArguments()["maxAge"].(float64); ok {
		if !(maxAge >= 0) { // also turns away NaN
			return mcp.NewToolResultError("maxAge must not be negative"), nil
		}
		payload["maxAge"] = int64(math.Min(maxAge, firecrawlMaxAge))
	}

	data, status, err := f.doJSON(ctx, http.MethodPost, firecrawlAPI+"/scrape", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	// Markdown alone comes back as the text itself. With any other format
	// asked for, the caller gets the whole response — reducing it to the
	// markdown would drop exactly what was requested.
	if markdownOnly {
		var result struct {
			Data struct {
				Markdown string `json:"markdown"`
			} `json:"data"`
		}
		if json.Unmarshal(data, &result) == nil && result.Data.Markdown != "" {
			return mcp.NewToolResultText(result.Data.Markdown), nil
		}
	}

	return mcp.NewToolResultText(string(data)), nil
}

// firecrawlFormats turns the tool's comma-separated format list into the v2
// "formats" array, one object per format. v1's "screenshot@fullPage" is an
// option of the screenshot format in v2. Any other name goes through as its
// own type, so a format added by Firecrawl works without a change here and an
// unknown one is rejected by the API with its own message. An empty list means
// markdown; markdownOnly reports whether markdown is all that was asked for.
func firecrawlFormats(list string) (formats []map[string]any, markdownOnly bool) {
	markdownOnly = true
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		switch name {
		case "":
			continue
		case "screenshot@fullPage":
			formats = append(formats, map[string]any{"type": "screenshot", "fullPage": true})
		default:
			formats = append(formats, map[string]any{"type": name})
		}
		if name != "markdown" {
			markdownOnly = false
		}
	}
	if len(formats) == 0 {
		formats = []map[string]any{{"type": "markdown"}}
	}
	return formats, markdownOnly
}

// firecrawlScrapeOptions are the options for the pages a search or a crawl
// scrapes along the way: markdown, and maxAge as in firecrawlFresh.
func firecrawlScrapeOptions() map[string]any {
	return map[string]any{
		"formats": []map[string]any{{"type": "markdown"}},
		"maxAge":  firecrawlFresh,
	}
}

func (f *Firecrawl) handleSearch(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, _ := req.RequireString("query")
	if query == "" {
		return mcp.NewToolResultError("query is required"), nil
	}

	payload := map[string]any{
		"query":         query,
		"limit":         firecrawlSearchLimit,
		"scrapeOptions": firecrawlScrapeOptions(),
	}

	if limit, ok := req.GetArguments()["limit"].(float64); ok && limit > 0 {
		payload["limit"] = int(limit)
	}

	data, status, err := f.doJSON(ctx, http.MethodPost, firecrawlAPI+"/search", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	return mcp.NewToolResultText(string(data)), nil
}

func (f *Firecrawl) handleCrawl(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	target, _ := req.RequireString("url")
	if target == "" {
		return mcp.NewToolResultError("url is required"), nil
	}

	payload := map[string]any{
		"url":           target,
		"limit":         firecrawlCrawlLimit,
		"scrapeOptions": firecrawlScrapeOptions(),
	}

	if limit, ok := req.GetArguments()["limit"].(float64); ok && limit > 0 {
		payload["limit"] = int(limit)
	}
	if maxDepth, ok := req.GetArguments()["maxDepth"].(float64); ok {
		// Zero is turned away too: it used to be ignored, which now would
		// mean no depth limit at all for a caller who asked for the least.
		if !(maxDepth >= 1) || maxDepth != math.Trunc(maxDepth) || maxDepth > firecrawlMaxDepth {
			return mcp.NewToolResultError(fmt.Sprintf("maxDepth must be a whole number from 1 to %d", firecrawlMaxDepth)), nil
		}
		includePaths, err := firecrawlDepthPaths(target, int(maxDepth))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		payload["includePaths"] = includePaths
	}

	data, status, err := f.doJSON(ctx, http.MethodPost, firecrawlAPI+"/crawl", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	return mcp.NewToolResultText(string(data)), nil
}

// firecrawlDepthPaths expresses v1's maxDepth as v2 includePaths. v2 has no
// depth option of that kind (maxDiscoveryDepth counts link hops, not path
// segments), and Firecrawl's migration guide gives these two patterns for it:
// a pathname of at most n segments, and the same with a trailing index.html
// or index.php, which never counted as a segment.
//
// n is the depth of the starting URL plus maxDepth: v1 counted maxDepth from
// the starting URL, not from the site root (getAdjustedMaxDepth in Firecrawl's
// crawler). Counting from the root would also shut out the starting URL itself
// whenever it lies deeper than maxDepth — it is checked against includePaths
// too — and the crawl would come back empty.
//
// The segments are counted the way Firecrawl will see the URL: a URL without
// scheme is read as http:// (or its host would count as a segment here), and
// the path stays percent-encoded (an encoded slash is part of its segment).
// They are also counted the way the patterns count: only a trailing
// index.html or index.php is free. v1 skipped such a segment anywhere in a
// path; the patterns cannot, so below a starting URL a page reached through
// /index.php/ lies one segment deeper than it did for v1.
func firecrawlDepthPaths(startURL string, maxDepth int) ([]string, error) {
	if !firecrawlHasScheme.MatchString(startURL) {
		startURL = "http://" + startURL
	}
	u, err := url.Parse(startURL)
	if err != nil {
		return nil, fmt.Errorf("url is not a valid URL: %w", err)
	}
	var segments []string
	for _, segment := range strings.Split(u.EscapedPath(), "/") {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	if last := len(segments) - 1; last >= 0 && (segments[last] == "index.html" || segments[last] == "index.php") {
		segments = segments[:last]
	}
	n := len(segments) + maxDepth
	return []string{
		fmt.Sprintf(`^(/+[^/]+){0,%d}/*$`, n),
		fmt.Sprintf(`^(/+[^/]+){0,%d}/+index\.(html|php)/*$`, n),
	}, nil
}

func (f *Firecrawl) handleCrawlStatus(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, _ := req.RequireString("id")
	if id == "" {
		return mcp.NewToolResultError("id is required"), nil
	}

	if !firecrawlCrawlID.MatchString(id) {
		return mcp.NewToolResultError("id is not a crawl job id (a UUID, as returned by the crawl tool)"), nil
	}
	data, status, err := f.doJSON(ctx, http.MethodGet, firecrawlAPI+"/crawl/"+id, nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	return mcp.NewToolResultText(string(data)), nil
}

func (f *Firecrawl) handleMap(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	target, _ := req.RequireString("url")
	if target == "" {
		return mcp.NewToolResultError("url is required"), nil
	}

	payload := map[string]any{"url": target}

	data, status, err := f.doJSON(ctx, http.MethodPost, firecrawlAPI+"/map", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	return mcp.NewToolResultText(string(data)), nil
}

func (f *Firecrawl) handleUsage(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	data, status, err := f.doJSON(ctx, http.MethodGet, firecrawlAPI+"/team/credit-usage", nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Firecrawl API error (HTTP %d): %s", status, string(data))), nil
	}

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			// Numbers, not integers, in the API's own description.
			RemainingCredits   float64 `json:"remainingCredits"`
			PlanCredits        float64 `json:"planCredits"`
			BillingPeriodStart string  `json:"billingPeriodStart"`
			BillingPeriodEnd   string  `json:"billingPeriodEnd"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("parse response: %v", err)), nil
	}

	used := resp.Data.PlanCredits - resp.Data.RemainingCredits
	var pctUsed float64
	if resp.Data.PlanCredits > 0 {
		pctUsed = used / resp.Data.PlanCredits * 100
	}

	result := map[string]any{
		"remainingCredits":   resp.Data.RemainingCredits,
		"planCredits":        resp.Data.PlanCredits,
		"usedCredits":        used,
		"percentUsed":        fmt.Sprintf("%.1f%%", pctUsed),
		"billingPeriodStart": resp.Data.BillingPeriodStart,
		"billingPeriodEnd":   resp.Data.BillingPeriodEnd,
	}

	pctRemaining := 100 - pctUsed
	if pctRemaining < 10 {
		result["warning"] = fmt.Sprintf("Low credits: only %.1f%% remaining (%v credits)", pctRemaining, resp.Data.RemainingCredits)
	}

	out, _ := json.MarshalIndent(result, "", "  ")
	return mcp.NewToolResultText(string(out)), nil
}

// FirecrawlProbeResult reads the HTTP status of the connection test's probe
// scrape (FirecrawlProbePath): whether the connection counts as working, and
// what to tell the user. A 404 or 410 means the URL answers, but not as
// Firecrawl API v2 — a v1-only instance, or a URL that is not the API root —
// and every tool of the connection would fail the same way.
func FirecrawlProbeResult(status int) (connected bool, message string) {
	switch status {
	case http.StatusUnauthorized:
		return false, fmt.Sprintf("Authentication failed (HTTP %d) — check your API key", status)
	case http.StatusPaymentRequired:
		return false, fmt.Sprintf("Payment required (HTTP %d) — Firecrawl refuses the scrape; check the credits and the plan of the account", status)
	case http.StatusNotFound, http.StatusGone:
		return false, fmt.Sprintf("No Firecrawl API v2 at this URL (HTTP %d) — mux calls /v2; the API URL must be the root of an instance that serves it", status)
	}
	return true, fmt.Sprintf("Connected: Firecrawl API (HTTP %d)", status)
}

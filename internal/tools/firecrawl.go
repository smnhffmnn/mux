package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
)

const firecrawlMaxBody = 512 * 1024 // 512 KB

// firecrawlAPI is the version prefix of every call. Firecrawl answers v1
// with HTTP 410 from 2026-12-10 on; a self-hosted instance has to serve v2.
const firecrawlAPI = "/v2"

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
// Scrape and crawl keep to it; search may still answer a result from its own
// index (metadata.cacheState "hit").
const firecrawlFresh = 0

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
		baseURL = "https://api.firecrawl.dev"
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
			Transport: transport,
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
				mcp.WithDescription("Scrape a single URL. Returns the page as clean markdown; with any other format requested, the JSON response with one field per format."),
				mcp.WithString("url", mcp.Required(), mcp.Description("The URL to scrape")),
				mcp.WithString("formats", mcp.Description("Comma-separated output formats: markdown, summary, html, rawHtml, links, images, screenshot, screenshot@fullPage. Default: markdown")),
				mcp.WithBoolean("onlyMainContent", mcp.Description("Extract only the main content, excluding headers, navs, footers. Default: true")),
				mcp.WithNumber("maxAge", mcp.Description("Accept a cached copy of the page that is at most this many milliseconds old (faster). Default: 0 — always scrape the page afresh")),
			),
			Handler: f.handleScrape,
		},
		{
			Tool: mcp.NewTool("search",
				mcp.WithDescription("Search the web using Firecrawl and return results with full page content. The results are in data.web, each with title, description, url and the page as markdown."),
				mcp.WithString("query", mcp.Required(), mcp.Description("Search query")),
				mcp.WithNumber("limit", mcp.Description("Maximum number of results (default: 5)")),
			),
			Handler: f.handleSearch,
		},
		{
			Tool: mcp.NewTool("crawl",
				mcp.WithDescription("Start crawling a website from a URL. Returns a crawl job ID for status polling."),
				mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL to crawl")),
				mcp.WithNumber("limit", mcp.Description("Maximum number of pages to crawl (default: 10)")),
				mcp.WithNumber("maxDepth", mcp.Description("Only crawl pages at most this many path segments below the starting URL (start https://example.com/docs, maxDepth 1: /docs/a, not /docs/a/b). Default: no depth limit")),
			),
			Handler: f.handleCrawl,
		},
		{
			Tool: mcp.NewTool("crawl_status",
				mcp.WithDescription("Check the status of a crawl job and retrieve results."),
				mcp.WithString("id", mcp.Required(), mcp.Description("Crawl job ID returned by the crawl tool")),
			),
			Handler: f.handleCrawlStatus,
		},
		{
			Tool: mcp.NewTool("map",
				mcp.WithDescription("Discover URLs on a website. Returns the links found starting from the given URL, each as an object with url and, where known, title and description."),
				mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL to map")),
			),
			Handler: f.handleMap,
		},
		{
			Tool: mcp.NewTool("usage",
				mcp.WithDescription("Show Firecrawl credit usage for the current billing period."),
			),
			Handler: f.handleUsage,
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
		if maxAge < 0 {
			return mcp.NewToolResultError("maxAge must not be negative"), nil
		}
		payload["maxAge"] = int64(maxAge)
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
	if maxDepth, ok := req.GetArguments()["maxDepth"].(float64); ok && maxDepth > 0 {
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
func firecrawlDepthPaths(startURL string, maxDepth int) ([]string, error) {
	u, err := url.Parse(startURL)
	if err != nil {
		return nil, fmt.Errorf("url is not a valid URL: %w", err)
	}
	n := maxDepth
	for _, segment := range strings.Split(u.Path, "/") {
		if segment != "" && segment != "index.html" && segment != "index.php" {
			n++
		}
	}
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

	// The id goes into the path as one segment, whatever it holds.
	data, status, err := f.doJSON(ctx, http.MethodGet, firecrawlAPI+"/crawl/"+url.PathEscape(id), nil)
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
			RemainingCredits   int    `json:"remainingCredits"`
			PlanCredits        int    `json:"planCredits"`
			BillingPeriodStart string `json:"billingPeriodStart"`
			BillingPeriodEnd   string `json:"billingPeriodEnd"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("parse response: %v", err)), nil
	}

	used := resp.Data.PlanCredits - resp.Data.RemainingCredits
	var pctUsed float64
	if resp.Data.PlanCredits > 0 {
		pctUsed = float64(used) / float64(resp.Data.PlanCredits) * 100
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
		result["warning"] = fmt.Sprintf("Low credits: only %.1f%% remaining (%d credits)", pctRemaining, resp.Data.RemainingCredits)
	}

	out, _ := json.MarshalIndent(result, "", "  ")
	return mcp.NewToolResultText(string(out)), nil
}

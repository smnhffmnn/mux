package tools

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

const maxResponseBody = 100 * 1024 // 100 KB

// httpLog is also the logger of what the HTTP-based types share (uploads in
// multipart.go).
var httpLog = logging.For("http")

// HTTP wraps an HTTP API as MCP tools.
type HTTP struct {
	client       *http.Client
	baseURL      string
	token        string
	tokenHeader  string             // custom header name (e.g. "x-goog-api-key"); empty = "Authorization: Bearer"
	tokenScheme  string             // see config.TokenScheme*
	basicSuffix  string             // fixed password component when tokenScheme=basic (token is the Basic username)
	google       *googleTokenSource // set when tokenScheme=google-service-account (token is then the key file and never sent)
	headers      map[string]string  // extra headers sent with every request (e.g. "Notion-Version")
	readOnly     bool
	instructions string
}

// NewHTTP creates an HTTP connection from config.
func NewHTTP(conn config.Connection, dialer Dialer) (*HTTP, error) {
	if conn.URL == "" {
		return nil, fmt.Errorf("http: URL is required")
	}

	if err := config.ValidateTokenAuth(conn); err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}

	// Normalize base URL (strip trailing slash)
	baseURL := strings.TrimRight(conn.URL, "/")

	if conn.InsecureSkipVerify {
		httpLog.Warn("TLS certificates are not verified (insecure_skip_verify)", "connection", conn.Name)
	}
	transport := &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: conn.InsecureSkipVerify},
	}
	if dialer != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	h := &HTTP{
		client: &http.Client{
			Transport: telemetry.Transport(transport),
			Timeout:   30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				// Go strips Authorization on a host change but replays custom
				// headers, which would hand a token_header credential to the
				// redirect target. And it keeps both when the same host
				// redirects from https to http, where anyone on the way
				// could read them.
				downgraded := via[0].URL.Scheme == "https" && req.URL.Scheme != "https"
				if conn.TokenHeader != "" && (downgraded || req.URL.Host != via[0].URL.Host) {
					req.Header.Del(conn.TokenHeader)
				}
				if downgraded {
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
		baseURL:      baseURL,
		token:        conn.Token,
		tokenHeader:  conn.TokenHeader,
		tokenScheme:  conn.TokenScheme,
		basicSuffix:  conn.BasicSuffix,
		headers:      conn.Headers,
		readOnly:     conn.ReadOnly,
		instructions: conn.Instructions,
	}
	if conn.TokenScheme == config.TokenSchemeGoogleServiceAccount {
		// Same client, so the sign-in takes the connection's tunnel too.
		// ValidateTokenAuth has made sure that it verifies certificates.
		google, err := newGoogleTokenSource(conn.Name, conn.Token, conn.Scopes, h.client)
		if err != nil {
			return nil, fmt.Errorf("http: %w", err)
		}
		h.google, h.token = google, ""
	}
	return h, nil
}

// credential returns the token for one request: the configured one, or for a
// Google service account a current access token.
func (h *HTTP) credential(ctx context.Context) (string, error) {
	if h.google != nil {
		return h.google.Token(ctx)
	}
	return h.token, nil
}

// setHeaders puts the configured headers and the credential on a request.
// Custom headers override mux's defaults; the token header wins over a custom
// header of the same name (auth stays vault-managed).
func (h *HTTP) setHeaders(req *http.Request, token string) {
	req.Header.Set("Accept", "application/json")
	for name, value := range h.headers {
		req.Header.Set(name, value)
	}
	if token == "" {
		return
	}
	switch {
	case h.tokenScheme == config.TokenSchemeBasic:
		cred := base64.StdEncoding.EncodeToString([]byte(token + ":" + h.basicSuffix))
		req.Header.Set("Authorization", "Basic "+cred)
	case h.tokenHeader != "":
		req.Header.Set(h.tokenHeader, token)
	default:
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// noteStatus looks at an answer for what it says about the credential.
func (h *HTTP) noteStatus(status int, token string) {
	if h.google != nil && status == http.StatusUnauthorized {
		h.google.Reject(token)
	}
}

// Probe is the connection test: a GET on url with the client, the headers and
// the credential the tools use. It returns the HTTP status; the body is
// discarded. An error means no answer came, or no access token.
func (h *HTTP) Probe(ctx context.Context, url string) (int, error) {
	token, err := h.credential(ctx)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("invalid URL: %w", err)
	}
	h.setHeaders(req, token)
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("request failed: %w%s", err, tlsHint(err))
	}
	resp.Body.Close()
	h.noteStatus(resp.StatusCode, token)
	return resp.StatusCode, nil
}

// tlsHint names the way out when a server's certificate was refused. Until
// the http type verified certificates, such a connection worked.
func tlsHint(err error) string {
	var refused *tls.CertificateVerificationError
	if !errors.As(err, &refused) {
		return ""
	}
	return " — mux verifies the certificate of an http connection. For an internal host with its own CA, the owner of this mux adds that CA to the system's trust store, or sets insecure_skip_verify on the connection"
}

// Tools returns the MCP tools for this HTTP connection.
func (h *HTTP) Tools() []ToolDef {
	getDesc := fmt.Sprintf("Make an HTTP GET request to %s and return the response body.", h.baseURL)
	if h.instructions != "" {
		getDesc += "\n\n" + h.instructions
	}

	outputFileDesc := "Save the response body instead of returning it inline: \"blob\" stores it as a blob you fetch from mux (works from any machine), an absolute file path (supports ~) writes it where you and mux share a disk. Useful for large responses (images, binary data). Returns only metadata (status, content-type, blob or path, size). An existing file is never overwritten. Only writes on 2xx responses; errors are returned inline."

	tools := []ToolDef{
		{
			Tool: mcp.NewTool("get",
				mcp.WithDescription(getDesc),
				mcp.WithString("path",
					mcp.Required(),
					mcp.Description("Path to append to the base URL, e.g. /api/products"),
				),
				mcp.WithString("output_file",
					mcp.Description(outputFileDesc),
				),
			),
			Handler: h.handleGet,
			Access:  AccessRead,
		},
	}

	if !h.readOnly {
		writeDesc := fmt.Sprintf("Make an HTTP request with a body to %s. Supports POST, PUT, PATCH, and DELETE. "+
			"The body is JSON by default; with file_path (a blob uploaded to mux, or a local file) it becomes a multipart/form-data upload.", h.baseURL)

		opts := []mcp.ToolOption{
			mcp.WithDescription(writeDesc),
			mcp.WithString("method",
				mcp.Required(),
				mcp.Description("HTTP method: POST, PUT, PATCH, or DELETE"),
				mcp.Enum("POST", "PUT", "PATCH", "DELETE"),
			),
			mcp.WithString("path",
				mcp.Required(),
				mcp.Description("Path to append to the base URL, e.g. /api/users/42"),
			),
			mcp.WithString("body",
				mcp.Description("JSON request body (optional). "+jsonBodyDesc),
			),
			mcp.WithString("output_file",
				mcp.Description(outputFileDesc),
			),
		}
		opts = append(opts, uploadParams("file")...)

		tools = append(tools, ToolDef{
			Tool:    mcp.NewTool("request", opts...),
			Handler: h.handleRequest,
			// Every method the tool accepts changes something; a read goes
			// through get.
			Access: AccessWrite,
		})
	}

	return tools
}

func (h *HTTP) handleGet(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return h.doRequest(ctx, http.MethodGet, req)
}

func (h *HTTP) handleRequest(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	method, _ := req.RequireString("method")
	method = strings.ToUpper(method)

	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		// valid
	default:
		return mcp.NewToolResultError(fmt.Sprintf("unsupported method: %s (use POST, PUT, PATCH, or DELETE)", method)), nil
	}

	return h.doRequest(ctx, method, req)
}

func (h *HTTP) doRequest(ctx context.Context, method string, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("path")
	if path == "" {
		return mcp.NewToolResultError("path is required"), nil
	}

	// Ensure path starts with /
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	url := h.baseURL + path

	// Check the destination before anything is sent: a request that fails on
	// "output_file already exists" afterwards has already happened on the
	// server (a POST may have written) or has moved a whole file for nothing.
	// saveResponseToFileWithNote stays the authority (its O_EXCL decides the
	// race); this is only the early exit. It runs before newBodyRequest opens
	// the upload file, so the early return leaks no file handle.
	if outputFile := req.GetString("output_file", ""); outputFile != "" {
		if _, err := validateOutputFile(ctx, outputFile); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	// Before newBodyRequest opens the upload file, for the same reason.
	token, err := h.credential(ctx)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	httpReq, upload, err := newBodyRequest(ctx, method, url, req, "file")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	h.setHeaders(httpReq, token)
	if upload != nil {
		// The multipart boundary is per request — a configured Content-Type
		// header would break the upload, so it loses here.
		httpReq.Header.Set("Content-Type", upload.contentTypeHeader)
	}

	resp, err := clientFor(h.client, upload).Do(httpReq)
	if err != nil {
		return mcp.NewToolResultError(requestError(ctx, err, httpReq, upload) + tlsHint(err)), nil
	}
	defer resp.Body.Close()
	h.noteStatus(resp.StatusCode, token)
	upload.finish(resp)

	// If output_file is set and response is successful, stream to disk
	if outputFile := req.GetString("output_file", ""); outputFile != "" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return saveResponseToFileWithNote(resp, resp.Header.Get("Content-Type"), outputFile, upload.note())
	}

	body, marker, err := readBodyLimited(resp, maxResponseBody, "response", "http")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("read response: %v", err)), nil
	}

	result := statusLine(resp, upload) + "\n\n" + string(body) + marker
	return mcp.NewToolResultText(result), nil
}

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
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

const (
	gtmBaseURL = "https://tagmanager.googleapis.com/tagmanager/v2"
	gtmMaxBody = 1024 * 1024 // 1 MB

	// gtmScopes is what the tools need, per Google's discovery document: the
	// containers scope covers everything inside a workspace, creating and
	// publishing a version have one scope each. What the service account may
	// do is decided by its permission on the container, not by this list.
	gtmScopes = "https://www.googleapis.com/auth/tagmanager.edit.containers " +
		"https://www.googleapis.com/auth/tagmanager.edit.containerversions " +
		"https://www.googleapis.com/auth/tagmanager.publish"
)

// GoogleTagManager wraps the GTM API v2 as MCP tools.
type GoogleTagManager struct {
	client  *http.Client
	google  *googleTokenSource
	baseURL string // gtmBaseURL; tests put a server of their own here
}

// NewGoogleTagManager creates a GTM connection from config.
// The service account JSON key must be stored in the keychain under {name}-token.
func NewGoogleTagManager(conn config.Connection, dialer Dialer) (*GoogleTagManager, error) {
	transport := &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig:       &tls.Config{},
	}
	if dialer != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	client := &http.Client{
		Transport: telemetry.Transport(transport),
		Timeout:   60 * time.Second,
	}
	google, err := newGoogleTokenSource(conn.Name, conn.Token, gtmScopes, client)
	if err != nil {
		return nil, fmt.Errorf("google-tagmanager: %w", err)
	}
	return &GoogleTagManager{client: client, google: google, baseURL: gtmBaseURL}, nil
}

// Probe is the connection test: it lists the accounts and returns the address
// of the service account it did that as.
func (g *GoogleTagManager) Probe(ctx context.Context) (string, error) {
	data, status, err := g.doGTM(ctx, http.MethodGet, "accounts", nil)
	if err != nil {
		return "", err
	}
	if status >= 400 {
		return "", fmt.Errorf("GTM API error (HTTP %d): %s", status, truncate(string(data), 500))
	}
	return g.google.email, nil
}

// Tools returns the MCP tools for GTM.
func (g *GoogleTagManager) Tools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("list_accounts",
				mcp.WithDescription("List all GTM accounts accessible by the service account."),
			),
			Handler: g.handleListAccounts,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_containers",
				mcp.WithDescription("List containers in a GTM account."),
				mcp.WithString("account_id", mcp.Required(), mcp.Description("GTM account ID (e.g. '6088254685')")),
			),
			Handler: g.handleListContainers,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_workspaces",
				mcp.WithDescription("List workspaces in a GTM container."),
				mcp.WithString("container_path", mcp.Required(), mcp.Description("Container path: accounts/{account_id}/containers/{container_id}")),
			),
			Handler: g.handleListWorkspaces,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_tags",
				mcp.WithDescription("List all tags in a GTM workspace."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
			),
			Handler: g.handleListTags,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("create_tag",
				mcp.WithDescription("Create a new tag in a GTM workspace. The tag_body must be a JSON object following the GTM API Tag resource format."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
				mcp.WithString("tag_body", mcp.Required(), mcp.Description("JSON object with tag definition (name, type, parameter[], firingTriggerId[], etc.)")),
			),
			Handler: g.handleCreateTag,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("update_tag",
				mcp.WithDescription("Update an existing tag in a GTM workspace."),
				mcp.WithString("tag_path", mcp.Required(), mcp.Description("Tag path: accounts/{id}/containers/{id}/workspaces/{id}/tags/{tag_id}")),
				mcp.WithString("tag_body", mcp.Required(), mcp.Description("JSON object with updated tag definition")),
			),
			Handler: g.handleUpdateTag,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("delete_tag",
				mcp.WithDescription("Delete a tag from a GTM workspace."),
				mcp.WithString("tag_path", mcp.Required(), mcp.Description("Tag path: accounts/{id}/containers/{id}/workspaces/{id}/tags/{tag_id}")),
			),
			Handler: g.handleDeleteTag,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("list_triggers",
				mcp.WithDescription("List all triggers in a GTM workspace."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
			),
			Handler: g.handleListTriggers,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("create_trigger",
				mcp.WithDescription("Create a new trigger in a GTM workspace."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
				mcp.WithString("trigger_body", mcp.Required(), mcp.Description("JSON object with trigger definition (name, type, customEventFilter[], etc.)")),
			),
			Handler: g.handleCreateTrigger,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("list_variables",
				mcp.WithDescription("List all variables in a GTM workspace."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
			),
			Handler: g.handleListVariables,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("create_variable",
				mcp.WithDescription("Create a new variable in a GTM workspace."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
				mcp.WithString("variable_body", mcp.Required(), mcp.Description("JSON object with variable definition (name, type, parameter[], etc.)")),
			),
			Handler: g.handleCreateVariable,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_version",
				mcp.WithDescription("Create a new container version from the current workspace state."),
				mcp.WithString("workspace_path", mcp.Required(), mcp.Description("Workspace path: accounts/{id}/containers/{id}/workspaces/{id}")),
				mcp.WithString("name", mcp.Required(), mcp.Description("Version name")),
				mcp.WithString("notes", mcp.Description("Version description/notes")),
			),
			Handler: g.handleCreateVersion,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("publish_version",
				mcp.WithDescription("Publish a container version to make it live."),
				mcp.WithString("version_path", mcp.Required(), mcp.Description("Version path: accounts/{id}/containers/{id}/versions/{version_id}")),
			),
			Handler: g.handlePublishVersion,
			Access:  AccessWrite,
		},
	}
}

// --- HTTP helpers ---

func (g *GoogleTagManager) doGTM(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	token, err := g.google.Token(ctx)
	if err != nil {
		return nil, 0, err
	}

	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}

	reqURL := g.baseURL + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, method, reqURL, reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		g.google.Reject(token)
	}

	data, marker, err := readBodyLimited(resp, gtmMaxBody, "google-tagmanager-response.json", "google-tagmanager")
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

func gtmResult(data []byte, status int, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status >= 400 {
		return mcp.NewToolResultError(fmt.Sprintf("GTM API error (HTTP %d): %s", status, data)), nil
	}
	// Pretty-print JSON
	var buf bytes.Buffer
	if json.Indent(&buf, data, "", "  ") == nil {
		return mcp.NewToolResultText(buf.String()), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// --- Handlers ---

func (g *GoogleTagManager) handleListAccounts(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return gtmResult(g.doGTM(ctx, http.MethodGet, "accounts", nil))
}

func (g *GoogleTagManager) handleListContainers(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	accountID, _ := req.RequireString("account_id")
	return gtmResult(g.doGTM(ctx, http.MethodGet, fmt.Sprintf("accounts/%s/containers", accountID), nil))
}

func (g *GoogleTagManager) handleListWorkspaces(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("container_path")
	return gtmResult(g.doGTM(ctx, http.MethodGet, path+"/workspaces", nil))
}

func (g *GoogleTagManager) handleListTags(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	return gtmResult(g.doGTM(ctx, http.MethodGet, path+"/tags", nil))
}

func (g *GoogleTagManager) handleCreateTag(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	bodyStr, _ := req.RequireString("tag_body")
	var body any
	if err := json.Unmarshal([]byte(bodyStr), &body); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid tag_body JSON: %v", err)), nil
	}
	return gtmResult(g.doGTM(ctx, http.MethodPost, path+"/tags", body))
}

func (g *GoogleTagManager) handleUpdateTag(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("tag_path")
	bodyStr, _ := req.RequireString("tag_body")
	var body any
	if err := json.Unmarshal([]byte(bodyStr), &body); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid tag_body JSON: %v", err)), nil
	}
	return gtmResult(g.doGTM(ctx, http.MethodPut, path, body))
}

func (g *GoogleTagManager) handleDeleteTag(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("tag_path")
	return gtmResult(g.doGTM(ctx, http.MethodDelete, path, nil))
}

func (g *GoogleTagManager) handleListTriggers(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	return gtmResult(g.doGTM(ctx, http.MethodGet, path+"/triggers", nil))
}

func (g *GoogleTagManager) handleCreateTrigger(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	bodyStr, _ := req.RequireString("trigger_body")
	var body any
	if err := json.Unmarshal([]byte(bodyStr), &body); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid trigger_body JSON: %v", err)), nil
	}
	return gtmResult(g.doGTM(ctx, http.MethodPost, path+"/triggers", body))
}

func (g *GoogleTagManager) handleListVariables(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	return gtmResult(g.doGTM(ctx, http.MethodGet, path+"/variables", nil))
}

func (g *GoogleTagManager) handleCreateVariable(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	bodyStr, _ := req.RequireString("variable_body")
	var body any
	if err := json.Unmarshal([]byte(bodyStr), &body); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid variable_body JSON: %v", err)), nil
	}
	return gtmResult(g.doGTM(ctx, http.MethodPost, path+"/variables", body))
}

func (g *GoogleTagManager) handleCreateVersion(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("workspace_path")
	name, _ := req.RequireString("name")
	notes, _ := req.GetArguments()["notes"].(string)
	body := map[string]string{"name": name}
	if notes != "" {
		body["notes"] = notes
	}
	return gtmResult(g.doGTM(ctx, http.MethodPost, path+":create_version", body))
}

func (g *GoogleTagManager) handlePublishVersion(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, _ := req.RequireString("version_path")
	return gtmResult(g.doGTM(ctx, http.MethodPost, path+":publish", nil))
}

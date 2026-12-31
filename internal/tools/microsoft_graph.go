package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/blob"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

const (
	graphBaseURL = "https://graph.microsoft.com/v1.0"
	graphAuthURL = "https://login.microsoftonline.com/common/oauth2/v2.0"
	// GraphDefaultScopes is the default scope set requested when a
	// microsoft-graph connection has no explicit scopes configured. It covers
	// the Mail and Calendar tools exposed by mux today. If a connection points
	// at an Azure app that grants additional permissions (Files, Teams, …),
	// the user must override this via the Scopes connection field to request
	// them. Updating the default requires re-authenticating existing
	// connections so the new scopes are present in the refresh token.
	GraphDefaultScopes = "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Read https://graph.microsoft.com/Mail.ReadWrite https://graph.microsoft.com/Mail.Send https://graph.microsoft.com/Calendars.ReadWrite https://graph.microsoft.com/Calendars.Read.Shared offline_access"
	graphMaxBody       = 8 * 1024 * 1024 // 8 MB — needed when body (full HTML) is in $select
	graphRefreshBuf    = 5 * time.Minute
)

var graphLog = logging.For("microsoft-graph")

// MicrosoftGraph wraps the Microsoft Graph REST API as MCP tools.
type MicrosoftGraph struct {
	client *http.Client
	// uploadClient carries the byte ranges of an attachment upload session:
	// the same transport, no overall timeout — a range is a few MB and the
	// line may be slow; the transport's ResponseHeaderTimeout still bounds
	// the wait once a range is written.
	uploadClient *http.Client
	// downloadClient streams attachment content: the same transport, no
	// overall timeout — the handler ends a transfer that stalls. Redirects
	// are followed (graphDownloadRedirect): Go itself drops the
	// Authorization header once the host is neither the first one nor a
	// subdomain of it, and the policy removes the Referer, which would hand
	// the Graph URL with its message and attachment ids to the target.
	downloadClient *http.Client
	// baseURL is the Graph endpoint every request is built on; the constant
	// in production, a test server in tests.
	baseURL  string
	name     string
	clientID string
	scopes   string

	mu          sync.Mutex // guards accessToken + tokenExpiry
	refreshMu   sync.Mutex // serializes refresh attempts
	accessToken string
	tokenExpiry time.Time
}

// NewMicrosoftGraph creates a Microsoft Graph connection.
// The connection's ClientID (Azure App Registration ID) must be set — there
// is no longer a built-in default. Scopes fall back to GraphDefaultScopes
// (mail + calendar) if not configured; users with an app granting additional
// permissions should set Scopes explicitly.
func NewMicrosoftGraph(conn config.Connection, dialer Dialer) (*MicrosoftGraph, error) {
	if conn.ClientID == "" {
		return nil, fmt.Errorf("microsoft-graph connection %q: client_id (Azure App Registration ID) is required", conn.Name)
	}

	transport := &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if dialer != nil {
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}

	scopes := conn.Scopes
	if scopes == "" {
		scopes = GraphDefaultScopes
	}

	// One recorded transport for the three clients: they differ in their
	// deadlines and redirect policies, not in what is recorded of a request.
	recorded := telemetry.Transport(transport)
	mg := &MicrosoftGraph{
		client: &http.Client{
			Transport: recorded,
			Timeout:   30 * time.Second,
		},
		uploadClient: &http.Client{
			Transport: recorded,
			// The pre-authenticated upload URL is followed as given; a redirect
			// would replay the range body to another host, so stop at it.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		downloadClient: &http.Client{Transport: recorded, CheckRedirect: graphDownloadRedirect},
		baseURL:        graphBaseURL,
		name:           conn.Name,
		clientID:       conn.ClientID,
		scopes:         scopes,
	}

	// Try to eagerly refresh token from keychain
	if rt, err := config.GetSecret(conn.Name + "-oauth-refresh-token"); err == nil && rt != "" {
		if err := mg.refreshAccessToken(context.Background(), rt); err != nil {
			graphLog.Warn("eager token refresh failed", "connection", conn.Name, logging.Err(err))
		}
	}

	return mg, nil
}

// Tools returns the MCP tools for the Microsoft Graph connection.
func (mg *MicrosoftGraph) Tools() []ToolDef {
	tools := []ToolDef{
		{
			Tool:    mcp.NewTool("auth_status", mcp.WithDescription("Check Microsoft Graph authentication status.")),
			Handler: mg.handleAuthStatus,
			Access:  AccessRead,
		},
		{
			Tool:    mcp.NewTool("auth_login", mcp.WithDescription("Start Microsoft OAuth device code flow. Returns a user_code to enter at the verification URL.")),
			Handler: mg.handleAuthLogin,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("auth_poll",
				mcp.WithDescription("Poll for device code flow completion. Returns: pending, success, declined, or expired."),
				mcp.WithString("device_code", mcp.Required(), mcp.Description("Device code from auth_login")),
			),
			Handler: mg.handleAuthPoll,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("list_conversations",
				mcp.WithDescription("List conversations (grouped by thread) in a mail folder. Defaults to Inbox. Reads a window of the newest messages (up to 250 per call); page backwards with offset (250, 500, …) until the folder's totalItemCount from list_mail_folders is reached."),
				mcp.WithNumber("limit", mcp.Description("Max conversations to return (default: 20). The window fetched is limit*3 messages, capped at 250.")),
				mcp.WithNumber("offset", mcp.Description("Skip this many of the newest messages before reading the window (default: 0). Counts messages, not conversations — a thread can appear on two adjacent pages.")),
				mcp.WithString("folder_id", mcp.Description("Mail folder ID to list (default: Inbox). Use list_mail_folders to discover folder IDs.")),
			),
			Handler: mg.handleListConversations,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("search_messages",
				mcp.WithDescription("Search messages using KQL. Examples: subject:audit, from:john@example.com, subject:\"exact phrase\", hasAttachments:true. Results grouped by conversation, ordered by relevance (not date). By default searches all mail folders; pass folder_id to scope to one folder."),
				mcp.WithString("query", mcp.Required(), mcp.Description("KQL search query (do not wrap in quotes — pass raw KQL)")),
				mcp.WithNumber("limit", mcp.Description("Max conversations to return (default: 25)")),
				mcp.WithString("folder_id", mcp.Description("Optional mail folder ID to restrict search to. Default: all folders.")),
			),
			Handler: mg.handleSearchMessages,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_mail_folders",
				mcp.WithDescription("List mail folders in the mailbox. Returns id, displayName, parentFolderId, totalItemCount, unreadItemCount. Use this to discover folder IDs for folder_id parameters on list_conversations and search_messages."),
				mcp.WithBoolean("include_children", mcp.Description("If true, also lists child folders recursively. Default: false (top-level only).")),
			),
			Handler: mg.handleListMailFolders,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("get_conversation",
				mcp.WithDescription("Get all messages in a conversation, with full body. Scans recent messages across all mail folders by default; pass folder_id to scope to a single folder. For a specific older or archived message, use get_message (direct fetch by ID, no scan window)."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("folder_id", mcp.Description("Optional mail folder to scope the lookup to — a folder ID from list_mail_folders or a well-known name like \"inbox\"/\"archive\". Default: search all folders.")),
			),
			Handler: mg.handleGetConversation,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("get_message",
				mcp.WithDescription("Get a single message by ID with full body, regardless of which folder it lives in. Use this to fetch the complete body of a message found via search_messages (which returns only bodyPreview), including archived mail."),
				mcp.WithString("message_id", mcp.Required(), mcp.Description("Message ID (e.g. from search_messages or a conversation's messageIds)")),
			),
			Handler: mg.handleGetMessage,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("archive_conversation",
				mcp.WithDescription("Move all inbox messages of a conversation to Archive."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
			),
			Handler: mg.handleArchiveConversation,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("delete_conversation",
				mcp.WithDescription("Delete all inbox messages of a conversation."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
			),
			Handler: mg.handleDeleteConversation,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_reply_draft",
				mcp.WithDescription("Create a reply draft for the latest message in a conversation, optionally with attachments. Does NOT send."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("body", mcp.Required(), mcp.Description("Reply body. Can be HTML or plain text (newlines are auto-converted to <br>).")),
				attachmentsOption(graphAttachmentsDescription),
			),
			Handler: mg.handleCreateReplyDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_draft",
				mcp.WithDescription("Create a new email draft from scratch, optionally with attachments. Does NOT send."),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("subject", mcp.Required(), mcp.Description("Email subject")),
				mcp.WithString("body", mcp.Required(), mcp.Description("Email body. Can be HTML or plain text (newlines are auto-converted to <br>).")),
				mcp.WithString("cc", mcp.Description("CC recipient(s), comma-separated (optional)")),
				mcp.WithString("bcc", mcp.Description("BCC recipient(s), comma-separated (optional)")),
				attachmentsOption(graphAttachmentsDescription),
			),
			Handler: mg.handleCreateDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_forward_draft",
				mcp.WithDescription("Create a forward draft for the latest message in a conversation, optionally with attachments. Does NOT send."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("body", mcp.Description("Optional comment. Can be HTML or plain text (newlines are auto-converted to <br>).")),
				mcp.WithString("cc", mcp.Description("CC recipient(s), comma-separated (optional)")),
				mcp.WithString("bcc", mcp.Description("BCC recipient(s), comma-separated (optional)")),
				attachmentsOption(graphAttachmentsDescription),
			),
			Handler: mg.handleCreateForwardDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("send_draft",
				mcp.WithDescription("Send an existing draft message (e.g. one created by create_draft, create_reply_draft, or create_forward_draft). This dispatches the email immediately and moves it to Sent Items."),
				mcp.WithString("draft_id", mcp.Required(), mcp.Description("Draft message ID returned by create_draft / create_reply_draft / create_forward_draft")),
			),
			Handler: mg.handleSendDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("list_attachments",
				mcp.WithDescription("List attachments of a specific message. Returns name, size, content type, and ID for each attachment."),
				mcp.WithString("message_id", mcp.Required(), mcp.Description("Message ID")),
			),
			Handler: mg.handleListAttachments,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("get_attachment",
				mcp.WithDescription("Get the content of a specific attachment. A file attachment (#microsoft.graph.fileAttachment) comes back as JSON with the bytes stored as a blob you fetch from mux (fields blob, blobUrl, blobRef); images up to 5 MB also as image content to look at. With output_file the bytes go to that path instead — the way to hand a file to an agent that shares a folder with the machine running mux but cannot reach mux's loopback listener. Item and reference attachments return their JSON as is; output_file is an error for them. The content is streamed, so a path takes an attachment of any size the mailbox delivers and a blob one up to the store's per-blob cap (256 MiB unless configured otherwise); a download that delivers nothing for a minute is given up. A file at a path is complete only once the call has returned. A stdio instance without a blob store returns contentBytes as base64 unless output_file names a path — up to 6 MiB; a larger attachment needs output_file with a path there."),
				mcp.WithString("message_id", mcp.Required(), mcp.Description("Message ID")),
				mcp.WithString("attachment_id", mcp.Required(), mcp.Description("Attachment ID from list_attachments")),
				mcp.WithString("output_file", mcp.Description("Save the file attachment instead of returning its bytes: an absolute path on the machine running mux (on Windows with a drive letter, C:\\…; ~/ expands to the home directory) — it must not exist, missing directories are created — or \"blob\" for a blob you fetch from mux. From a sandbox, give the shared folder's path on that machine, not where the folder is mounted for you; the path in the result is the machine's too. A stdio instance without its HTTP listener has no blob store; there a path keeps the bytes out of the response, and is the only way for an attachment over 6 MiB.")),
			),
			Handler: mg.handleGetAttachment,
			Access:  AccessRead,
		},
	}
	tools = append(tools, mg.sharePointTools()...)
	tools = append(tools, mg.calendarTools()...)
	return tools
}

// --- Auth handlers ---

func (mg *MicrosoftGraph) handleAuthStatus(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rt, err := config.GetSecret(mg.name + "-oauth-refresh-token")
	if err != nil || rt == "" {
		return jsonResult(map[string]any{"authenticated": false})
	}

	mg.mu.Lock()
	hasToken := mg.accessToken != "" && time.Now().Before(mg.tokenExpiry)
	mg.mu.Unlock()

	if !hasToken {
		if err := mg.refreshAccessToken(ctx, rt); err != nil {
			return jsonResult(map[string]any{"authenticated": false, "error": "refresh failed: " + err.Error()})
		}
	}

	// Verify by calling /me
	data, status, err := mg.doGraph(ctx, http.MethodGet, "/me?$select=displayName,mail", nil)
	if err != nil {
		return jsonResult(map[string]any{"authenticated": false, "error": "graph API unreachable: " + err.Error()})
	}
	if status != http.StatusOK {
		return jsonResult(map[string]any{"authenticated": false, "error": fmt.Sprintf("graph API returned HTTP %d: %s", status, string(data))})
	}

	var me struct {
		DisplayName string `json:"displayName"`
		Mail        string `json:"mail"`
	}
	if err := json.Unmarshal(data, &me); err != nil {
		return jsonResult(map[string]any{"authenticated": true, "error": "parse /me: " + err.Error()})
	}

	return jsonResult(map[string]any{
		"authenticated": true,
		"displayName":   me.DisplayName,
		"mail":          me.Mail,
	})
}

func (mg *MicrosoftGraph) handleAuthLogin(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	form := url.Values{
		"client_id": {mg.clientID},
		"scope":     {mg.scopes},
	}

	resp, err := mg.postForm(ctx, graphAuthURL+"/devicecode", form)
	if err != nil {
		return mcp.NewToolResultError("device code request failed: " + err.Error()), nil
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, graphMaxBody))
	if resp.StatusCode != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("device code error (HTTP %d): %s", resp.StatusCode, string(body))), nil
	}

	var result struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		Message         string `json:"message"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return mcp.NewToolResultError("parse device code response: " + err.Error()), nil
	}

	return jsonResult(map[string]any{
		"device_code":      result.DeviceCode,
		"user_code":        result.UserCode,
		"verification_uri": result.VerificationURI,
		"message":          result.Message,
	})
}

func (mg *MicrosoftGraph) handleAuthPoll(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	deviceCode, _ := req.RequireString("device_code")
	if deviceCode == "" {
		return mcp.NewToolResultError("device_code is required"), nil
	}

	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {mg.clientID},
		"device_code": {deviceCode},
	}

	// Not ended with the call: the answer to a redeemed device code carries
	// the tokens, and they are issued once.
	resp, err := mg.postForm(context.WithoutCancel(ctx), graphAuthURL+"/token", form)
	if err != nil {
		return mcp.NewToolResultError("token poll failed: " + err.Error()), nil
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, graphMaxBody))

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return mcp.NewToolResultError("parse token response: " + err.Error()), nil
	}

	switch tokenResp.Error {
	case "authorization_pending":
		return jsonResult(map[string]any{"status": "pending"})
	case "authorization_declined":
		return jsonResult(map[string]any{"status": "declined"})
	case "expired_token":
		return jsonResult(map[string]any{"status": "expired"})
	case "":
		// Success — store tokens
		if err := config.SaveSecret(mg.name+"-oauth-refresh-token", tokenResp.RefreshToken); err != nil {
			return mcp.NewToolResultError("failed to store refresh token: " + err.Error()), nil
		}

		mg.mu.Lock()
		mg.accessToken = tokenResp.AccessToken
		mg.tokenExpiry = time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		mg.mu.Unlock()

		return jsonResult(map[string]any{"status": "success"})
	default:
		return mcp.NewToolResultError(fmt.Sprintf("auth error: %s — %s", tokenResp.Error, string(body))), nil
	}
}

// --- Mail handlers ---

func (mg *MicrosoftGraph) handleSearchMessages(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, _ := req.RequireString("query")
	if query == "" {
		return mcp.NewToolResultError("query is required"), nil
	}

	limit := 25
	if v, ok := req.GetArguments()["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}

	fetchCount := limit * 3
	if fetchCount > 250 {
		fetchCount = 250
	}

	folderID := strings.TrimSpace(req.GetString("folder_id", ""))

	fields := "id,conversationId,subject,from,toRecipients,ccRecipients,bccRecipients,receivedDateTime,isRead,flag,bodyPreview"
	// $search uses KQL; $orderby is not supported with $search.
	// The query is passed as-is to allow raw KQL (subject:text, from:email, etc.).
	// Wrapping in outer quotes is required by the OData $search protocol.
	escaped := strings.ReplaceAll(query, `"`, `\"`)
	searchParam := url.QueryEscape(`"` + escaped + `"`)
	basePath := "/me/messages"
	if folderID != "" {
		basePath = "/me/mailFolders/" + url.PathEscape(folderID) + "/messages"
	}
	path := fmt.Sprintf("%s?$search=%s&$select=%s&$top=%d", basePath, searchParam, fields, fetchCount)

	data, status, err := mg.doGraph(ctx, http.MethodGet, path, nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Graph API error (HTTP %d): %s", status, string(data))), nil
	}

	var resp struct {
		Value []graphRawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return mcp.NewToolResultError("parse messages: " + err.Error()), nil
	}

	conversations := groupByConversation(resp.Value, limit)
	return jsonResult(conversations)
}

func (mg *MicrosoftGraph) handleListConversations(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit := 20
	if v, ok := req.GetArguments()["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}

	// Fetch more messages than requested to account for multi-message conversations
	fetchCount := limit * 3
	if fetchCount > 250 {
		fetchCount = 250
	}
	offset := 0
	if v, ok := req.GetArguments()["offset"].(float64); ok && v > 0 {
		offset = int(v)
	}

	folderID := strings.TrimSpace(req.GetString("folder_id", ""))
	if folderID == "" {
		folderID = "inbox" // well-known folder name accepted by Graph
	}

	fields := "id,conversationId,subject,from,toRecipients,ccRecipients,bccRecipients,receivedDateTime,isRead,flag,bodyPreview"
	path := fmt.Sprintf("/me/mailFolders/%s/messages?$top=%d&$orderby=receivedDateTime+desc&$select=%s", url.PathEscape(folderID), fetchCount, fields)
	if offset > 0 {
		path += fmt.Sprintf("&$skip=%d", offset)
	}

	data, status, err := mg.doGraph(ctx, http.MethodGet, path, nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Graph API error (HTTP %d): %s", status, string(data))), nil
	}

	var resp struct {
		Value []graphRawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return mcp.NewToolResultError("parse messages: " + err.Error()), nil
	}

	conversations := groupByConversation(resp.Value, limit)
	return jsonResult(conversations)
}

// mailFolderInfo is the minimal shape returned by list_mail_folders.
type mailFolderInfo struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	ParentFolderID   string `json:"parentFolderId,omitempty"`
	TotalItemCount   int    `json:"totalItemCount"`
	UnreadItemCount  int    `json:"unreadItemCount"`
	ChildFolderCount int    `json:"childFolderCount,omitempty"`
}

// maxMailFolderDepth caps recursion in list_mail_folders to guard against
// pathologically deep folder trees. Real Outlook mailboxes rarely exceed 5
// levels; 10 gives plenty of headroom without risking runaway API calls.
const maxMailFolderDepth = 10

func (mg *MicrosoftGraph) handleListMailFolders(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	includeChildren := false
	if v, ok := req.GetArguments()["include_children"].(bool); ok {
		includeChildren = v
	}

	folders, err := mg.fetchMailFolders(ctx, "", includeChildren, 0)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return jsonResult(folders)
}

// fetchMailFolders retrieves folders under parentID (empty = root). If recurse
// is true, children of each folder are fetched too (depth-first, depth-capped
// at maxMailFolderDepth).
func (mg *MicrosoftGraph) fetchMailFolders(ctx context.Context, parentID string, recurse bool, depth int) ([]mailFolderInfo, error) {
	path := "/me/mailFolders?$top=100&$select=id,displayName,parentFolderId,totalItemCount,unreadItemCount,childFolderCount"
	if parentID != "" {
		path = "/me/mailFolders/" + url.PathEscape(parentID) + "/childFolders?$top=100&$select=id,displayName,parentFolderId,totalItemCount,unreadItemCount,childFolderCount"
	}

	data, status, err := mg.doGraph(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("Graph API error (HTTP %d): %s", status, string(data))
	}

	var resp struct {
		Value []mailFolderInfo `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse mail folders: %w", err)
	}

	result := resp.Value
	if recurse && depth < maxMailFolderDepth {
		for i := range resp.Value {
			if resp.Value[i].ChildFolderCount == 0 {
				continue
			}
			children, err := mg.fetchMailFolders(ctx, resp.Value[i].ID, true, depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, children...)
		}
	}
	return result, nil
}

func (mg *MicrosoftGraph) handleGetConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}

	folderID := strings.TrimSpace(req.GetString("folder_id", ""))
	msgs, err := mg.getConversationMessages(ctx, convID, "id,subject,from,toRecipients,ccRecipients,bccRecipients,receivedDateTime,isRead,flag,bodyPreview,body,hasAttachments", folderID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if len(msgs) == 0 {
		return mcp.NewToolResultError(fmt.Sprintf("no messages found for conversation %s — it may be older than the scan window; fetch a specific message with get_message instead", convID)), nil
	}

	return jsonResult(msgs)
}

func (mg *MicrosoftGraph) handleGetMessage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	msgID, _ := req.RequireString("message_id")
	if msgID == "" {
		return mcp.NewToolResultError("message_id is required"), nil
	}

	// Fetch by message ID directly — works across all folders (archive, sent, …),
	// unlike the folder-scoped conversation lookup. Same field set as get_conversation.
	fields := "id,conversationId,subject,from,toRecipients,ccRecipients,bccRecipients,receivedDateTime,isRead,flag,bodyPreview,body,hasAttachments"
	path := "/me/messages/" + url.PathEscape(msgID) + "?$select=" + fields

	data, status, err := mg.doGraph(ctx, http.MethodGet, path, nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Graph API error (HTTP %d): %s", status, string(data))), nil
	}

	var msg graphRawMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return mcp.NewToolResultError("parse message: " + err.Error()), nil
	}

	return jsonResult(msg)
}

func (mg *MicrosoftGraph) handleArchiveConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}

	archiveID, err := mg.getArchiveFolderID(ctx)
	if err != nil {
		return mcp.NewToolResultError("find archive folder: " + err.Error()), nil
	}

	msgs, err := mg.getConversationMessages(ctx, convID, "id", "inbox")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if len(msgs) == 0 {
		return mcp.NewToolResultError(fmt.Sprintf("no inbox messages found for conversation %s — it may be older than the scan window", convID)), nil
	}

	moved := 0
	for _, m := range msgs {
		payload := map[string]string{"destinationId": archiveID}
		_, status, err := mg.doGraph(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(m.ID)+"/move", payload)
		if err == nil && status == http.StatusCreated {
			moved++
		}
	}

	return jsonResult(map[string]any{"archived": moved, "total": len(msgs)})
}

func (mg *MicrosoftGraph) handleDeleteConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}

	msgs, err := mg.getConversationMessages(ctx, convID, "id", "inbox")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if len(msgs) == 0 {
		return mcp.NewToolResultError(fmt.Sprintf("no inbox messages found for conversation %s — it may be older than the scan window", convID)), nil
	}

	deleted := 0
	for _, m := range msgs {
		_, status, err := mg.doGraph(ctx, http.MethodDelete, "/me/messages/"+url.PathEscape(m.ID), nil)
		if err == nil && (status == http.StatusNoContent || status == http.StatusOK) {
			deleted++
		}
	}

	return jsonResult(map[string]any{"deleted": deleted, "total": len(msgs)})
}

func (mg *MicrosoftGraph) handleCreateReplyDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	body, _ := req.RequireString("body")
	if convID == "" || body == "" {
		return mcp.NewToolResultError("conversation_id and body are required"), nil
	}
	files, err := parseGraphAttachments(req)
	if err != nil {
		markAttachmentRefusal(ctx, err)
		return mcp.NewToolResultError(err.Error()), nil
	}

	latest, err := mg.getLatestMessage(ctx, convID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	payload := map[string]string{"comment": plainToHTML(body)}
	data, status, err := mg.doGraph(ctx, http.MethodPost, "/me/messages/"+latest.ID+"/createReply", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusCreated {
		return mcp.NewToolResultError(fmt.Sprintf("createReply failed (HTTP %d): %s", status, string(data))), nil
	}

	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &draft); err != nil {
		return mcp.NewToolResultError("parse reply draft: " + err.Error()), nil
	}

	return mg.draftResult(ctx, map[string]any{"draft_id": draft.ID, "reply_to": latest.ID}, draft.ID, files)
}

func (mg *MicrosoftGraph) handleCreateDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	to, _ := req.RequireString("to")
	subject, _ := req.RequireString("subject")
	body, _ := req.RequireString("body")
	if to == "" || subject == "" || body == "" {
		return mcp.NewToolResultError("to, subject, and body are required"), nil
	}

	toRcpts := parseRecipients(to)
	if len(toRcpts) == 0 {
		return mcp.NewToolResultError("to must contain at least one valid email address"), nil
	}
	files, err := parseGraphAttachments(req)
	if err != nil {
		markAttachmentRefusal(ctx, err)
		return mcp.NewToolResultError(err.Error()), nil
	}

	payload := map[string]any{
		"subject": subject,
		"body": map[string]string{
			"contentType": "HTML",
			"content":     plainToHTML(body),
		},
		"toRecipients": toRcpts,
	}
	if cc, ok := req.GetArguments()["cc"].(string); ok && cc != "" {
		payload["ccRecipients"] = parseRecipients(cc)
	}
	if bcc, ok := req.GetArguments()["bcc"].(string); ok && bcc != "" {
		payload["bccRecipients"] = parseRecipients(bcc)
	}

	data, status, err := mg.doGraph(ctx, http.MethodPost, "/me/messages", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusCreated {
		return mcp.NewToolResultError(fmt.Sprintf("create draft failed (HTTP %d): %s", status, string(data))), nil
	}

	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &draft); err != nil {
		return mcp.NewToolResultError("parse draft: " + err.Error()), nil
	}

	return mg.draftResult(ctx, map[string]any{"draft_id": draft.ID, "to": to, "subject": subject}, draft.ID, files)
}

func (mg *MicrosoftGraph) handleCreateForwardDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	to, _ := req.RequireString("to")
	if convID == "" || to == "" {
		return mcp.NewToolResultError("conversation_id and to are required"), nil
	}

	comment := ""
	if v, ok := req.GetArguments()["body"].(string); ok {
		comment = v
	}
	// Recipients and files are checked before anything is created, so a
	// wrong call leaves no draft behind.
	toRcpts := parseRecipients(to)
	if len(toRcpts) == 0 {
		return mcp.NewToolResultError("to must contain at least one valid email address"), nil
	}
	files, err := parseGraphAttachments(req)
	if err != nil {
		markAttachmentRefusal(ctx, err)
		return mcp.NewToolResultError(err.Error()), nil
	}

	latest, err := mg.getLatestMessage(ctx, convID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Create forward draft
	payload := map[string]string{"comment": plainToHTML(comment)}
	data, status, err := mg.doGraph(ctx, http.MethodPost, "/me/messages/"+latest.ID+"/createForward", payload)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusCreated {
		return mcp.NewToolResultError(fmt.Sprintf("createForward failed (HTTP %d): %s", status, string(data))), nil
	}

	var draft struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &draft); err != nil {
		return mcp.NewToolResultError("parse forward draft: " + err.Error()), nil
	}

	// Set recipients on draft
	rcptPayload := map[string]any{
		"toRecipients": toRcpts,
	}
	if cc, ok := req.GetArguments()["cc"].(string); ok && cc != "" {
		rcptPayload["ccRecipients"] = parseRecipients(cc)
	}
	if bcc, ok := req.GetArguments()["bcc"].(string); ok && bcc != "" {
		rcptPayload["bccRecipients"] = parseRecipients(bcc)
	}
	_, status, err = mg.doGraph(ctx, http.MethodPatch, "/me/messages/"+draft.ID, rcptPayload)
	if err != nil {
		return mcp.NewToolResultError("set recipients: " + err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("set recipients failed (HTTP %d)", status)), nil
	}

	return mg.draftResult(ctx, map[string]any{"draft_id": draft.ID, "forward_from": latest.ID, "to": to}, draft.ID, files)
}

func (mg *MicrosoftGraph) handleSendDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	draftID, _ := req.RequireString("draft_id")
	if draftID == "" {
		return mcp.NewToolResultError("draft_id is required"), nil
	}

	data, status, err := mg.doGraph(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(draftID)+"/send", nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// Graph returns 202 Accepted on success; the message moves to Sent Items.
	if status != http.StatusAccepted {
		return mcp.NewToolResultError(fmt.Sprintf("send failed (HTTP %d): %s", status, string(data))), nil
	}

	return jsonResult(map[string]any{"sent": true, "draft_id": draftID})
}

// --- HTTP helpers ---

// ensureAccessToken checks the cached token and refreshes if needed.
// Uses refreshMu to serialize concurrent refresh attempts.
func (mg *MicrosoftGraph) ensureAccessToken(ctx context.Context) error {
	mg.mu.Lock()
	valid := mg.accessToken != "" && time.Now().Add(graphRefreshBuf).Before(mg.tokenExpiry)
	mg.mu.Unlock()
	if valid {
		return nil
	}

	// Serialize refreshes — only one goroutine refreshes at a time
	mg.refreshMu.Lock()
	defer mg.refreshMu.Unlock()

	// Double-check after acquiring refreshMu (another goroutine may have refreshed)
	mg.mu.Lock()
	valid = mg.accessToken != "" && time.Now().Add(graphRefreshBuf).Before(mg.tokenExpiry)
	mg.mu.Unlock()
	if valid {
		return nil
	}

	rt, err := config.GetSecret(mg.name + "-oauth-refresh-token")
	if err != nil || rt == "" {
		return fmt.Errorf("not authenticated — use auth_login")
	}

	return mg.refreshAccessToken(ctx, rt)
}

// refreshAccessToken exchanges a refresh token for a new access token.
// Must NOT be called while mg.mu is held.
func (mg *MicrosoftGraph) refreshAccessToken(ctx context.Context, refreshToken string) error {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {mg.clientID},
		"refresh_token": {refreshToken},
		"scope":         {mg.scopes},
	}

	// Not ended with the call that happened to trigger it: the refreshed
	// token serves every call, and the answer may carry a rotated refresh
	// token that has to be stored. The client's timeout bounds the request.
	resp, err := mg.postForm(context.WithoutCancel(ctx), graphAuthURL+"/token", form)
	if err != nil {
		return fmt.Errorf("refresh request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, graphMaxBody))

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return fmt.Errorf("parse token response: %w", err)
	}
	if tokenResp.Error != "" {
		return fmt.Errorf("token refresh error: %s", tokenResp.Error)
	}

	// Store rotated refresh token
	if tokenResp.RefreshToken != "" {
		if err := config.SaveSecret(mg.name+"-oauth-refresh-token", tokenResp.RefreshToken); err != nil {
			graphLog.WarnContext(ctx, "persisting the rotated refresh token failed", "connection", mg.name, logging.Err(err))
		}
	}

	mg.mu.Lock()
	mg.accessToken = tokenResp.AccessToken
	mg.tokenExpiry = time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	mg.mu.Unlock()

	return nil
}

// postForm posts a form to the identity platform, as http.Client.PostForm
// does, with a context: the request is recorded as an operation of the call
// ctx belongs to.
func (mg *MicrosoftGraph) postForm(ctx context.Context, endpoint string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return mg.client.Do(req)
}

func (mg *MicrosoftGraph) doGraph(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	data, status, _, err := mg.doGraphFull(ctx, nil, method, path, body)
	return data, status, err
}

// doGraphFull is doGraph with the response headers (for callers that read
// Retry-After or Location) and a choice of client: nil uses the default one
// with its 30 s per-request timeout; the attachment writes pass uploadClient,
// which has no overall deadline because a few-MB body on a slow line needs
// more than 30 s.
func (mg *MicrosoftGraph) doGraphFull(ctx context.Context, client *http.Client, method, path string, body any) ([]byte, int, http.Header, error) {
	if client == nil {
		client = mg.client
	}
	if err := mg.ensureAccessToken(ctx); err != nil {
		return nil, 0, nil, err
	}

	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, mg.baseURL+path, reqBody)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create request: %w", err)
	}

	mg.mu.Lock()
	token := mg.accessToken
	mg.mu.Unlock()

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("ConsistencyLevel", "eventual") // Required for $search queries; harmless for other requests
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, graphMaxBody))
	if err != nil {
		return nil, resp.StatusCode, resp.Header, fmt.Errorf("read response: %w", err)
	}

	return data, resp.StatusCode, resp.Header, nil
}

// --- Conversation helpers ---

func (mg *MicrosoftGraph) getConversationMessages(ctx context.Context, convID, fields, folderID string) ([]graphRawMessage, error) {
	// Preferred path: $filter on conversationId without $orderby — Graph rejects the
	// combination with InefficientFilter, but the plain filter is served from an index
	// and finds the thread regardless of how old it is. Falls back to a newest-first
	// scan (client-side filter) if the filter request fails.
	selectFields := fields + ",conversationId"
	// Reduce page size when fetching full body to avoid hitting response size limits.
	pageSize := 250
	if strings.Contains(fields, "body") {
		pageSize = 25
	}
	basePath := "/me/messages"
	if folderID != "" {
		basePath = "/me/mailFolders/" + url.PathEscape(folderID) + "/messages"
	}

	matched, err := mg.collectMessages(ctx, fmt.Sprintf("%s?$filter=%s&$select=%s&$top=%d", basePath, conversationFilter(convID), selectFields, pageSize), convID, 8)
	if err != nil {
		graphLog.WarnContext(ctx, "conversation filter failed, scanning instead", "connection", mg.name, logging.Err(err))
		matched, err = mg.collectMessages(ctx, fmt.Sprintf("%s?$orderby=receivedDateTime+desc&$select=%s&$top=%d", basePath, selectFields, pageSize), convID, 4)
		if err != nil {
			return nil, err
		}
	}

	// Chronological order (oldest first); the API returns newest-first or index order.
	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].ReceivedDateTime < matched[j].ReceivedDateTime
	})
	return matched, nil
}

// conversationFilter builds the URL-encoded $filter value for one conversation.
// Single quotes inside an OData string literal are doubled.
func conversationFilter(convID string) string {
	return url.QueryEscape("conversationId eq '" + strings.ReplaceAll(convID, "'", "''") + "'")
}

// collectMessages walks a Graph messages listing (following @odata.nextLink up to
// maxPages) and returns the messages of the given conversation. Stops early once a
// page adds nothing after earlier matches.
func (mg *MicrosoftGraph) collectMessages(ctx context.Context, path, convID string, maxPages int) ([]graphRawMessage, error) {
	var matched []graphRawMessage
	for page := 0; path != "" && page < maxPages; page++ {
		data, status, err := mg.doGraph(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("Graph API error (HTTP %d): %s", status, string(data))
		}

		var resp struct {
			Value    []graphRawMessage `json:"value"`
			NextLink string            `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("parse messages: %w", err)
		}

		prevCount := len(matched)
		for _, m := range resp.Value {
			if m.ConversationID == convID {
				matched = append(matched, m)
			}
		}
		if prevCount > 0 && len(matched) == prevCount {
			break
		}

		if resp.NextLink != "" {
			after, ok := strings.CutPrefix(resp.NextLink, mg.baseURL)
			if !ok {
				break
			}
			path = after
		} else {
			path = ""
		}
	}
	return matched, nil
}

func (mg *MicrosoftGraph) getLatestMessage(ctx context.Context, convID string) (*graphRawMessage, error) {
	// getConversationMessages returns chronological order (oldest first)
	msgs, err := mg.getConversationMessages(ctx, convID, "id", "inbox")
	if err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("no messages found for conversation %s", convID)
	}
	return &msgs[len(msgs)-1], nil
}

func (mg *MicrosoftGraph) getArchiveFolderID(ctx context.Context) (string, error) {
	// Use the well-known folder name (locale-independent)
	data, status, err := mg.doGraph(ctx, http.MethodGet, "/me/mailFolders/archive", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("archive folder not found (HTTP %d): %s", status, string(data))
	}

	var folder struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &folder); err != nil {
		return "", fmt.Errorf("parse archive folder: %w", err)
	}
	if folder.ID == "" {
		return "", fmt.Errorf("archive folder ID is empty")
	}

	return folder.ID, nil
}

// --- Data models ---

type graphRawMessage struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversationId"`
	Subject        string `json:"subject"`
	From           struct {
		EmailAddress struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"emailAddress"`
	} `json:"from"`
	ToRecipients []struct {
		EmailAddress struct {
			Address string `json:"address"`
		} `json:"emailAddress"`
	} `json:"toRecipients"`
	CcRecipients []struct {
		EmailAddress struct {
			Address string `json:"address"`
		} `json:"emailAddress"`
	} `json:"ccRecipients"`
	BccRecipients []struct {
		EmailAddress struct {
			Address string `json:"address"`
		} `json:"emailAddress"`
	} `json:"bccRecipients"`
	ReceivedDateTime string `json:"receivedDateTime"`
	IsRead           bool   `json:"isRead"`
	Flag             struct {
		FlagStatus string `json:"flagStatus"`
	} `json:"flag"`
	BodyPreview string `json:"bodyPreview"`
	Body        *struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body,omitempty"`
	HasAttachments bool `json:"hasAttachments"`
}

type graphConversation struct {
	ConversationID string            `json:"conversationId"`
	Subject        string            `json:"subject"`
	MessageCount   int               `json:"messageCount"`
	MessageIDs     []string          `json:"messageIds"`
	Participants   []string          `json:"participants"`
	LatestMessage  graphMessageBrief `json:"latestMessage"`
	IsRead         bool              `json:"isRead"`
	IsFlagged      bool              `json:"isFlagged"`
}

type graphMessageBrief struct {
	ID          string   `json:"id"`
	Sender      string   `json:"sender"`
	SenderName  string   `json:"senderName"`
	To          []string `json:"to"`
	CC          []string `json:"cc"`
	Date        string   `json:"date"`
	BodyPreview string   `json:"bodyPreview"`
}

func groupByConversation(messages []graphRawMessage, limit int) []graphConversation {
	type convData struct {
		messages []graphRawMessage
		order    int // order of first appearance
	}

	groups := make(map[string]*convData)
	orderCounter := 0

	for _, m := range messages {
		cid := m.ConversationID
		if cid == "" {
			cid = "no-conversation-" + m.ID
		}
		if _, ok := groups[cid]; !ok {
			groups[cid] = &convData{order: orderCounter}
			orderCounter++
		}
		groups[cid].messages = append(groups[cid].messages, m)
	}

	// Sort by first-appearance order (preserves newest-first from API)
	type sortEntry struct {
		cid   string
		order int
	}
	sorted := make([]sortEntry, 0, len(groups))
	for cid, g := range groups {
		sorted = append(sorted, sortEntry{cid, g.order})
	}
	// Sort by order (stable, preserves API order)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].order < sorted[j-1].order; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}

	var result []graphConversation
	for _, entry := range sorted {
		if len(result) >= limit {
			break
		}

		g := groups[entry.cid]
		msgs := g.messages

		// Latest message is first (messages are sorted newest-first from API)
		latest := msgs[0]

		// Collect unique participants
		participantSet := make(map[string]bool)
		allRead := true
		anyFlagged := false

		for _, m := range msgs {
			if m.From.EmailAddress.Address != "" {
				participantSet[m.From.EmailAddress.Address] = true
			}
			for _, r := range m.ToRecipients {
				participantSet[r.EmailAddress.Address] = true
			}
			if !m.IsRead {
				allRead = false
			}
			if m.Flag.FlagStatus == "flagged" {
				anyFlagged = true
			}
		}

		participants := make([]string, 0, len(participantSet))
		for p := range participantSet {
			participants = append(participants, p)
		}

		to := make([]string, 0, len(latest.ToRecipients))
		for _, r := range latest.ToRecipients {
			to = append(to, r.EmailAddress.Address)
		}
		cc := make([]string, 0, len(latest.CcRecipients))
		for _, r := range latest.CcRecipients {
			cc = append(cc, r.EmailAddress.Address)
		}

		msgIDs := make([]string, len(msgs))
		for i, m := range msgs {
			msgIDs[i] = m.ID
		}

		conv := graphConversation{
			ConversationID: entry.cid,
			Subject:        latest.Subject,
			MessageCount:   len(msgs),
			MessageIDs:     msgIDs,
			Participants:   participants,
			LatestMessage: graphMessageBrief{
				ID:          latest.ID,
				Sender:      latest.From.EmailAddress.Address,
				SenderName:  latest.From.EmailAddress.Name,
				To:          to,
				CC:          cc,
				Date:        latest.ReceivedDateTime,
				BodyPreview: latest.BodyPreview,
			},
			IsRead:    allRead,
			IsFlagged: anyFlagged,
		}
		result = append(result, conv)
	}

	return result
}

// --- Attachment handlers ---

func (mg *MicrosoftGraph) handleListAttachments(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	msgID, _ := req.RequireString("message_id")
	if msgID == "" {
		return mcp.NewToolResultError("message_id is required"), nil
	}

	data, status, err := mg.doGraph(ctx, http.MethodGet, "/me/messages/"+url.PathEscape(msgID)+"/attachments?$select=id,name,size,contentType,isInline", nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Graph API error (HTTP %d): %s", status, string(data))), nil
	}

	var resp struct {
		Value []struct {
			ODataType   string `json:"@odata.type"`
			ID          string `json:"id"`
			Name        string `json:"name"`
			Size        int    `json:"size"`
			ContentType string `json:"contentType"`
			IsInline    bool   `json:"isInline"`
		} `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return mcp.NewToolResultError("parse attachments: " + err.Error()), nil
	}

	return jsonResult(resp.Value)
}

func (mg *MicrosoftGraph) handleGetAttachment(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	msgID, _ := req.RequireString("message_id")
	attID, _ := req.RequireString("attachment_id")
	if msgID == "" || attID == "" {
		return mcp.NewToolResultError("message_id and attachment_id are required"), nil
	}
	// Checked before the download: a destination that cannot be used (not
	// absolute, already there, "blob" without a store) fails without a round
	// trip. writeOutputFile's O_EXCL stays the authority.
	outputFile := strings.TrimSpace(req.GetString("output_file", ""))
	if outputFile != "" {
		if _, err := validateOutputFile(ctx, outputFile); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	// The description first, without the bytes: $select keeps contentBytes
	// (a property of the derived fileAttachment type) out of the answer, so
	// this request is small whatever the attachment weighs.
	attPath := "/me/messages/" + url.PathEscape(msgID) + "/attachments/" + url.PathEscape(attID)
	data, status, err := mg.doGraph(ctx, http.MethodGet, attPath+"?$select=id,name,size,contentType", nil)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if status != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("Graph API error (HTTP %d): %s", status, string(data))), nil
	}
	var att graphAttachmentMeta
	if err := json.Unmarshal(data, &att); err != nil {
		return mcp.NewToolResultError("parse attachment: " + err.Error()), nil
	}

	// An item attachment (an attached mail or event) and a reference
	// attachment (a link) have no file content. Their description goes
	// through as before; with output_file that would leave the caller
	// looking for a file that was never written, so it is an error. A
	// description without a type is taken for a file; Graph has been seen
	// to send the type with $select, so this is the cautious reading of an
	// answer that should not occur.
	if att.ODataType != "" && !strings.EqualFold(att.ODataType, graphFileAttachmentType) {
		if outputFile != "" {
			return mcp.NewToolResultError(fmt.Sprintf("attachment %q (%s) has type %s, not %s — it has no file content to save; call get_attachment without output_file to read its JSON", att.Name, att.ID, att.ODataType, graphFileAttachmentType)), nil
		}
		return jsonResult(att)
	}

	toPath := outputFile != "" && !wantsBlobOutput(outputFile)
	inline := !toPath && blobStore == nil
	if !toPath && !inline && int64(att.Size) > graphSizeCertainlyOver*blobStore.MaxBlob() {
		// Refused before the download rather than after a few hundred MB.
		return mcp.NewToolResultError(fmt.Sprintf("attachment %q is too large for a blob (the store takes %d bytes per blob, Graph reports a size of %d) — pass output_file with an absolute path on the machine running mux instead", att.Name, blobStore.MaxBlob(), att.Size)), nil
	}
	if inline && int64(att.Size) > graphSizeCertainlyOver*graphInlineAttachmentMax {
		// Refused before the download: the bytes would have to go through
		// the response, and the model's context, as base64. Graph's size
		// only decides when it is far over; closer to the limit the bytes
		// read below do.
		return mcp.NewToolResultError(graphInlineTooLarge(att)), nil
	}

	// The bytes, raw: /$value streams the file itself, so nothing is held as
	// base64 in a JSON answer, and a path or a blob takes whatever arrives.
	// There is no deadline for the whole transfer — a large file on a slow
	// line is fine — but one for silence: a peer that stops sending ends
	// the call after graphDownloadIdle instead of holding it forever.
	dlCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(graphDownloadIdle, func() { cancel(errGraphDownloadStalled) })
	defer watchdog.Stop()
	resp, err := mg.openGraph(dlCtx, attPath+"/$value")
	if err != nil {
		return mcp.NewToolResultError(graphDownloadFailure(dlCtx, nil, fmt.Errorf("download attachment: %w", err))), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if att.ODataType == "" && outputFile == "" && resp.StatusCode == http.StatusMethodNotAllowed {
			// An untyped description that turns out to have no raw content
			// (Graph answers 405 for a reference attachment): its JSON, as
			// for a typed one.
			return jsonResult(att)
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return mcp.NewToolResultError(fmt.Sprintf("download attachment: Graph API error (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(errBody)))), nil
	}
	watchdog.Reset(graphDownloadIdle)
	body := &graphDownloadBody{r: resp.Body, alive: func() { watchdog.Reset(graphDownloadIdle) }}

	switch {
	case toPath:
		path, n, err := writeOutputFile(ctx, outputFile, body)
		if err != nil {
			return mcp.NewToolResultError(graphDownloadFailure(dlCtx, body, err)), nil
		}
		// The same JSON shape as the blob answer, with the path in place of
		// the blob. size is Graph's figure (it counts more than the content);
		// bytesWritten is what landed on disk.
		data, _ = json.MarshalIndent(map[string]any{
			"@odata.type":  att.ODataType,
			"id":           att.ID,
			"name":         att.Name,
			"size":         att.Size,
			"contentType":  att.ContentType,
			"path":         path,
			"bytesWritten": n,
			"note":         fmt.Sprintf("Saved to %s on the machine running mux (%d bytes).", path, n),
		}, "", "  ")
		return mcp.NewToolResultText(string(data)), nil

	case inline:
		content, err := io.ReadAll(io.LimitReader(body, graphInlineAttachmentMax+1))
		if err != nil {
			return mcp.NewToolResultError(graphDownloadFailure(dlCtx, body, fmt.Errorf("read attachment: %w", err))), nil
		}
		if int64(len(content)) > graphInlineAttachmentMax {
			return mcp.NewToolResultError(graphInlineTooLarge(att)), nil
		}
		// A struct, not a map: json sorts map keys, which would put a
		// megabyte of base64 ahead of the name and the note — and a client
		// that shortens a long result keeps only the start.
		return jsonResult(struct {
			ODataType    string `json:"@odata.type"`
			ID           string `json:"id"`
			Name         string `json:"name"`
			Size         int    `json:"size"`
			ContentType  string `json:"contentType"`
			Note         string `json:"note"`
			ContentBytes string `json:"contentBytes"`
		}{att.ODataType, att.ID, att.Name, att.Size, att.ContentType,
			"No blob store (this mux serves stdio without its HTTP listener), so the bytes follow inline as base64. Pass output_file with an absolute path on the machine running mux to save the file there instead.",
			base64.StdEncoding.EncodeToString(content)})
	}

	// A blob. An image small enough to look at is read first, so it can go
	// into the result as image content as well; whatever was read is put in
	// front of the rest of the stream again.
	var head []byte
	meta := blob.Meta{Name: att.Name, ContentType: att.ContentType, Source: "microsoft-graph"}
	isImage := strings.HasPrefix(att.ContentType, "image/") && !strings.Contains(att.ContentType, "svg")
	if isImage && int64(att.Size) <= graphSizeCertainlyOver*blobInlineImageMax {
		head, err = io.ReadAll(io.LimitReader(body, blobInlineImageMax+1))
		if err != nil {
			return mcp.NewToolResultError(graphDownloadFailure(dlCtx, body, fmt.Errorf("read attachment: %w", err))), nil
		}
	}
	info, err := blobStore.Put(io.MultiReader(bytes.NewReader(head), body), meta)
	if err != nil {
		if errors.Is(err, blob.ErrTooLarge) {
			return mcp.NewToolResultError(fmt.Sprintf("store attachment: %v — pass output_file with an absolute path on the machine running mux instead", err)), nil
		}
		return mcp.NewToolResultError(graphDownloadFailure(dlCtx, body, fmt.Errorf("store attachment: %w", err))), nil
	}
	// The same JSON shape as before, with the bytes replaced by the blob.
	out := map[string]any{
		"@odata.type": att.ODataType,
		"id":          att.ID,
		"name":        att.Name,
		"size":        att.Size,
		"contentType": att.ContentType,
		"blob":        info.ID,
		"blobUrl":     blobStore.URL(info.ID),
		"blobRef":     blob.Ref(info.ID),
		"blobExpires": info.Expires.UTC().Format(time.RFC3339),
		"note":        blobReference(info),
	}
	data, _ = json.MarshalIndent(out, "", "  ")
	// The whole image was read up front, and there is something to show: an
	// empty attachment gets no image part — a client may refuse one.
	if isImage && len(head) > 0 && info.Size == int64(len(head)) {
		return imageBlobResult(string(data), head, att.ContentType, nil), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// graphAttachmentMeta is what Graph says about an attachment without its
// content. ContentBytes stays in the shape — always empty here — because
// the JSON of an item or reference attachment has carried the field since
// the tool exists.
type graphAttachmentMeta struct {
	ODataType    string `json:"@odata.type"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	Size         int    `json:"size"`
	ContentType  string `json:"contentType"`
	ContentBytes string `json:"contentBytes"`
}

const (
	// graphInlineAttachmentMax is the most a stdio instance without a blob
	// store returns inline as base64 — about what the JSON answer used to
	// carry before the content was streamed. Everything larger needs
	// output_file: the bytes would go through the model's context.
	graphInlineAttachmentMax = 6 << 20
	// graphSizeCertainlyOver is the factor by which Graph's size has to
	// exceed a limit before the limit is applied on that figure alone.
	// Graph's size is not the content's: it counts the attachment as the
	// mailbox stores it and has been seen 8 KB above the bytes /$value
	// delivers for a small file (a CSV of 47,088 bytes reported as 55,183)
	// and a few hundred bytes above for others.
	graphSizeCertainlyOver = 2
)

// graphDownloadIdle is how long an attachment download may deliver nothing
// — from the request to the first byte, and between bytes — before it is
// given up. A variable so that a test does not wait a minute.
var graphDownloadIdle = 60 * time.Second

// errGraphDownloadStalled is the cancel cause of a download given up for
// silence.
var errGraphDownloadStalled = errors.New("attachment download stalled")

// graphDownloadBody is the content stream of an attachment download. It
// tells the watchdog about every byte that arrives and remembers how far
// the stream got and what ended it, so a failure can be reported as what it
// was — the line, not the disk the bytes were going to.
type graphDownloadBody struct {
	r     io.Reader
	alive func()
	n     int64
	err   error // the first read error that is not io.EOF
}

func (b *graphDownloadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.n += int64(n)
		b.alive()
	}
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

func graphInlineTooLarge(att graphAttachmentMeta) string {
	return fmt.Sprintf("attachment %q is too large to return inline as base64: more than %d bytes (Graph reports a size of %d), and this mux has no blob store (it serves stdio without its HTTP listener) — pass output_file with an absolute path on the machine running mux to save the file there", att.Name, int64(graphInlineAttachmentMax), att.Size)
}

// graphDownloadFailure renders the error of a download that did not
// complete. A stall and a stream that broke off are named as such, with the
// note that nothing was kept; anything else (the destination exists, the
// disk is full) is the caller's error as it is. body is nil before the
// stream was opened.
func graphDownloadFailure(ctx context.Context, body *graphDownloadBody, err error) string {
	var got int64
	if body != nil {
		got = body.n
	}
	switch {
	case errors.Is(context.Cause(ctx), errGraphDownloadStalled):
		return fmt.Sprintf("download attachment: no data from Graph for %s, given up after %d bytes — nothing was saved, the call can be repeated", graphDownloadIdle, got)
	case body != nil && body.err != nil:
		return fmt.Sprintf("download attachment: the transfer broke off after %d bytes (%v) — nothing was saved, the call can be repeated", got, body.err)
	}
	return err.Error()
}

// graphDownloadRedirect is the redirect policy of downloadClient: follow, as
// Go's default does (at most ten hops), but without the Referer Go would
// add — it carries the Graph URL of the attachment.
func graphDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	req.Header.Del("Referer")
	return nil
}

// openGraph sends an authenticated GET and hands back the response with its
// body unread — for content that is streamed to a file or a blob rather
// than held in memory. It goes through downloadClient, which has no overall
// timeout; the caller ends the transfer through ctx and closes the body.
func (mg *MicrosoftGraph) openGraph(ctx context.Context, path string) (*http.Response, error) {
	if err := mg.ensureAccessToken(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mg.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	mg.mu.Lock()
	token := mg.accessToken
	mg.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := mg.downloadClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	return resp, nil
}

// --- Recipient helpers ---

// parseRecipients splits a comma-separated list of email addresses into the
// Graph API recipient format. Whitespace around addresses is trimmed.
func parseRecipients(s string) []map[string]any {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	var out []map[string]any
	for _, p := range parts {
		addr := strings.TrimSpace(p)
		if addr != "" {
			out = append(out, map[string]any{
				"emailAddress": map[string]string{"address": addr},
			})
		}
	}
	return out
}

// --- HTML helpers ---

// reHTMLTag matches actual HTML tags (not bare < in plain text like "price < 10").
var reHTMLTag = regexp.MustCompile(`<[a-zA-Z/!]`)

// plainToHTML converts plain text to HTML if it doesn't already contain HTML tags.
// This ensures that newlines render correctly in Outlook drafts.
func plainToHTML(s string) string {
	if s == "" || reHTMLTag.MatchString(s) {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = html.EscapeString(s)
	return strings.ReplaceAll(s, "\n", "<br>")
}

// --- Utility ---

func jsonResult(v any) (*mcp.CallToolResult, error) {
	data, _ := json.MarshalIndent(v, "", "  ")
	return mcp.NewToolResultText(string(data)), nil
}

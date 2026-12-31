package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/smnhffmnn/mux/internal/logging"
)

// Notifier sends approval requests to the user.
// Implementations: DiscordWebhookNotifier (now), APNsNotifier (future iOS).
type Notifier interface {
	SendApprovalRequest(req ApprovalRequest, approvalURL string) error
}

// --- Discord Webhook ---

// DiscordWebhookNotifier sends approval requests via Discord webhook.
type DiscordWebhookNotifier struct {
	WebhookURL string
	client     *http.Client
}

func NewDiscordWebhookNotifier(webhookURL string) *DiscordWebhookNotifier {
	return &DiscordWebhookNotifier{
		WebhookURL: webhookURL,
		client:     &http.Client{Timeout: 10 * time.Second},
	}
}

func (n *DiscordWebhookNotifier) SendApprovalRequest(req ApprovalRequest, approvalURL string) error {
	// Discord embed for rich formatting
	payload := map[string]any{
		"embeds": []map[string]any{
			{
				"title":       "Approval Required",
				"description": fmt.Sprintf("**Action:** `%s`\n**Context:** %s\n**Requester:** %s", req.Action, req.Context, req.Requester),
				"color":       0xFFA500, // orange
				"fields": []map[string]any{
					{
						"name":  "Approve",
						"value": fmt.Sprintf("[Open Approval Page](%s)", approvalURL),
					},
					{
						"name":   "Expires",
						"value":  fmt.Sprintf("<t:%d:R>", req.ExpiresAt.Unix()),
						"inline": true,
					},
				},
				"timestamp": req.CreatedAt.Format(time.RFC3339),
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal discord payload: %w", err)
	}

	resp, err := n.client.Post(n.WebhookURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("send discord webhook: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("discord webhook returned %d", resp.StatusCode)
	}

	logger.Info("approval notification sent", "channel", "discord", "approval", req.ID)
	return nil
}

// --- Telegram Bot ---

// TelegramNotifier sends approval requests via the Telegram Bot API.
type TelegramNotifier struct {
	BotToken string
	ChatID   string // Group/channel ID to send notifications to
	client   *http.Client
}

func NewTelegramNotifier(botToken, chatID string) *TelegramNotifier {
	return &TelegramNotifier{
		BotToken: botToken,
		ChatID:   chatID,
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (n *TelegramNotifier) SendApprovalRequest(req ApprovalRequest, approvalURL string) error {
	text := fmt.Sprintf(
		"🔐 *Approval Required*\n\n*Action:* `%s`\n*Context:* %s\n*Requester:* %s\n*Expires:* %s\n\n[Approve / Deny](%s)",
		escapeMarkdownV2(req.Action),
		escapeMarkdownV2(req.Context),
		escapeMarkdownV2(req.Requester),
		escapeMarkdownV2(req.ExpiresAt.Format("15:04:05 UTC")),
		approvalURL,
	)

	payload := map[string]any{
		"chat_id":    n.ChatID,
		"text":       text,
		"parse_mode": "MarkdownV2",
		"reply_markup": map[string]any{
			"inline_keyboard": [][]map[string]any{
				{
					{"text": "✅ Approve (WebAuthn)", "url": approvalURL},
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal telegram payload: %w", err)
	}

	apiURL := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", n.BotToken)
	resp, err := n.client.Post(apiURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("send telegram message: %w", withoutURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("telegram API returned %d", resp.StatusCode)
	}

	logger.Info("approval notification sent", "channel", "telegram", "approval", req.ID)
	return nil
}

// withoutURL strips the request URL from an error of the HTTP client. Both
// channels carry their credential in the URL (the webhook path, the bot
// token), and *url.Error repeats the URL in its text — which would put the
// credential into the log line of a failed notification.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// escapeMarkdownV2 escapes special characters for Telegram MarkdownV2.
func escapeMarkdownV2(s string) string {
	return telegramEscaper.Replace(s)
}

var telegramEscaper = strings.NewReplacer(
	`\`, `\\`, // backslash first to avoid double-escaping
	`_`, `\_`, `*`, `\*`, `[`, `\[`, `]`, `\]`,
	`(`, `\(`, `)`, `\)`, `~`, `\~`, "`", "\\`",
	`>`, `\>`, `#`, `\#`, `+`, `\+`, `-`, `\-`,
	`=`, `\=`, `|`, `\|`, `{`, `\{`, `}`, `\}`,
	`.`, `\.`, `!`, `\!`,
)

// --- Log Notifier (fallback / development) ---

// LogNotifier writes approval requests to the diagnostic log, as a warning so
// it stands out on the console. Used when no webhook is configured.
type LogNotifier struct{}

func (n *LogNotifier) SendApprovalRequest(req ApprovalRequest, approvalURL string) error {
	logger.Warn("approval needed", "action", req.Action, "context", req.Context, "url", approvalURL)
	return nil
}

// --- Multi Notifier (fan-out) ---

// MultiNotifier sends to all notifiers. Errors are logged but don't block.
// This allows adding channels later (Discord + APNs + email) without changing callers.
type MultiNotifier struct {
	notifiers []Notifier
}

func NewMultiNotifier(notifiers ...Notifier) *MultiNotifier {
	return &MultiNotifier{notifiers: notifiers}
}

func (m *MultiNotifier) SendApprovalRequest(req ApprovalRequest, approvalURL string) error {
	var lastErr error
	succeeded := 0
	for _, n := range m.notifiers {
		if err := n.SendApprovalRequest(req, approvalURL); err != nil {
			logger.Warn("approval notifier failed", "notifier", fmt.Sprintf("%T", n), logging.Err(err))
			lastErr = err
		} else {
			succeeded++
		}
	}
	// Return error only if ALL notifiers failed
	if succeeded == 0 && lastErr != nil {
		return fmt.Errorf("all notifiers failed, last error: %w", lastErr)
	}
	return nil
}

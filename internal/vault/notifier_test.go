package vault

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/smnhffmnn/mux/internal/logging"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testApproval() ApprovalRequest {
	now := time.Now().UTC()
	return ApprovalRequest{
		ID: "0123456789abcdef", Action: "git push origin main", Context: "repo example",
		Requester: "session-1", State: ApprovalPending, CreatedAt: now, ExpiresAt: now.Add(time.Minute),
	}
}

// TestLogNotifier: without a configured channel the approval request is a
// warning in the diagnostic log, carrying what is asked and where to answer.
func TestLogNotifier(t *testing.T) {
	entries, restore := logging.Capture()
	defer restore()

	const url = "http://localhost:7700/vault/approve/0123456789abcdef"
	if err := (&LogNotifier{}).SendApprovalRequest(testApproval(), url); err != nil {
		t.Fatalf("SendApprovalRequest: %v", err)
	}

	got := entries()
	if len(got) != 1 {
		t.Fatalf("logged %d records, want 1: %v", len(got), got)
	}
	e := got[0]
	if e.Message != "approval needed" || e.Component != "vault" || e.Level != slog.LevelWarn {
		t.Errorf("record is %s %q by %q, want a warning \"approval needed\" by \"vault\"", e.Level, e.Message, e.Component)
	}
	for key, want := range map[string]string{"action": "git push origin main", "context": "repo example", "url": url} {
		if v, _ := e.Attr(key); v != want {
			t.Errorf("attribute %s = %v, want %q", key, v, want)
		}
	}
}

// TestMultiNotifier_FailureDoesNotLogCredentials: Telegram carries the bot
// token and Discord the webhook secret in the request URL, and the HTTP
// client repeats the URL in its error. Neither may reach the log.
func TestMultiNotifier_FailureDoesNotLogCredentials(t *testing.T) {
	entries, restore := logging.Capture()
	defer restore()

	const botToken = "123456:bot-token-value"
	const webhook = "https://discord.example/api/webhooks/42/webhook-secret-value"
	failing := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	tg := NewTelegramNotifier(botToken, "chat")
	tg.client = failing
	dc := NewDiscordWebhookNotifier(webhook)
	dc.client = failing

	err := NewMultiNotifier(tg, dc).SendApprovalRequest(testApproval(), "http://localhost:7700/vault/approve/0123456789abcdef")
	if err == nil {
		t.Fatal("all notifiers failed, want an error")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error %q lost the cause", err)
	}

	got := entries()
	if len(got) != 2 {
		t.Fatalf("logged %d records, want one per failed notifier: %v", len(got), got)
	}
	notifiers := map[string]bool{}
	for _, e := range got {
		if e.Message != "approval notifier failed" || e.Component != "vault" || e.Level != slog.LevelWarn {
			t.Errorf("record is %s %q by %q, want a warning \"approval notifier failed\" by \"vault\"", e.Level, e.Message, e.Component)
		}
		n, _ := e.Attr("notifier")
		notifiers[fmt.Sprint(n)] = true
		cause, _ := e.Attr("err")
		if !strings.Contains(fmt.Sprint(cause), "connection refused") {
			t.Errorf("record of %v carries err %q, want the cause", n, cause)
		}
	}
	if !notifiers["*vault.TelegramNotifier"] || !notifiers["*vault.DiscordWebhookNotifier"] {
		t.Errorf("records name %v, want both notifiers", notifiers)
	}
	for _, text := range append([]string{err.Error()}, renderAll(got)...) {
		for _, secret := range []string{botToken, "webhook-secret-value"} {
			if strings.Contains(text, secret) {
				t.Errorf("credential %q leaked into %q", secret, text)
			}
		}
	}
}

func renderAll(entries []logging.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, string(e.AppendJSON(nil)))
	}
	return out
}

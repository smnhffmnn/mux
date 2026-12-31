package tools

import (
	"net/http"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestBunq_ToolsDeclareAccess(t *testing.T) {
	// export_statement writes although nothing moves: bunq keeps a record of
	// every export.
	requireAccess(t, (&Bunq{}).Tools(), "export_statement", "create_draft_payment", "api_request")
	requireAccess(t, (&Bunq{readOnly: true}).Tools(), "export_statement")
}

func TestBunq_CallIsRecorded(t *testing.T) {
	f := newBunqFake(t)
	b := newTestBunq(t, f, &bunqMemSecrets{}, false)

	res, rec := recordToolCall(t, toolNamed(t, b.Tools(), "list_accounts"), nil)
	if res.IsError {
		t.Fatalf("list_accounts: %s", resultText(t, res))
	}
	if rec.Outcome != activity.OutcomeOK || rec.Access != activity.AccessRead {
		t.Errorf("outcome %q, access %q", rec.Outcome, rec.Access)
	}
	// The way in — installation, device, session — and the listing itself.
	requireHTTPOperation(t, rec, http.MethodPost, http.StatusOK)
	requireHTTPOperation(t, rec, http.MethodGet, http.StatusOK)
}

// What the pass-through may not write is refused before a request goes out:
// a resource outside the list, anything but the creation of a draft that
// needs an acceptance, a path outside /v1/.
func TestBunq_PassThroughRefusals(t *testing.T) {
	f := newBunqFake(t)
	b := newTestBunq(t, f, &bunqMemSecrets{}, false)
	request := toolNamed(t, b.Tools(), "api_request")

	for _, args := range []map[string]any{
		{"method": "POST", "path": "/v1/user/{user}/monetary-account/1/payment", "body": `{}`},
		{"method": "PUT", "path": "/v1/user/{user}/monetary-account/1/draft-payment/7", "body": `{"status":"ACCEPTED"}`},
		{"method": "POST", "path": "/v1/user/{user}/monetary-account/1/draft-payment", "body": `{"number_of_required_accepts":0}`},
		{"method": "POST", "path": "/v2/user/{user}", "body": `{}`},
	} {
		res, rec := recordToolCall(t, request, args)
		requireRefused(t, res, rec, telemetry.RefusedPolicy)
		if len(rec.Operations) != 1 || rec.Operations[0].Kind != activity.KindRefusal {
			t.Errorf("%s %s: operations = %+v, want the refusal alone", args["method"], args["path"], rec.Operations)
		}
	}
	if n := len(f.recorded("", "")); n != 0 {
		t.Errorf("%d requests reached bunq", n)
	}

	// The counterparty of a draft is what the owner looks for in the
	// journal; the description is content.
	_, rec := recordToolCall(t, toolNamed(t, b.Tools(), "create_draft_payment"), map[string]any{
		"account_id": float64(1), "amount": "12.34", "counterparty_iban": "NL00BUNQ0000000000",
		"counterparty_name": "Jane Doe", "description": "invoice 2026-17",
	})
	args := string(rec.Arguments)
	if rec.Access != activity.AccessWrite || !strings.Contains(args, "NL00BUNQ0000000000") || !strings.Contains(args, "Jane Doe") || strings.Contains(args, "invoice 2026-17") {
		t.Errorf("create_draft_payment: access %q, arguments %s", rec.Access, args)
	}
}

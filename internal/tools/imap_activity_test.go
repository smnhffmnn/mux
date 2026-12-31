package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// What the activity journal holds of the calls to an imap connection: the
// sessions with the two servers, what mux refused, what it cut.

func TestIMAPSessionsAreRecorded(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	call := recordedCalls(t, "mail", config.TypeIMAP, f.im.Tools())
	imapServer := fmt.Sprintf("127.0.0.1:%d", f.im.port)
	smtpServer := fmt.Sprintf("127.0.0.1:%d", f.smtp.port())

	// A tool that reads: one session with the IMAP server.
	if res := call("list_mailboxes", nil); res.IsError {
		t.Fatal(resultText(t, res))
	}
	r := lastRecordedCall(t, store)
	sessions := operationsOfKind(r, activity.KindMail)
	if len(sessions) != 1 || sessions[0].Name != "imap" || sessions[0].Target != imapServer || sessions[0].Error != "" {
		t.Errorf("list_mailboxes: sessions %+v", sessions)
	}
	if r.Access != activity.AccessRead || r.Outcome != activity.OutcomeOK || r.Connection != "mail" {
		t.Errorf("list_mailboxes: access %q, outcome %q, connection %q", r.Access, r.Outcome, r.Connection)
	}

	// A tool that sends: the session with the SMTP server beside it.
	if res := call("send_message", map[string]any{"to": "a@example.org", "subject": "Hallo", "body": "Text"}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	r = lastRecordedCall(t, store)
	servers := map[string]string{}
	for _, op := range operationsOfKind(r, activity.KindMail) {
		if _, twice := servers[op.Name]; twice || op.Error != "" {
			t.Errorf("send_message: session %+v", op)
		}
		servers[op.Name] = op.Target
	}
	if len(servers) != 2 || servers["imap"] != imapServer || servers["smtp"] != smtpServer {
		t.Errorf("send_message: sessions %v, want imap with %s and smtp with %s", servers, imapServer, smtpServer)
	}
	if r.Access != activity.AccessWrite {
		t.Errorf("send_message: access %q", r.Access)
	}
	// The body is content: the record holds its size, not its words.
	if args := string(r.Arguments); strings.Contains(args, "Text") || !strings.Contains(args, "a@example.org") {
		t.Errorf("send_message: arguments recorded as %s", args)
	}

	// A server that is gone: the session is there, and failed.
	f.hangUp()
	if res := call("list_mailboxes", nil); !res.IsError {
		t.Fatal("a call without a server came back as a result")
	}
	r = lastRecordedCall(t, store)
	sessions = operationsOfKind(r, activity.KindMail)
	if len(sessions) != 1 || sessions[0].Name != "imap" || sessions[0].Error == "" || r.Outcome != activity.OutcomeError || r.UpstreamErrors != 1 {
		t.Errorf("unreachable server: sessions %+v, outcome %q, upstream errors %d", sessions, r.Outcome, r.UpstreamErrors)
	}
}

func TestIMAPProtectedFoldersAreRefused(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	call := recordedCalls(t, "mail", config.TypeIMAP, f.im.Tools())
	before, inbox := f.mailboxNames(), f.subjects("INBOX")

	for _, c := range []struct {
		tool    string
		args    map[string]any
		refusal string
		wording string
	}{
		{"delete_folder", map[string]any{"name": "Mein Entwurf"}, telemetry.RefusedProtected, "does not delete a folder with a role"},
		{"delete_folder", map[string]any{"name": "INBOX"}, telemetry.RefusedProtected, "the inbox cannot be deleted"},
		// A received message must not land where send_draft sends from.
		{"move_conversation", map[string]any{"conversation_id": conversationID(t), "folder": "Mein Entwurf"}, telemetry.RefusedPolicy, "mux moves only drafts there"},
	} {
		res := call(c.tool, c.args)
		if !res.IsError || !strings.Contains(resultText(t, res), c.wording) {
			t.Errorf("%s %v: %s", c.tool, c.args, resultText(t, res))
		}
		r := lastRecordedCall(t, store)
		if r.Outcome != activity.OutcomeRefused || r.Refusal != c.refusal {
			t.Errorf("%s %v: outcome %q, refusal %q", c.tool, c.args, r.Outcome, r.Refusal)
		}
		// The rule was applied to what the server said: the session is
		// part of the record.
		if len(operationsOfKind(r, activity.KindMail)) != 1 {
			t.Errorf("%s %v: operations %+v", c.tool, c.args, r.Operations)
		}
	}
	if after := f.mailboxNames(); !slices.Equal(after, before) {
		t.Errorf("the folders changed: %v, were %v", after, before)
	}
	if got := f.subjects("INBOX"); !slices.Equal(got, inbox) {
		t.Errorf("the inbox holds %v, held %v", got, inbox)
	}

	// A folder that is merely not there is an error, not a refusal.
	call("delete_folder", map[string]any{"name": "Gibt es nicht"})
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeError || r.Refusal != "" {
		t.Errorf("a missing folder: outcome %q, refusal %q", r.Outcome, r.Refusal)
	}
}

func TestIMAPAttachmentFromMuxOwnDirectoriesIsRefused(t *testing.T) {
	isolateConfigDir(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	secrets := filepath.Join(config.Dir(), "secrets.toml")
	journal := filepath.Join(config.StateDir(), "kept-by-mux.txt")
	for _, p := range []string{secrets, journal} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !insideOwnConfig(secrets) || !insideOwnState(journal) {
		t.Skip("the configuration and state directories are not where this test put them on this platform")
	}

	f := newMailFixture(t, fixtureOptions{})
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	call := recordedCalls(t, "mail", config.TypeIMAP, f.im.Tools())

	for path, wording := range map[string]string{secrets: "configuration directory", journal: "own directories"} {
		for _, tool := range []string{"create_draft", "send_message"} {
			res := call(tool, map[string]any{"to": "a@example.org", "subject": "Hallo", "body": "Text", "attachments": []any{path}})
			if !res.IsError || !strings.Contains(resultText(t, res), wording) {
				t.Errorf("%s with %s: %s", tool, path, resultText(t, res))
			}
			r := lastRecordedCall(t, store)
			if r.Outcome != activity.OutcomeRefused || r.Refusal != telemetry.RefusedPath {
				t.Errorf("%s with %s: outcome %q, refusal %q", tool, path, r.Outcome, r.Refusal)
			}
			// Refused before anything is connected to.
			if len(r.Operations) != 1 || r.Operations[0].Kind != activity.KindRefusal {
				t.Errorf("%s with %s: operations %+v", tool, path, r.Operations)
			}
		}
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("%d message(s) were sent", n)
	}
	if got := f.messages("Mein Entwurf"); len(got) != 0 {
		t.Errorf("%d draft(s) were stored", len(got))
	}

	// A file elsewhere is attached, and is no refusal.
	outside := writeTestFile(t, "bericht.txt", []byte("Bericht"))
	if res := call("create_draft", map[string]any{"to": "a@example.org", "subject": "Hallo", "body": "Text", "attachments": []any{outside}}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	if r := lastRecordedCall(t, store); r.Outcome != activity.OutcomeOK || r.Refusal != "" {
		t.Errorf("a file elsewhere: outcome %q, refusal %q", r.Outcome, r.Refusal)
	}
}

func TestIMAPCutTextIsRecorded(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	line := strings.Repeat("Zeile mit etwas Text darin. ", 3) + "\r\n"
	f.seed("INBOX", "From: a@example.org\r\nTo: me@example.com\r\nSubject: Lang\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <long@example.org>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+
		strings.Repeat(line, 100_000/len(line)+1))
	f.seed("INBOX", threadMessage)
	store, stop := telemetry.StartTest(t.TempDir())
	defer stop()
	call := recordedCalls(t, "mail", config.TypeIMAP, f.im.Tools())

	// The long message: the agent is told in contentError, the record in
	// its result and in a note.
	res := call("get_conversation", map[string]any{"conversation_id": makeConversationID(normalizeSubject("Lang"))})
	if res.IsError || !strings.Contains(resultText(t, res), "longer than what is shown") {
		t.Fatalf("result: %.300s", resultText(t, res))
	}
	r := lastRecordedCall(t, store)
	notes := operationsOfKind(r, activity.KindNote)
	if r.Result == nil || !r.Result.Truncated || len(notes) != 1 || !strings.Contains(notes[0].Detail, "text of 1 message(s)") {
		t.Errorf("cut text: result %+v, notes %+v", r.Result, notes)
	}

	// A message shown whole is not marked.
	if res := call("get_conversation", map[string]any{"conversation_id": conversationID(t)}); res.IsError {
		t.Fatal(resultText(t, res))
	}
	if r := lastRecordedCall(t, store); r.Result == nil || r.Result.Truncated {
		t.Errorf("a short text recorded as cut: %+v", r.Result)
	}
}

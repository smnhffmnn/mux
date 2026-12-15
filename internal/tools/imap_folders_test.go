package tools

import (
	"context"
	"encoding/json"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/mark3labs/mcp-go/mcp"
)

// --- Helpers ---

// callList runs a tool handler whose result is a JSON list.
func (f *mailFixture) callList(handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) ([]map[string]any, string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := handler(ctx, toolRequest(args))
	if err != nil {
		f.t.Fatalf("handler returned a Go error: %v", err)
	}
	text := resultText(f.t, res)
	if res.IsError {
		return nil, text
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		f.t.Fatalf("result is not a JSON list: %v\n%s", err, text)
	}
	return out, ""
}

// mailboxNames lists the account's mailboxes as the backend holds them.
func (f *mailFixture) mailboxNames() []string {
	f.t.Helper()
	boxes, err := f.user.ListMailboxes(false)
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, b := range boxes {
		names = append(names, b.Name())
	}
	slices.Sort(names)
	return names
}

// subjects returns the Subject lines of the messages in a mailbox.
func (f *mailFixture) subjects(mailbox string) []string {
	f.t.Helper()
	var out []string
	for _, raw := range f.messages(mailbox) {
		msg, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			f.t.Fatalf("a message in %s does not parse: %v", mailbox, err)
		}
		out = append(out, msg.Header.Get("Subject"))
	}
	return out
}

func box(name string, attrs ...string) *imaplib.MailboxInfo {
	return &imaplib.MailboxInfo{Name: name, Delimiter: ".", Attributes: attrs}
}

// --- The mailbox list ---

func TestMailboxListFind(t *testing.T) {
	l := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("Archive"), box("Kunden"), box("kunden")}}

	if got := l.find("Archive"); got == nil || got.Name != "Archive" {
		t.Errorf("exact name: %v", got)
	}
	if got := l.find("inbox"); got == nil || got.Name != "INBOX" {
		t.Errorf("the inbox is found whatever its case: %v", got)
	}
	if got := l.find("archive"); got == nil || got.Name != "Archive" {
		t.Errorf("a single match without regard to case: %v", got)
	}
	if got := l.find("Kunden"); got == nil || got.Name != "Kunden" {
		t.Errorf("the exact spelling wins over its twin: %v", got)
	}
	if got := l.find("KUNDEN"); got != nil {
		t.Errorf("case cannot decide between Kunden and kunden, got %v", got.Name)
	}
	if got := l.find("Nirgends"); got != nil {
		t.Errorf("a folder that is not there: %v", got.Name)
	}
}

func TestMailboxListSpecial(t *testing.T) {
	marked := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("Trash"), box("Eimer", specialUseTrash)}}
	if got := marked.trash(); got != "Eimer" {
		t.Errorf("the special-use attribute wins over a usual name: %q", got)
	}

	named := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("INBOX.Trash"), box("INBOX.Archive"), box("INBOX.Sent"), box("INBOX.Drafts")}}
	for role, got := range map[string]string{"INBOX.Trash": named.trash(), "INBOX.Archive": named.archive(), "INBOX.Sent": named.sent(), "INBOX.Drafts": named.drafts()} {
		if got != role {
			t.Errorf("fallback by name: got %q, want %q", got, role)
		}
	}

	none := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("Projekte")}}
	if none.trash() != "" || none.archive() != "" {
		t.Error("an account without the folders has none")
	}

	group := &mailboxList{boxes: []*imaplib.MailboxInfo{box("Trash", imaplib.NoSelectAttr), box("Papierkorb")}}
	if got := group.trash(); got != "Papierkorb" {
		t.Errorf("a folder that holds no messages has no role: %q", got)
	}
}

func TestMailboxListInboxPrefix(t *testing.T) {
	below := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("INBOX.Sent"), box("INBOX.Trash")}}
	if got := below.inboxPrefix(); got != "INBOX." {
		t.Errorf("every folder below the inbox: prefix %q", got)
	}
	beside := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("INBOX.Sent"), box("Archive")}}
	if got := beside.inboxPrefix(); got != "" {
		t.Errorf("a folder beside the inbox: prefix %q, want none", got)
	}
	alone := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX")}}
	if got := alone.inboxPrefix(); got != "" {
		t.Errorf("an inbox alone says nothing: prefix %q", got)
	}
	if hint := createHint(below, "Projekte"); !strings.Contains(hint, `"INBOX.Projekte"`) {
		t.Errorf("the hint names the folder below the inbox: %q", hint)
	}
	if hint := createHint(below, "INBOX.Projekte"); hint != "" {
		t.Errorf("no hint for a name that is already below the inbox: %q", hint)
	}
}

func TestValidNewFolderName(t *testing.T) {
	for _, name := range []string{"", "INBOX", "inbox", "a*b", "a%b", "zeile\numbruch"} {
		if err := validNewFolderName(name); err == nil {
			t.Errorf("%q must be refused", name)
		}
	}
	for _, name := range []string{"Projekte", "Projekte/2026", "INBOX.Ablage", "Später lesen"} {
		if err := validNewFolderName(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// --- Archive and delete ---

func TestIMAPArchiveAndDeleteFindFoldersBySpecialUse(t *testing.T) {
	for _, withoutMove := range []bool{false, true} {
		name := "MOVE"
		if withoutMove {
			name = "COPY and expunge"
		}
		t.Run(name, func(t *testing.T) {
			// Names outside the fallback lists: found only through special-use.
			f := newMailFixture(t, fixtureOptions{specials: map[string]string{"Ablage": specialUseArchive, "Eimer": specialUseTrash}})
			f.im.withoutMove = withoutMove
			f.seed("INBOX", threadMessage)
			f.seed("INBOX", strings.Replace(threadMessage, "Subject: Angebot", "Subject: Rechnung", 1))
			logged := captureLog(t)

			res, errText := f.call(f.im.handleArchiveConversation, map[string]any{"conversation_id": conversationID(t)})
			if errText != "" {
				t.Fatal(errText)
			}
			if res["archived"] != float64(1) || res["folder"] != "Ablage" || res["from"] != "INBOX" {
				t.Errorf("archive result = %v", res)
			}
			if got := f.subjects("Ablage"); !slices.Equal(got, []string{"Angebot"}) {
				t.Errorf("Ablage holds %v", got)
			}

			res, errText = f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": makeConversationID("Rechnung")})
			if errText != "" {
				t.Fatal(errText)
			}
			if res["deleted"] != float64(1) || res["folder"] != "Eimer" {
				t.Errorf("delete result = %v", res)
			}
			if got := f.subjects("Eimer"); !slices.Equal(got, []string{"Rechnung"}) {
				t.Errorf("Eimer holds %v", got)
			}
			for _, s := range f.subjects("INBOX") {
				if s == "Angebot" || s == "Rechnung" {
					t.Errorf("%s is still in the inbox", s)
				}
			}
			if n := len(f.messages("INBOX")); n != 1 {
				t.Errorf("the inbox holds %d messages, want the one that was there before", n)
			}

			for _, want := range []string{
				`[imap] me@example.com: moved 1 message(s) from "INBOX" to "Ablage"`,
				`[imap] me@example.com: moved 1 message(s) from "INBOX" to "Eimer"`,
			} {
				if !strings.Contains(logged.String(), want) {
					t.Errorf("the log lacks %q:\n%s", want, logged.String())
				}
			}
		})
	}
}

func TestIMAPArchiveNeverGoesToTrash(t *testing.T) {
	// An account with a Trash folder — marked by the server, as Gmail's is —
	// and no Archive folder. Trash is emptied by the provider after some
	// weeks: mail archived there would be mail deleted.
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{"[Gmail]/Trash": specialUseTrash, "[Gmail]/All Mail": specialUseAll}})
	f.seed("INBOX", threadMessage)

	_, errText := f.call(f.im.handleArchiveConversation, map[string]any{"conversation_id": conversationID(t)})
	for _, want := range []string{"no Archive folder", `\Archive`, "create_folder"} {
		if !strings.Contains(errText, want) {
			t.Errorf("archive without an Archive folder: %q lacks %q", errText, want)
		}
	}
	if n := len(f.messages("[Gmail]/Trash")); n != 0 {
		t.Errorf("archive moved %d message(s) to Trash", n)
	}
	if got := f.subjects("INBOX"); !slices.Contains(got, "Angebot") {
		t.Errorf("the conversation must stay where it was, the inbox holds %v", got)
	}

	// Gmail has no Archive folder by design: there, archiving is moving to
	// All Mail. (The test server cannot announce Gmail's extension, so the
	// choice is checked on the list.)
	boxes := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("[Gmail]/Trash", specialUseTrash), box("[Gmail]/All Mail", specialUseAll)}}
	if got := archiveTarget(boxes, true); got != "[Gmail]/All Mail" {
		t.Errorf("Gmail: archive target %q, want All Mail", got)
	}
	if got := archiveTarget(boxes, false); got != "" {
		t.Errorf("a server that is not Gmail: archive target %q, want none — a folder marked \\All may be a view that takes no mail", got)
	}
	withArchive := &mailboxList{boxes: append(boxes.boxes, box("Archiv"))}
	if got := archiveTarget(withArchive, true); got != "Archiv" {
		t.Errorf("an Archive folder wins: %q", got)
	}
}

func TestIMAPArchiveAndDeleteWithoutTheirFoldersExplain(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Projekte"}})
	f.seed("INBOX", threadMessage)

	_, errText := f.call(f.im.handleArchiveConversation, map[string]any{"conversation_id": conversationID(t)})
	for _, want := range []string{`\Archive`, "Archiv", "create_folder"} {
		if !strings.Contains(errText, want) {
			t.Errorf("archive_conversation without its folder: %q lacks %q", errText, want)
		}
	}
	_, errText = f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t)})
	for _, want := range []string{`\Trash`, "Papierkorb", "create_folder"} {
		if !strings.Contains(errText, want) {
			t.Errorf("delete_conversation without its folder: %q lacks %q", errText, want)
		}
	}
	if got := f.subjects("INBOX"); !slices.Contains(got, "Angebot") {
		t.Errorf("nothing may move without a target, the inbox holds %v", got)
	}

	// The way out the message names: create the folder, then act.
	if _, errText := f.call(f.im.handleCreateFolder, map[string]any{"name": "Archive"}); errText != "" {
		t.Fatal(errText)
	}
	if res, errText := f.call(f.im.handleArchiveConversation, map[string]any{"conversation_id": conversationID(t)}); errText != "" || res["folder"] != "Archive" {
		t.Errorf("archive after create_folder: %v %s", res, errText)
	}
	if _, errText := f.call(f.im.handleCreateFolder, map[string]any{"name": "Trash"}); errText != "" {
		t.Fatal(errText)
	}
	if res, errText := f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Archive"}); errText != "" || res["folder"] != "Trash" {
		t.Errorf("delete after create_folder: %v %s", res, errText)
	}
}

func TestIMAPDeleteActsInTheFolderNamed(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Trash", "Projekte"}})
	f.seed("Projekte", threadMessage)

	_, errText := f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t)})
	if !strings.Contains(errText, "not found in the newest") || !strings.Contains(errText, "another folder") {
		t.Errorf("a conversation that is not in the inbox: %q", errText)
	}

	// "projekte": a folder is found without regard to case.
	res, errText := f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t), "folder": "projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["from"] != "Projekte" || res["folder"] != "Trash" {
		t.Errorf("result = %v", res)
	}
	if got := f.subjects("Trash"); !slices.Equal(got, []string{"Angebot"}) {
		t.Errorf("Trash holds %v", got)
	}

	_, errText = f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Trash"})
	if !strings.Contains(errText, "already lies in Trash") || !strings.Contains(errText, "for good") {
		t.Errorf("deleting from Trash: %q", errText)
	}
	if n := len(f.messages("Trash")); n != 1 {
		t.Errorf("Trash holds %d messages, want the one moved there", n)
	}

	_, errText = f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Nirgends"})
	if !strings.Contains(errText, `folder "Nirgends" not found`) {
		t.Errorf("an unknown folder: %q", errText)
	}
}

// --- Move ---

func TestIMAPMoveConversation(t *testing.T) {
	for _, withoutMove := range []bool{false, true} {
		name := "MOVE"
		if withoutMove {
			name = "COPY and expunge"
		}
		t.Run(name, func(t *testing.T) {
			f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Trash", "Projekte"}})
			f.im.withoutMove = withoutMove
			f.seed("INBOX", threadMessage)
			f.seed("INBOX", strings.Replace(threadMessage, "<orig-1@example.org>", "<orig-2@example.org>", 1))
			conv := conversationID(t)

			res, errText := f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conv, "folder": "Projekte"})
			if errText != "" {
				t.Fatal(errText)
			}
			if res["moved"] != float64(2) || res["from"] != "INBOX" || res["to"] != "Projekte" || res["created"] != nil {
				t.Errorf("move result = %v", res)
			}
			if n := len(f.messages("Projekte")); n != 2 {
				t.Errorf("Projekte holds %d messages, want both of the conversation", n)
			}

			// Back from where it went.
			res, errText = f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conv, "folder": "INBOX", "source_folder": "Projekte"})
			if errText != "" {
				t.Fatal(errText)
			}
			if res["moved"] != float64(2) || res["to"] != "INBOX" {
				t.Errorf("move back = %v", res)
			}
			if n := len(f.messages("Projekte")); n != 0 {
				t.Errorf("Projekte still holds %d messages", n)
			}

			_, errText = f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conv, "folder": "Kunden/Alice"})
			if !strings.Contains(errText, "create=true") {
				t.Errorf("a missing target: %q", errText)
			}
			if slices.Contains(f.mailboxNames(), "Kunden/Alice") {
				t.Error("without create no folder may appear")
			}

			logged := captureLog(t)
			res, errText = f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conv, "folder": "Kunden/Alice", "create": true})
			if errText != "" {
				t.Fatal(errText)
			}
			if res["created"] != true || res["to"] != "Kunden/Alice" || res["moved"] != float64(2) {
				t.Errorf("move with create = %v", res)
			}
			if n := len(f.messages("Kunden/Alice")); n != 2 {
				t.Errorf("the new folder holds %d messages", n)
			}
			if !strings.Contains(logged.String(), `created folder "Kunden/Alice"`) {
				t.Errorf("the log lacks the folder created:\n%s", logged.String())
			}
		})
	}
}

func TestIMAPMoveRefusals(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Projekte"}})
	f.seed("INBOX", threadMessage)
	conv := conversationID(t)

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"no target", map[string]any{"conversation_id": conv}, "conversation_id and folder are required"},
		{"same folder", map[string]any{"conversation_id": conv, "folder": "inbox"}, "source and target are both INBOX"},
		{"unknown source", map[string]any{"conversation_id": conv, "folder": "Projekte", "source_folder": "Nirgends"}, `source_folder: folder "Nirgends" not found`},
		{"not in the source", map[string]any{"conversation_id": conv, "folder": "INBOX", "source_folder": "Projekte"}, "not found in the newest 0 messages of Projekte"},
		{"a name that cannot be created", map[string]any{"conversation_id": conv, "folder": "a*b", "create": true}, "wildcard"},
		{"an unknown conversation creates nothing", map[string]any{"conversation_id": "0000000000000000", "folder": "Neu", "create": true}, "not found"},
	}
	for _, c := range cases {
		if _, errText := f.call(f.im.handleMoveConversation, c.args); !strings.Contains(errText, c.want) {
			t.Errorf("%s: %q, want it to contain %q", c.name, errText, c.want)
		}
	}
	if slices.Contains(f.mailboxNames(), "Neu") {
		t.Error("the target is created only once there is something to move into it")
	}
	if got := f.subjects("INBOX"); !slices.Contains(got, "Angebot") {
		t.Errorf("a refused move leaves the conversation where it was, the inbox holds %v", got)
	}
}

// --- Folders ---

func TestIMAPCreateFolder(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Projekte"}})
	logged := captureLog(t)

	res, errText := f.call(f.im.handleCreateFolder, map[string]any{"name": " Projekte/2026 "})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["folder"] != "Projekte/2026" || res["created"] != true || res["warnings"] != nil {
		t.Errorf("result = %v", res)
	}
	if !slices.Contains(f.mailboxNames(), "Projekte/2026") {
		t.Fatalf("the folder is not there: %v", f.mailboxNames())
	}
	subscribed, err := f.user.ListMailboxes(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(subscribed) != 1 || subscribed[0].Name() != "Projekte/2026" {
		t.Errorf("the new folder must be subscribed, subscribed are %v", subscribed)
	}
	if !strings.Contains(logged.String(), `[imap] me@example.com: created folder "Projekte/2026"`) {
		t.Errorf("the log lacks the folder created:\n%s", logged.String())
	}

	// A folder that exists is what the caller wanted, in whatever case.
	res, errText = f.call(f.im.handleCreateFolder, map[string]any{"name": "projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["folder"] != "Projekte" || res["created"] != false {
		t.Errorf("an existing folder: %v", res)
	}

	if _, errText := f.call(f.im.handleCreateFolder, map[string]any{"name": "INBOX"}); !strings.Contains(errText, "always exists") {
		t.Errorf("creating the inbox: %q", errText)
	}
	if _, errText := f.call(f.im.handleCreateFolder, map[string]any{}); !strings.Contains(errText, "must not be empty") {
		t.Errorf("no name: %q", errText)
	}
}

func TestIMAPDeleteFolder(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Ablage": specialUseArchive, "Spam": `\Junk`},
		mailboxes: []string{"Ablage", "Spam", "Trash", "Leer", "Voll", "Projekte", "Projekte/2026"},
	})
	f.seed("Voll", threadMessage)
	logged := captureLog(t)

	res, errText := f.call(f.im.handleDeleteFolder, map[string]any{"name": "Leer"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["deleted"] != "Leer" || slices.Contains(f.mailboxNames(), "Leer") {
		t.Errorf("result = %v, mailboxes %v", res, f.mailboxNames())
	}
	if !strings.Contains(logged.String(), `[imap] me@example.com: deleted folder "Leer"`) {
		t.Errorf("the log lacks the folder deleted:\n%s", logged.String())
	}

	refused := []struct {
		name, want string
	}{
		{"Voll", "holds 1 message(s)"},
		{"INBOX", "inbox cannot be deleted"},
		{"Ablage", `marked \Archive`},
		{"Spam", `marked \Junk`},
		{"Trash", "the account's Trash folder"},
		{"Projekte", "has subfolders"},
		{"Nirgends", "not found"},
		{"", "name is required"},
	}
	before := f.mailboxNames()
	for _, c := range refused {
		if _, errText := f.call(f.im.handleDeleteFolder, map[string]any{"name": c.name}); !strings.Contains(errText, c.want) {
			t.Errorf("delete_folder %q: %q, want it to contain %q", c.name, errText, c.want)
		}
	}
	if after := f.mailboxNames(); !slices.Equal(before, after) {
		t.Errorf("a refused delete changes nothing: %v, was %v", after, before)
	}
	if n := len(f.messages("Voll")); n != 1 {
		t.Errorf("the message in the refused folder is gone, Voll holds %d", n)
	}

	// Emptied through the tools the message names, the folder can go.
	if _, errText := f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Voll"}); errText != "" {
		t.Fatal(errText)
	}
	if _, errText := f.call(f.im.handleDeleteFolder, map[string]any{"name": "Voll"}); errText != "" {
		t.Errorf("an emptied folder: %s", errText)
	}
	// A subfolder first, then its parent.
	for _, name := range []string{"Projekte/2026", "Projekte"} {
		if _, errText := f.call(f.im.handleDeleteFolder, map[string]any{"name": name}); errText != "" {
			t.Errorf("delete_folder %s: %s", name, errText)
		}
	}
}

// --- Reading in a folder ---

func TestIMAPReadToolsTakeAFolder(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Projekte"}})
	f.seed("Projekte", threadMessage)

	list, errText := f.callList(f.im.handleListConversations, map[string]any{"folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	if len(list) != 1 || list[0]["conversationId"] != conversationID(t) {
		t.Errorf("list_conversations in Projekte = %v", list)
	}
	inbox, _ := f.callList(f.im.handleListConversations, map[string]any{})
	for _, c := range inbox {
		if c["conversationId"] == conversationID(t) {
			t.Error("the inbox must not list a conversation of another folder")
		}
	}

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0]["body"].(string), "wie sieht es aus") {
		t.Errorf("get_conversation in Projekte = %v", msgs)
	}

	found, errText := f.callList(f.im.handleSearchMessages, map[string]any{"query": "sieht", "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	if len(found) != 1 || found[0]["conversationId"] != conversationID(t) {
		t.Errorf("search_messages in Projekte = %v", found)
	}
	if nothing, _ := f.callList(f.im.handleSearchMessages, map[string]any{"query": "sieht"}); len(nothing) != 0 {
		t.Errorf("the inbox search must not see Projekte: %v", nothing)
	}

	if _, errText := f.callList(f.im.handleListConversations, map[string]any{"folder": "Nirgends"}); !strings.Contains(errText, "not found") {
		t.Errorf("an unknown folder: %q", errText)
	}
}

func TestIMAPToolSet(t *testing.T) {
	im := &IMAP{}
	var names []string
	for _, td := range im.Tools() {
		names = append(names, td.Tool.Name)
	}
	want := []string{
		"list_conversations", "get_conversation", "search_messages", "list_mailboxes",
		"list_attachments", "get_attachment",
		"archive_conversation", "delete_conversation", "move_conversation",
		"create_folder", "delete_folder",
		"create_draft", "create_reply_draft", "create_forward_draft",
	}
	if !slices.Equal(names, want) {
		t.Errorf("tools without sending = %v\nwant %v", names, want)
	}
	if got := imapSendToolNames("mail"); !slices.Equal(got, []string{"mail_send_draft", "mail_send_message", "mail_reply_send", "mail_forward_send"}) {
		t.Errorf("send tools = %v", got)
	}
}

func TestMailboxListLookupNamesWhatCaseCannotDecide(t *testing.T) {
	l := &mailboxList{boxes: []*imaplib.MailboxInfo{box("INBOX"), box("Kunden"), box("kunden")}}
	got, err := l.lookup("KUNDEN")
	if got != nil || err == nil || !strings.Contains(err.Error(), `"Kunden" and "kunden"`) {
		t.Errorf("lookup = %v, %v — want both candidates named", got, err)
	}
	if got, err := l.lookup("Nirgends"); got != nil || err != nil {
		t.Errorf("a name no folder has is not an error of its own: %v, %v", got, err)
	}

	// The tools pass the reason on, and do not add a third spelling.
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Kunden", "kunden"}})
	f.seed("INBOX", threadMessage)
	for name, call := range map[string]func() string{
		"create_folder": func() string {
			_, e := f.call(f.im.handleCreateFolder, map[string]any{"name": "KUNDEN"})
			return e
		},
		"move_conversation": func() string {
			_, e := f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conversationID(t), "folder": "KUNDEN", "create": true})
			return e
		},
		"delete_folder": func() string {
			_, e := f.call(f.im.handleDeleteFolder, map[string]any{"name": "KUNDEN"})
			return e
		},
	} {
		if errText := call(); !strings.Contains(errText, "differ only in case") {
			t.Errorf("%s with a name two folders match: %q", name, errText)
		}
	}
	if got := f.mailboxNames(); !slices.Equal(got, []string{"INBOX", "Kunden", "kunden"}) {
		t.Errorf("the folders are %v", got)
	}
}

func TestIMAPMoveSparesWhatAnotherClientMarkedForDeletion(t *testing.T) {
	// The test server has neither UIDPLUS nor — switched off here — MOVE:
	// the path of an old server, where EXPUNGE removes every message
	// flagged \Deleted. A message another client had flagged must survive
	// a move, a delete and the cleanup after sending.
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Mein Entwurf": specialUseDrafts, "Sent mail": specialUseSent},
		mailboxes: []string{"Mein Entwurf", "Sent mail", "Trash", "Projekte"},
	})
	f.im.withoutMove = true
	marked := strings.NewReplacer("Subject: Angebot", "Subject: Vorgemerkt", "<orig-1@example.org>", "<marked-1@example.org>").Replace(threadMessage)
	f.seed("Projekte", threadMessage)
	f.seed("Projekte", marked, imaplib.DeletedFlag)

	if _, errText := f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conversationID(t), "folder": "INBOX", "source_folder": "Projekte"}); errText != "" {
		t.Fatal(errText)
	}
	mb, err := f.user.GetMailbox("Projekte")
	if err != nil {
		t.Fatal(err)
	}
	left := mb.(*memory.Mailbox).Messages
	if len(left) != 1 || !strings.Contains(string(left[0].Body), "Subject: Vorgemerkt") {
		t.Fatalf("Projekte holds %d messages, want the one another client had marked", len(left))
	}
	if !hasFlag(left[0].Flags, imaplib.DeletedFlag) {
		t.Error("the message keeps its \\Deleted mark")
	}
	if got := f.subjects("INBOX"); !slices.Contains(got, "Angebot") {
		t.Errorf("the conversation moved was not moved: %v", got)
	}

	// The same for a delete: the marked message in the inbox stays.
	f.seed("INBOX", marked, imaplib.DeletedFlag)
	if _, errText := f.call(f.im.handleDeleteConversation, map[string]any{"conversation_id": conversationID(t)}); errText != "" {
		t.Fatal(errText)
	}
	inbox, err := f.user.GetMailbox("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	kept := false
	for _, m := range inbox.(*memory.Mailbox).Messages {
		if strings.Contains(string(m.Body), "Subject: Vorgemerkt") && hasFlag(m.Flags, imaplib.DeletedFlag) {
			kept = true
		}
		if strings.Contains(string(m.Body), "Subject: Angebot") {
			t.Error("the conversation deleted is still in the inbox")
		}
	}
	if !kept {
		t.Error("a delete removed the message another client had marked")
	}

	// The same in Drafts, after a send.
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: weg\r\nMessage-ID: <discarded@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag, imaplib.DeletedFlag)
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: raus\r\nMessage-ID: <go@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag)
	if res, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<go@example.com>"}); errText != "" || res["warnings"] != nil {
		t.Fatalf("send_draft: %v %s", res, errText)
	}
	drafts, err := f.user.GetMailbox("Mein Entwurf")
	if err != nil {
		t.Fatal(err)
	}
	rest := drafts.(*memory.Mailbox).Messages
	if len(rest) != 1 || !strings.Contains(string(rest[0].Body), "<discarded@example.com>") || !hasFlag(rest[0].Flags, imaplib.DeletedFlag) {
		t.Errorf("Drafts holds %d messages, want the discarded draft, still marked", len(rest))
	}
}

func TestIMAPToolHints(t *testing.T) {
	readOnly := map[string]bool{}
	for _, td := range (&IMAP{}).Tools() {
		readOnly[td.Tool.Name] = td.Tool.Annotations.ReadOnlyHint != nil && *td.Tool.Annotations.ReadOnlyHint
	}
	for _, name := range []string{"list_conversations", "get_conversation", "search_messages", "list_mailboxes", "list_attachments"} {
		if !readOnly[name] {
			t.Errorf("%s reads only and should say so", name)
		}
	}
	// get_attachment writes a file when output_file names a path — with
	// content a mail's sender chose.
	for _, name := range []string{"get_attachment", "archive_conversation", "delete_conversation", "move_conversation", "create_folder", "delete_folder", "create_draft"} {
		if readOnly[name] {
			t.Errorf("%s changes something and must not claim to be read-only", name)
		}
	}
	// What only adds — a file that must not exist yet, a folder, a draft —
	// is not destructive; what moves or removes is.
	destructive := map[string]bool{}
	for _, td := range (&IMAP{}).Tools() {
		destructive[td.Tool.Name] = td.Tool.Annotations.DestructiveHint == nil || *td.Tool.Annotations.DestructiveHint
	}
	for _, name := range []string{"get_attachment", "create_folder", "create_draft", "create_reply_draft", "create_forward_draft"} {
		if destructive[name] {
			t.Errorf("%s only adds and should not be marked destructive", name)
		}
	}
	for _, name := range []string{"delete_folder", "delete_conversation", "archive_conversation", "move_conversation"} {
		if !destructive[name] {
			t.Errorf("%s moves or removes and must stay marked destructive", name)
		}
	}
}

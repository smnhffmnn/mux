package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/logging"
)

// --- Structure ---

func leaf(mimeType, subType string, mods ...func(*imaplib.BodyStructure)) *imaplib.BodyStructure {
	bs := &imaplib.BodyStructure{MIMEType: mimeType, MIMESubType: subType}
	for _, mod := range mods {
		mod(bs)
	}
	return bs
}

func multi(subType string, parts ...*imaplib.BodyStructure) *imaplib.BodyStructure {
	return &imaplib.BodyStructure{MIMEType: "multipart", MIMESubType: subType, Parts: parts}
}

func attached(name string) func(*imaplib.BodyStructure) {
	return func(bs *imaplib.BodyStructure) {
		bs.Disposition = "attachment"
		bs.DispositionParams = map[string]string{"filename": name}
	}
}

func TestSplitParts(t *testing.T) {
	ids := func(parts []messagePart) []string {
		var out []string
		for _, p := range parts {
			out = append(out, partID(p.path)+" "+p.filename())
		}
		return out
	}
	textID := func(parts []messagePart) string {
		var out []string
		for _, p := range parts {
			out = append(out, partID(p.path)+" "+p.mediaType())
		}
		return strings.Join(out, ", ")
	}

	cases := []struct {
		name        string
		bs          *imaplib.BodyStructure
		wantText    string
		wantAttache []string
	}{
		{"plain text alone", leaf("TEXT", "PLAIN"), "1 text/plain", nil},
		{"html alone", leaf("text", "html"), "1 text/html", nil},
		{"a file alone", leaf("application", "pdf", attached("a.pdf")), "", []string{"1 a.pdf"}},
		{"two formats of one text", multi("alternative", leaf("text", "plain"), leaf("text", "html")), "1 text/plain", nil},
		{"html first, plain wins", multi("alternative", leaf("text", "html"), leaf("text", "plain")), "2 text/plain", nil},
		{
			"text, file, inline picture",
			multi("mixed",
				multi("alternative", leaf("text", "plain"), leaf("text", "html")),
				leaf("application", "pdf", attached("a.pdf")),
				leaf("image", "png", func(bs *imaplib.BodyStructure) { bs.Id = "<logo@x>" }),
			),
			"1.1 text/plain", []string{"2 a.pdf", "3 attachment-3.png"},
		},
		{
			"a text file is a file",
			multi("mixed", leaf("text", "plain"), leaf("text", "plain", attached("notes.txt")), leaf("text", "html", func(bs *imaplib.BodyStructure) {
				bs.Params = map[string]string{"name": "seite.html"}
			})),
			"1 text/plain", []string{"2 notes.txt", "3 seite.html"},
		},
		{
			"an attached message is one attachment",
			multi("mixed", leaf("text", "plain"), leaf("message", "rfc822", func(bs *imaplib.BodyStructure) {
				bs.Envelope = &imaplib.Envelope{Subject: "Weitergeleitet: a/b"}
				bs.BodyStructure = multi("mixed", leaf("text", "plain"), leaf("application", "pdf", attached("innen.pdf")))
			})),
			"1 text/plain", []string{"2 Weitergeleitet_ a_b.eml"},
		},
		{"a calendar invitation is an attachment", multi("mixed", leaf("text", "plain"), leaf("text", "calendar")), "1 text/plain", []string{"2 attachment-2.ics"}},
		{
			// What a mail client writes for text with a picture in the middle,
			// and a mailing list for its footer: all of it is the text.
			"text, picture, more text",
			multi("mixed", leaf("text", "plain"), leaf("image", "jpeg", func(bs *imaplib.BodyStructure) { bs.Disposition = "inline" }), leaf("text", "plain")),
			"1 text/plain, 3 text/plain", []string{"2 attachment-2.jpg"},
		},
		{
			"two formats, a file, then a footer",
			multi("mixed", multi("alternative", leaf("text", "plain"), leaf("text", "html")), leaf("application", "pdf", attached("a.pdf")), leaf("text", "plain")),
			"1.1 text/plain, 3 text/plain", []string{"2 a.pdf"},
		},
		{
			"the HTML format brings its pictures along",
			multi("alternative", leaf("text", "plain"), multi("related", leaf("text", "html"), leaf("image", "png", func(bs *imaplib.BodyStructure) { bs.Id = "<bild@x>" }))),
			"1 text/plain", []string{"2.2 attachment-2.2.png"},
		},
		{
			"only HTML on offer, inside related",
			multi("alternative", multi("related", leaf("text", "html"), leaf("image", "gif"))),
			"1.1 text/html", []string{"1.2 attachment-1.2.gif"},
		},
		{
			"an unknown type gets no made-up extension",
			multi("mixed", leaf("text", "plain"), leaf("application", "x-unknown-thing")),
			"1 text/plain", []string{"2 attachment-2"},
		},
		{"no structure", nil, "", nil},
	}
	for _, c := range cases {
		text, attachments := splitParts(c.bs)
		if got := textID(text); got != c.wantText {
			t.Errorf("%s: text part %q, want %q", c.name, got, c.wantText)
		}
		if got := ids(attachments); !slices.Equal(got, c.wantAttache) {
			t.Errorf("%s: attachments %v, want %v", c.name, got, c.wantAttache)
		}
	}

	inline := messagePart{path: []int{3}, bs: leaf("image", "png", func(bs *imaplib.BodyStructure) { bs.Id = "<logo@x>" })}
	if !inline.info().IsInline {
		t.Error("a picture with a Content-ID and no disposition is inline")
	}
	file := messagePart{path: []int{2}, bs: leaf("image", "png", attached("foto.png"), func(bs *imaplib.BodyStructure) { bs.Id = "<x@y>"; bs.Size = 123 })}
	if info := file.info(); info.IsInline || info.Size != 123 || info.ContentType != "image/png" || info.ID != "2" {
		t.Errorf("a picture sent as a file: %+v", info)
	}
}

func TestPartID(t *testing.T) {
	for id, want := range map[string][]int{"1": {1}, "2": {2}, "1.2": {1, 2}, " 3.1.4 ": {3, 1, 4}} {
		got, err := parsePartID(id)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("parsePartID(%q) = %v, %v", id, got, err)
		}
		if back := partID(got); back != strings.TrimSpace(id) {
			t.Errorf("partID(%v) = %q", got, back)
		}
	}
	for _, id := range []string{"", "0", "1.", "a", "1.-2", "1,2", "<att@x>"} {
		if _, err := parsePartID(id); err == nil {
			t.Errorf("parsePartID(%q) must fail", id)
		}
	}
}

func TestDecodeCharset(t *testing.T) {
	cases := []struct {
		name    string
		data    []byte
		charset string
		want    string
	}{
		{"utf-8", []byte("Grüße"), "utf-8", "Grüße"},
		{"latin-1", []byte{'G', 'r', 0xFC, 0xDF, 'e'}, "ISO-8859-1", "Grüße"},
		{"windows-1252 with a euro sign", []byte{0x80, ' ', '5'}, "windows-1252", "€ 5"},
		{"latin-9 with a euro sign", []byte{0xA4, ' ', '5'}, "iso-8859-15", "€ 5"},
		{"no label, utf-8 inside", []byte("Grüße"), "", "Grüße"},
		{"no label, old bytes inside", []byte{'G', 'r', 0xFC, 0xDF, 'e'}, "", "Grüße"},
		{"a label nobody knows, utf-8 inside", []byte("Grüße"), "x-unknown", "Grüße"},
		{"a wrong label does not garble ascii", []byte("plain"), "x-unknown", "plain"},
	}
	for _, c := range cases {
		if got := decodeCharset(c.data, c.charset); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// --- End to end ---

func TestIMAPGetConversationShowsTextAndAttachments(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)
	// The answer is the later message: conversations are ordered by Date.
	f.seed("INBOX", strings.NewReplacer("Subject: Angebot", "Subject: Re: Unterlagen", "08:00:00", "10:00:00").Replace(threadMessage))

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" {
		t.Fatal(errText)
	}
	if len(msgs) != 2 {
		t.Fatalf("%d messages, want 2", len(msgs))
	}
	first := msgs[0]
	// The text arrives decoded from quoted-printable and ISO-8859-1; the
	// plain part is shown, not the HTML one.
	if first["body"] != "Grüße aus Köln" {
		t.Errorf("body = %q", first["body"])
	}
	raw, _ := json.Marshal(first["attachments"])
	var attachments []imapAttachmentInfo
	if err := json.Unmarshal(raw, &attachments); err != nil {
		t.Fatal(err)
	}
	want := []imapAttachmentInfo{
		{ID: "2", Filename: "Angebot Müller.pdf", ContentType: "application/pdf", Size: int64(len(attachmentPDFEncoded))},
		{ID: "3", Filename: "attachment-3.png", ContentType: "image/png", Size: int64(len(base64Wrapped(attachmentPNG))), IsInline: true},
		{ID: "4", Filename: "zahlen.csv", ContentType: "text/csv", Size: int64(len(attachmentCSV))},
	}
	if !slices.Equal(attachments, want) {
		t.Errorf("attachments = %+v\nwant %+v", attachments, want)
	}
	if _, has := msgs[1]["attachments"]; has || !strings.Contains(msgs[1]["body"].(string), "wie sieht es aus") {
		t.Errorf("a message without attachments: %v", msgs[1])
	}

	list, errText := f.callList(f.im.handleListAttachments, map[string]any{"uid": first["uid"]})
	if errText != "" {
		t.Fatal(errText)
	}
	if len(list) != 3 || list[0]["id"] != "2" || list[0]["filename"] != "Angebot Müller.pdf" {
		t.Errorf("list_attachments = %v", list)
	}
	none, errText := f.callList(f.im.handleListAttachments, map[string]any{"uid": msgs[1]["uid"]})
	if errText != "" || len(none) != 0 {
		t.Errorf("list_attachments of a plain message = %v %s", none, errText)
	}
}

func TestFetchesLeaveMessagesUnseen(t *testing.T) {
	// The test server never sets \\Seen, so the fetch itself is what can be
	// checked: every part is asked for with BODY.PEEK.
	for _, section := range []*imaplib.BodySectionName{peekSection(nil, 0), peekSection([]int{1, 2}, 0), peekSection([]int{1}, imapBodyMaxSize)} {
		if item := string(section.FetchItem()); !strings.HasPrefix(item, "BODY.PEEK[") {
			t.Errorf("fetch item %q would mark the message as read", item)
		}
	}
	if item := string(peekSection([]int{1}, 100).FetchItem()); item != "BODY.PEEK[1]<0.100>" {
		t.Errorf("a limited fetch = %q", item)
	}
}

// attachmentUID returns the UID of the message with attachments.
func (f *mailFixture) attachmentUID() any {
	f.t.Helper()
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" || len(msgs) == 0 {
		f.t.Fatalf("the message with attachments is not there: %s", errText)
	}
	return msgs[0]["uid"]
}

func TestIMAPGetAttachmentAsBlob(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	f.seed("INBOX", attachmentMessage)
	uid := f.attachmentUID()

	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["filename"] != "Angebot Müller.pdf" || res["contentType"] != "application/pdf" || res["size"] != float64(len(attachmentPDF)) {
		t.Errorf("result = %v", res)
	}
	id, _ := res["blob"].(string)
	if id == "" || res["blobRef"] != "blob:"+id || !strings.Contains(res["blobUrl"].(string), id) {
		t.Fatalf("the result names no blob: %v", res)
	}
	if got := readBlob(t, store, id); !bytes.Equal(got, attachmentPDF) {
		t.Errorf("the blob holds %d bytes, want the PDF", len(got))
	}
	if info, err := store.Get(id); err != nil || info.Name != "Angebot Müller.pdf" || info.ContentType != "application/pdf" {
		t.Errorf("the blob's description: %+v (%v)", info, err)
	}

	// The 8bit file: delivered as it is, the bytes of the part.
	res, errText = f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "4", "output_file": "blob"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := readBlob(t, store, res["blob"].(string)); string(got) != attachmentCSV {
		t.Errorf("the CSV blob holds %q", got)
	}
}

func TestIMAPGetAttachmentImageIsShown(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	f.seed("INBOX", attachmentMessage)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := f.im.handleGetAttachment(ctx, toolRequest(map[string]any{"uid": f.attachmentUID(), "attachment_id": "3"}))
	if err != nil || res.IsError {
		t.Fatalf("get_attachment: %v %v", err, res)
	}
	img, ok := res.Content[len(res.Content)-1].(mcp.ImageContent)
	if !ok {
		t.Fatalf("a small picture comes back as image content too, got %T", res.Content[len(res.Content)-1])
	}
	if got, _ := base64.StdEncoding.DecodeString(img.Data); !bytes.Equal(got, attachmentPNG) || img.MIMEType != "image/png" {
		t.Errorf("image content: %s, %d bytes", img.MIMEType, len(got))
	}
	text, _ := res.Content[0].(mcp.TextContent)
	if got := readBlob(t, store, blobIDFromJSON(t, text.Text)); !bytes.Equal(got, attachmentPNG) {
		t.Error("the picture is stored as a blob as well")
	}
}

// blobIDFromJSON reads the blob field of a JSON result.
func blobIDFromJSON(t *testing.T, text string) string {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, text)
	}
	id, _ := out["blob"].(string)
	if id == "" {
		t.Fatalf("no blob in the result:\n%s", text)
	}
	return id
}

func TestIMAPGetAttachmentToAPath(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Mein Entwurf": specialUseDrafts},
		mailboxes: []string{"Mein Entwurf", "Projekte"},
	})
	useTestBlobStore(t)
	f.seed("Projekte", attachmentMessage)
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation(), "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	uid := msgs[0]["uid"]
	target := filepath.Join(t.TempDir(), "ablage", "angebot.pdf")
	entries, restore := logging.Capture()
	defer restore()

	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2", "folder": "Projekte", "output_file": target})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["path"] != target || res["bytesWritten"] != float64(len(attachmentPDF)) || res["blob"] != nil {
		t.Errorf("result = %v", res)
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, attachmentPDF) {
		t.Errorf("the file holds %d bytes (%v), want the PDF", len(got), err)
	}
	written := 0
	for _, e := range entries() {
		if e.Component != "output" || e.Message != "file written" {
			continue
		}
		written++
		if path, _ := e.Attr("path"); path != target {
			t.Errorf("the record names %v, want %s", path, target)
		}
		if n, _ := e.Attr("bytes"); n != int64(len(attachmentPDF)) {
			t.Errorf("the record counts %v bytes, want %d", n, len(attachmentPDF))
		}
	}
	if written != 1 {
		t.Errorf("a file written to disk is logged once, got %d records", written)
	}

	if _, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2", "folder": "Projekte", "output_file": target}); !strings.Contains(errText, "already exists") {
		t.Errorf("an existing file is not overwritten: %q", errText)
	}
	if _, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2", "folder": "Projekte", "output_file": "relativ.pdf"}); !strings.Contains(errText, "absolute path") {
		t.Errorf("a relative path: %q", errText)
	}
}

func TestIMAPGetAttachmentInlineWithoutBlobStore(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	useTestBlobStore(t)
	SetBlobStore(nil)
	f.seed("INBOX", attachmentMessage)
	uid := f.attachmentUID()

	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2"})
	if errText != "" {
		t.Fatal(errText)
	}
	content, err := base64.StdEncoding.DecodeString(res["contentBytes"].(string))
	if err != nil || !bytes.Equal(content, attachmentPDF) {
		t.Errorf("contentBytes holds %d bytes (%v), want the PDF", len(content), err)
	}
	if !strings.Contains(res["note"].(string), "output_file") {
		t.Errorf("the note names the way to a file: %v", res["note"])
	}
	if _, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": uid, "attachment_id": "2", "output_file": "blob"}); !strings.Contains(errText, "no blob store") {
		t.Errorf("output_file=blob without a store: %q", errText)
	}
}

func TestIMAPGetAttachmentRefusals(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	useTestBlobStore(t)
	f.seed("INBOX", attachmentMessage)
	uid := f.attachmentUID()

	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"no uid", map[string]any{"attachment_id": "2"}, "uid is required"},
		{"no attachment", map[string]any{"uid": uid}, "attachment_id are required"},
		{"not a part number", map[string]any{"uid": uid, "attachment_id": "angebot.pdf"}, "not a part number"},
		{"a part that is not there", map[string]any{"uid": uid, "attachment_id": "9"}, "has no part 9"},
		{"a multipart node is not a part to fetch", map[string]any{"uid": uid, "attachment_id": "1"}, "has no part 1"},
		{"a message that is not there", map[string]any{"uid": 99999, "attachment_id": "2"}, "no message with UID 99999 in INBOX"},
		{"an unknown folder", map[string]any{"uid": uid, "attachment_id": "2", "folder": "Nirgends"}, "not found"},
	}
	for _, c := range cases {
		if _, errText := f.call(f.im.handleGetAttachment, c.args); !strings.Contains(errText, c.want) {
			t.Errorf("%s: %q, want it to contain %q", c.name, errText, c.want)
		}
	}
	if _, errText := f.callList(f.im.handleListAttachments, map[string]any{"uid": 99999}); !strings.Contains(errText, "no message with UID 99999") {
		t.Errorf("list_attachments of a message that is not there: %q", errText)
	}
}

func TestIMAPGetAttachmentTextPartByNumber(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	f.seed("INBOX", attachmentMessage)

	// The HTML version of the text is no attachment, but a part like any
	// other: its number fetches it.
	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": f.attachmentUID(), "attachment_id": "1.2"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := readBlob(t, store, res["blob"].(string)); string(got) != "<p>Nur im HTML</p>" || res["contentType"] != "text/html" {
		t.Errorf("part 1.2: %q as %v", got, res["contentType"])
	}
}

func TestAttachmentNamesAsServersReportThem(t *testing.T) {
	cases := []struct {
		name        string
		disposition map[string]string
		params      map[string]string
		want        string
	}{
		{"decoded by the server", map[string]string{"filename": "Angebot Müller.pdf"}, nil, "Angebot Müller.pdf"},
		{"RFC 2231, passed on as written", map[string]string{"filename*": "utf-8''Angebot%20M%C3%BCller.pdf"}, nil, "Angebot Müller.pdf"},
		{"RFC 2231 in pieces", map[string]string{"filename*0*": "utf-8''Angebot%20", "filename*1*": "M%C3%BCller", "filename*2": ".pdf"}, nil, "Angebot Müller.pdf"},
		{"upper-case keys", map[string]string{"FILENAME*": "utf-8''a%20b.txt"}, nil, "a b.txt"},
		{"an encoded-word in windows-1252", map[string]string{"filename": "=?windows-1252?Q?Gr=FC=DFe.txt?="}, nil, "Grüße.txt"},
		{"an encoded-word in koi8-r", nil, map[string]string{"name": "=?koi8-r?B?8NLJ18XULnR4dA==?="}, "Привет.txt"},
		{"only the Content-Type names it", nil, map[string]string{"name": "bild.png"}, "bild.png"},
		{"the disposition wins", map[string]string{"filename": "richtig.pdf"}, map[string]string{"name": "anders.pdf"}, "richtig.pdf"},
		{"a quote in the name", map[string]string{"filename": `sagt "hallo".txt`}, nil, `sagt "hallo".txt`},
		{"nothing", nil, map[string]string{"charset": "utf-8"}, ""},
	}
	for _, c := range cases {
		p := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "application", MIMESubType: "pdf", DispositionParams: c.disposition, Params: c.params}}
		if got := p.declaredName(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	// A text part named only in the extended form is a file all the same.
	text := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "text", MIMESubType: "plain", Disposition: "inline", DispositionParams: map[string]string{"filename*": "utf-8''notiz.txt"}}}
	if !text.isFile() || text.isBodyText() {
		t.Error("a named text part is a file, not the message's text")
	}
}

func TestDecodeBase64Lenient(t *testing.T) {
	want := patterned(100)
	std := base64.StdEncoding.EncodeToString(want)
	for name, in := range map[string]string{
		"as it should be":      std,
		"in lines":             string(base64Wrapped(want)),
		"without padding":      strings.TrimRight(std, "="),
		"with spaces and tabs": strings.ReplaceAll(std, "A", "A \t"),
		"lone line endings":    strings.ReplaceAll(string(base64Wrapped(want)), "\r\n", "\n"),
	} {
		got, err := decodeBase64Lenient([]byte(in))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v, %d bytes", name, err, len(got))
		}
	}
	for name, in := range map[string]string{"not base64": "QUJD!QUJD", "cut in a group": "QUJDQ"} {
		if _, err := decodeBase64Lenient([]byte(in)); err == nil {
			t.Errorf("%s must fail", name)
		}
	}
}

func TestDecodeCharsetWhenTheLabelIsWrong(t *testing.T) {
	latin := []byte{'G', 'r', 0xFC, 0xDF, 'e'}
	for _, label := range []string{"us-ascii", "US-ASCII", "unknown-8bit", "x-nobody-knows", ""} {
		if got := decodeCharset(latin, label); got != "Grüße" {
			t.Errorf("old Western bytes labelled %q: %q, want them read, not dropped", label, got)
		}
	}
	if got := decodeCharset([]byte("Grüße"), "us-ascii"); got != "Grüße" {
		t.Errorf("UTF-8 labelled us-ascii: %q", got)
	}
}

func TestStripHTMLLeavesWhatAReaderSees(t *testing.T) {
	in := `<html><head><style type="text/css">p { color: red } .hidden { display:none }</style>
<script>var x = "<b>not text</b>";</script></head>
<body><p>Gr&uuml;&szlig;e &amp; bis bald&nbsp;!</p><STYLE>b{}</STYLE><p>Zweiter Absatz &#8364; 5</p></body></html>`
	got := stripHTMLTags(in)
	for _, gone := range []string{"color", "display", "var x", "not text", "b{}", "&uuml;", "&amp;"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q is in the text:\n%s", gone, got)
		}
	}
	for _, want := range []string{"Grüße & bis bald", "Zweiter Absatz € 5"} {
		if !strings.Contains(got, want) {
			t.Errorf("the text lacks %q:\n%s", want, got)
		}
	}
	if got := stripHTMLTags("ohne Tags, a < b"); got != "ohne Tags, a" {
		t.Errorf("an unfinished tag ends the text: %q", got)
	}
}

func TestExtractTextConvertsTheCharset(t *testing.T) {
	// The reading of a whole message — the way for a server that reports no
	// structure.
	single := "Subject: x\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nGr=FC=DFe"
	if got := extractTextFromMessage(strings.NewReader(single)); got != "Grüße" {
		t.Errorf("single part: %q", got)
	}
	htmlOnly := "Subject: x\r\nContent-Type: text/html; charset=windows-1252\r\n\r\n<p>Gr\xfc\xdfe &amp; mehr</p>"
	if got := extractTextFromMessage(strings.NewReader(htmlOnly)); got != "Grüße & mehr" {
		t.Errorf("HTML alone: %q", got)
	}
	if got := extractTextFromMessage(strings.NewReader(attachmentMessage)); got != "Grüße aus Köln" {
		t.Errorf("multipart: %q", got)
	}
}

func TestIMAPGetAttachmentNamesTheMessageItCameFrom(t *testing.T) {
	// A UID means something only in its folder. The same number in another
	// folder is another message; the result shows which one was read.
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Mein Entwurf": specialUseDrafts},
		mailboxes: []string{"Mein Entwurf", "Projekte"},
	})
	useTestBlobStore(t)
	f.seed("Projekte", attachmentMessage)
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation(), "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}

	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": msgs[0]["uid"], "attachment_id": "2", "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	origin, _ := res["message"].(map[string]any)
	if origin["folder"] != "Projekte" || origin["subject"] != "Unterlagen" || origin["sender"] != "alice@example.org" || origin["uid"] != msgs[0]["uid"] {
		t.Errorf("message = %v", origin)
	}
	// Without the folder the UID is looked up in the inbox, where it is not.
	if _, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": msgs[0]["uid"], "attachment_id": "2"}); !strings.Contains(errText, "belongs to the folder it was read in") {
		t.Errorf("a UID without its folder: %q", errText)
	}
}

func TestIMAPGetAttachmentWithDamagedBase64(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	// No padding and a stray space: what strict decoding refuses and mail
	// carries anyway.
	sloppy := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte("inhalt!")), "=")
	f.seed("INBOX", strings.Replace(attachmentMessage, attachmentPDFEncoded, sloppy[:4]+" "+sloppy[4:], 1))

	res, errText := f.call(f.im.handleGetAttachment, map[string]any{"uid": f.attachmentUID(), "attachment_id": "2"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := readBlob(t, store, res["blob"].(string)); string(got) != "inhalt!" {
		t.Errorf("the attachment decodes to %q", got)
	}
}

func TestDecodeCharsetGoesByTheBytes(t *testing.T) {
	latin := []byte{'G', 'r', 0xFC, 0xDF, 'e', ' ', 'a', 'u', 's', ' ', 'K', 0xF6, 'l', 'n'}
	for name, c := range map[string]struct {
		data    []byte
		charset string
		want    string
	}{
		"old Western bytes labelled utf-8": {latin, "utf-8", "Grüße aus Köln"},
		"UTF-8 labelled iso-8859-1":        {[]byte("Grüße aus Köln"), "iso-8859-1", "Grüße aus Köln"},
		"UTF-8 labelled windows-1252":      {[]byte("Grüße"), "windows-1252", "Grüße"},
		"Cyrillic in its own charset":      {[]byte{0xF0, 0xD2, 0xC9, 0xD7, 0xC5, 0xD4}, "koi8-r", "Привет"},
		"Latin-1 proper":                   {latin, "ISO-8859-1", "Grüße aus Köln"},
	} {
		if got := decodeCharset(c.data, c.charset); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAttachmentNamesInOtherCharsets(t *testing.T) {
	for name, c := range map[string]struct {
		params map[string]string
		want   string
	}{
		"RFC 2231 in iso-8859-1":            {map[string]string{"filename*": "iso-8859-1''Gr%FC%DFe.txt"}, "Grüße.txt"},
		"RFC 2231 in windows-1251":          {map[string]string{"filename*": "windows-1251'ru'%CF%F0%E8%E2%E5%F2.txt"}, "Привет.txt"},
		"pieces, the charset named once":    {map[string]string{"filename*0*": "iso-8859-1''Gr%FC", "filename*1*": "%DFe", "filename*2": ".txt"}, "Grüße.txt"},
		"pieces out of order in the map":    {map[string]string{"filename*1": "b.txt", "filename*0": "a"}, "ab.txt"},
		"an extended value without charset": {map[string]string{"filename*": "plain.txt"}, "plain.txt"},
	} {
		p := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "application", MIMESubType: "pdf", DispositionParams: c.params}}
		if got := p.declaredName(); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestStripHTMLKeepsTheTextAfterAScript(t *testing.T) {
	in := `<p>Davor</p><script>if (a < b) { x = "</p>"; }</script><p>Wichtiger Text danach</p><style>a > b { c: "<" }</style><p>Und danach</p>`
	got := stripHTMLTags(in)
	for _, want := range []string{"Davor", "Wichtiger Text danach", "Und danach"} {
		if !strings.Contains(got, want) {
			t.Errorf("the text lacks %q: %q", want, got)
		}
	}
	if strings.Contains(got, "x =") || strings.Contains(got, "c:") {
		t.Errorf("script or style content is in the text: %q", got)
	}
}

func TestStripHTMLWithLettersThatChangeLengthWithTheirCase(t *testing.T) {
	// Lowering "Ⱥ" makes it a byte longer, lowering "İ" shorter: an end tag
	// looked for in a lowered copy is found at a place that is not its place
	// in the text.
	for name, filler := range map[string]string{"growing": strings.Repeat("Ⱥ", 20), "shrinking": strings.Repeat("İK", 20)} {
		in := "<p>Davor</p><style>/* " + filler + " */ .x{color:red}</style><p>Sichtbarer Text</p><SCRIPT>" + filler + "</SCRIPT><p>Ende</p>"
		got := stripHTMLTags(in)
		if got != "DavorSichtbarer TextEnde" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestDecodeCharsetKnowsTheNamesOfTheWesternCharsets(t *testing.T) {
	for _, label := range []string{"ANSI_X3.4-1968", "ascii", "iso8859-1", "ISO_8859-1", "cp1252", "l1", "latin1"} {
		if got := decodeCharset([]byte("Grüße"), label); got != "Grüße" {
			t.Errorf("UTF-8 under the label %q: %q", label, got)
		}
		if got := decodeCharset([]byte{'G', 'r', 0xFC, 0xDF, 'e'}, label); got != "Grüße" {
			t.Errorf("Latin-1 bytes under the label %q: %q", label, got)
		}
	}
	if got := decodeCharset([]byte("caf\xe9\r\n"), "utf-8"); got != "café\r\n" {
		t.Errorf("Latin-1 labelled utf-8, ending in a line break: %q", got)
	}
}

func TestTextEndsWhereItsAuthorEndedIt(t *testing.T) {
	// A text in an old single-byte charset whose last letter is an accented
	// one: that byte looks like the start of a UTF-8 character with nothing
	// after it. It is a letter, and stays.
	jose := []byte("Gracias, Jos\xe9")
	for _, label := range []string{"", "iso-8859-1", "windows-1252", "iso-8859-15", "x-nobody-knows", "utf-8"} {
		if got := decodeCharset(jose, label); got != "Gracias, José" {
			t.Errorf("label %q: %q", label, got)
		}
		part := &imaplib.BodyStructure{MIMEType: "text", MIMESubType: "plain", Params: map[string]string{"charset": label}}
		if got, cut := decodeTextPart(jose, part, 1000); got != "Gracias, José" || cut {
			t.Errorf("as a text part, label %q: %q, cut = %v", label, got, cut)
		}
	}

	// Only where a limit did cut is the half of a character at the end
	// dropped — under any label.
	whole := []byte("Köln ist schön")
	limit := len("Köln ist sch") + 1 // in the middle of the ö
	for _, label := range []string{"", "utf-8", "iso-8859-1", "x-nobody-knows"} {
		part := &imaplib.BodyStructure{MIMEType: "text", MIMESubType: "plain", Params: map[string]string{"charset": label}}
		if got, cut := decodeTextPart(whole, part, limit); got != "Köln ist sch" || !cut {
			t.Errorf("cut in a character, label %q: %q, cut = %v", label, got, cut)
		}
	}

	// A part that fills the limit to the byte is whole.
	exact := []byte("genau so lang")
	part := &imaplib.BodyStructure{MIMEType: "text", MIMESubType: "plain"}
	if got, cut := decodeTextPart(exact, part, len(exact)); got != "genau so lang" || cut {
		t.Errorf("a part as long as the limit: %q, cut = %v", got, cut)
	}
	if _, cut := decodeTextPart(append(exact, '!'), part, len(exact)); !cut {
		t.Error("a part one byte longer than the limit is cut")
	}
}

func TestIMAPLatin1TextKeepsItsLastLetter(t *testing.T) {
	// End to end: the part ends with the letter, before the line break that
	// belongs to the boundary.
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", "From: a@example.org\r\nTo: me@example.com\r\nSubject: Saludo\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <jose@example.org>\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: multipart/mixed; boundary=\"s\"\r\n\r\n--s\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nGracias, Jos=E9\r\n--s--\r\n")
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": makeConversationID(normalizeSubject("Saludo"))})
	if errText != "" {
		t.Fatal(errText)
	}
	if msgs[0]["body"] != "Gracias, José" || msgs[0]["contentError"] != nil {
		t.Errorf("body = %q, contentError = %v", msgs[0]["body"], msgs[0]["contentError"])
	}
}

func TestStripHTMLEndTagIsTheElementsOwn(t *testing.T) {
	if got := stripHTMLTags(`<p>A</p><script>var a="</scripts>"; hidden text</script><p>B</p>`); got != "AB" {
		t.Errorf("an end tag of another name inside a script: %q", got)
	}
	// "İ" lowers to "i": a tag spelled with it is not a script, and what
	// follows it is text a browser shows.
	if got := stripHTMLTags("<p>A</p><SCRİPT>sichtbar</SCRİPT><p>B</p>"); got != "AsichtbarB" {
		t.Errorf("a tag that only lowers to script: %q", got)
	}
	if got := stripHTMLTags("<p>A</p><Script type='x'>weg</SCRIPT >B<STYLE\n>weg</style\t>C"); got != "ABC" {
		t.Errorf("script and style in any case, with space in the tags: %q", got)
	}
}

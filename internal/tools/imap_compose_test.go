package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/blob"
	"github.com/smnhffmnn/mux/internal/config"
)

// --- Helpers ---

// mimePart is one part of a parsed multipart message, its content decoded.
type mimePart struct {
	mediaType string
	params    map[string]string
	filename  string
	encoding  string
	header    map[string][]string
	content   []byte
	raw       []byte // as transferred
}

// parseMultipart reads a multipart/mixed message into its parts.
func parseMultipart(t *testing.T, raw string) (*mail.Message, []mimePart) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("the message does not parse: %v\n%s", err, raw)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" {
		t.Fatalf("Content-Type = %q (%v), want multipart/mixed", msg.Header.Get("Content-Type"), err)
	}
	var parts []mimePart
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		// NextRawPart: the content stays in its transfer encoding, so the
		// test sees what travels.
		p, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading the parts: %v", err)
		}
		body, err := io.ReadAll(p)
		if err != nil {
			t.Fatal(err)
		}
		part := mimePart{header: p.Header, raw: body, encoding: p.Header.Get("Content-Transfer-Encoding")}
		part.mediaType, part.params, _ = mime.ParseMediaType(p.Header.Get("Content-Type"))
		if _, dp, err := mime.ParseMediaType(p.Header.Get("Content-Disposition")); err == nil {
			part.filename = dp["filename"]
		}
		decoded, err := io.ReadAll(decodeTransferEncoding(bytes.NewReader(body), part.encoding))
		if err != nil {
			t.Fatalf("part %q does not decode as %s: %v", part.filename, part.encoding, err)
		}
		part.content = decoded
		parts = append(parts, part)
	}
	return msg, parts
}

// patterned returns n bytes that are not all alike, so a shifted or repeated
// chunk shows.
func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// attachmentNames lists the names a result reports under attachments.
func attachmentNames(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m["name"].(string)+" ("+m["source"].(string)+")")
		}
	}
	return out
}

// --- Segments ---

func TestFileSegmentEncodesInLines(t *testing.T) {
	for _, n := range []int{0, 1, 56, 57, 58, 113, 114, 115, base64LineBytes * 256, base64LineBytes*256 + 1, 100_000} {
		content := patterned(n)
		seg := &fileSegment{path: writeTestFile(t, "f.bin", content), name: "f.bin", raw: int64(n)}

		rc, err := seg.open()
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		encoded, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if int64(len(encoded)) != seg.size() {
			t.Errorf("%d bytes: %d encoded, size() announced %d", n, len(encoded), seg.size())
		}
		if bytes.HasSuffix(encoded, []byte("\r\n")) {
			t.Errorf("%d bytes: the encoding must not end in a line break", n)
		}
		for _, line := range strings.Split(string(encoded), "\r\n") {
			if len(line) > 76 {
				t.Errorf("%d bytes: a line of %d characters", n, len(line))
			}
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(encoded), "\r\n", ""))
		if err != nil || !bytes.Equal(decoded, content) {
			t.Errorf("%d bytes: the encoding does not decode to the file (%v)", n, err)
		}
		if !bytes.Equal(base64Wrapped(content), encoded) {
			t.Errorf("%d bytes: base64Wrapped and fileSegment disagree", n)
		}
	}
}

func TestFileSegmentRefusesAChangedFile(t *testing.T) {
	path := writeTestFile(t, "f.bin", patterned(1000))
	seg := &fileSegment{path: path, name: "f.bin", raw: 1000}

	if err := os.WriteFile(path, patterned(400), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := seg.open(); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("a file that shrank: err = %v, want it refused", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := seg.open(); err == nil {
		t.Error("a file that is gone must fail to open")
	}
}

// --- Encoding ---

func TestComposeWithAttachments(t *testing.T) {
	im := &IMAP{user: testAccount, fromName: "Jörg Müller", domain: "example.com"}
	pdf := patterned(5000)
	m := outgoingMail{
		To:      []string{"a@example.org"},
		Cc:      []string{"c@example.org"},
		Bcc:     []string{"hidden@example.org"},
		Subject: "Unterlagen",
		Body:    "Grüße\nanbei die Dateien",
	}
	m.addFiles([]inputAttachment{
		{path: writeTestFile(t, "a.pdf", pdf), name: "Angebot Müller.pdf", contentType: "application/pdf", size: int64(len(pdf))},
		{path: writeTestFile(t, "b.txt", []byte("notiz")), name: `sagt "hallo".txt`, contentType: "text/plain; charset=utf-8", size: 5},
		{path: writeTestFile(t, "c.bin", nil), name: "leer.bin", contentType: "application/octet-stream", size: 0},
	})

	raw, id := composeRaw(t, im, m)
	if bytes.ContainsFunc(raw, func(r rune) bool { return r > 127 }) {
		t.Error("the composed message must be 7-bit clean")
	}
	if bytes.Contains(bytes.ReplaceAll(raw, []byte("\r\n"), nil), []byte("\n")) {
		t.Error("every line must end in CRLF")
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 78 {
			t.Errorf("a line of %d characters: %q", len(line), line)
		}
	}

	msg, parts := parseMultipart(t, string(raw))
	if msg.Header.Get("Message-ID") != id || msg.Header.Get("Bcc") != "<hidden@example.org>" || msg.Header.Get("Cc") != "<c@example.org>" {
		t.Errorf("headers: Message-ID %q, Bcc %q, Cc %q", msg.Header.Get("Message-ID"), msg.Header.Get("Bcc"), msg.Header.Get("Cc"))
	}
	if len(parts) != 4 {
		t.Fatalf("%d parts, want the text and three files", len(parts))
	}
	if parts[0].mediaType != "text/plain" || string(parts[0].content) != "Grüße\r\nanbei die Dateien" {
		t.Errorf("text part: %s %q", parts[0].mediaType, parts[0].content)
	}
	if parts[1].filename != "Angebot Müller.pdf" || parts[1].mediaType != "application/pdf" || parts[1].encoding != "base64" || !bytes.Equal(parts[1].content, pdf) {
		t.Errorf("pdf part: name %q, type %s, encoding %s, %d bytes", parts[1].filename, parts[1].mediaType, parts[1].encoding, len(parts[1].content))
	}
	// The name parameter of the Content-Type is what older clients read.
	if name, err := new(mime.WordDecoder).DecodeHeader(parts[1].params["name"]); err != nil || name != "Angebot Müller.pdf" {
		t.Errorf("Content-Type name = %q (%v)", parts[1].params["name"], err)
	}
	if parts[2].filename != `sagt "hallo".txt` || parts[2].params["name"] != `sagt "hallo".txt` || parts[2].params["charset"] != "utf-8" || string(parts[2].content) != "notiz" {
		t.Errorf("txt part: name %q, params %v, content %q", parts[2].filename, parts[2].params, parts[2].content)
	}
	if parts[3].filename != "leer.bin" || len(parts[3].content) != 0 {
		t.Errorf("an empty file is an attachment without bytes: %q, %d bytes", parts[3].filename, len(parts[3].content))
	}
}

func TestSendHeadsTakeBccOutOfAComposedMessage(t *testing.T) {
	im := &IMAP{user: testAccount, domain: "example.com"}
	enc := im.compose(outgoingMail{To: []string{"a@example.org"}, Bcc: []string{"hidden@example.org", "second@example.org"}, Subject: "x", Body: "y"})

	out := sendHeads(enc.head, time.Now())
	recipients, err := headerRecipients(enc.head)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(recipients, []string{"a@example.org", "hidden@example.org", "second@example.org"}) {
		t.Errorf("recipients = %v", recipients)
	}
	if bytes.Contains(mailBytes(t, enc, out.transmitHead), []byte("hidden@example.org")) || bytes.Contains(out.transmitHead, []byte("Bcc")) {
		t.Errorf("Bcc must not be transmitted:\n%s", out.transmitHead)
	}
	if !bytes.Contains(out.sentHead, []byte("Bcc: <hidden@example.org>, <second@example.org>\r\n")) {
		t.Errorf("the Sent copy keeps Bcc:\n%s", out.sentHead)
	}
}

func TestAttachmentHeader(t *testing.T) {
	cases := []struct {
		name, contentType string
		params            map[string]string
		wantType          string
	}{
		{"plain.txt", "text/plain", nil, "text/plain"},
		{"Übersicht 2026.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", nil, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{"semi;colon.csv", "text/csv; charset=utf-8", nil, "text/csv"},
		{"x.bin", "not a type", nil, "application/octet-stream"},
		{"alt.pdf", "application/pdf", map[string]string{"NAME": "anders.pdf", "boundary": "b"}, "application/pdf"},
		{strings.Repeat("Sehr langer Name mit Umlauten äöü ", 6) + ".pdf", "application/pdf", nil, "application/pdf"},
	}
	for _, c := range cases {
		head := string(attachmentHeader(c.contentType, c.params, c.name, "base64"))
		for _, line := range strings.Split(strings.TrimSuffix(head, "\r\n"), "\r\n") {
			if len(line) > 998 {
				t.Errorf("%s: a header line of %d characters", c.name, len(line))
			}
		}
		msg, err := mail.ReadMessage(strings.NewReader(head + "\r\n"))
		if err != nil {
			t.Fatalf("%s: %v\n%s", c.name, err, head)
		}
		mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
		if err != nil || mediaType != c.wantType {
			t.Errorf("%s: Content-Type %q (%v), want %s", c.name, msg.Header.Get("Content-Type"), err, c.wantType)
		}
		if name, _ := new(mime.WordDecoder).DecodeHeader(params["name"]); name != c.name {
			t.Errorf("%s: Content-Type name %q", c.name, name)
		}
		if _, ok := params["boundary"]; ok {
			t.Errorf("%s: a boundary must not be taken over", c.name)
		}
		disposition, dp, err := mime.ParseMediaType(msg.Header.Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || dp["filename"] != c.name {
			t.Errorf("%s: Content-Disposition %q (%v)", c.name, msg.Header.Get("Content-Disposition"), err)
		}
		if msg.Header.Get("Content-Transfer-Encoding") != "base64" {
			t.Errorf("%s: encoding %q", c.name, msg.Header.Get("Content-Transfer-Encoding"))
		}
	}
}

func TestEmlFileName(t *testing.T) {
	for subject, want := range map[string]string{
		"Angebot":          "Angebot.eml",
		" Re: a/b\\c: d? ": "Re_ a_b_c_ d_.eml",
		"":                 "forwarded message.eml",
		"zeile\r\nzwei":    "zeilezwei.eml",
	} {
		if got := emlFileName(subject); got != want {
			t.Errorf("emlFileName(%q) = %q, want %q", subject, got, want)
		}
	}
	if got := emlFileName(strings.Repeat("ä", 500)); len(got) > 130 {
		t.Errorf("a long subject gives a name of %d bytes", len(got))
	}
}

// --- End to end: new mail ---

func TestIMAPCreateDraftThenSendDraft(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	sheet := patterned(3000)
	info, err := store.Put(bytes.NewReader(sheet), blob.Meta{Name: "Zahlen.xlsx", ContentType: "application/vnd.ms-excel", Source: "upload"})
	if err != nil {
		t.Fatal(err)
	}
	notePath := writeTestFile(t, "notiz.txt", []byte("von der Platte"))
	logged := captureIMAPLog(t)

	draft, errText := f.call(f.im.handleCreateDraft, map[string]any{
		"to":      "Alice <alice@example.org>, bob@example.org",
		"cc":      "carol@example.org",
		"bcc":     "hidden@example.org",
		"subject": "Zahlen für März",
		"body":    "Hallo,\nanbei die Zahlen.",
		"attachments": []any{
			"blob:" + info.ID,
			map[string]any{"file": notePath, "name": "Notiz.txt"},
		},
	})
	if errText != "" {
		t.Fatal(errText)
	}
	draftID, _ := draft["draft_id"].(string)
	if draftID == "" || draft["status"] != "draft_created" || draft["folder"] != "Mein Entwurf" {
		t.Fatalf("draft result = %v", draft)
	}
	if !slices.Equal(stringsOf(draft["to"]), []string{"alice@example.org", "bob@example.org"}) || !slices.Equal(stringsOf(draft["bcc"]), []string{"hidden@example.org"}) {
		t.Errorf("recipients in the result: to %v, bcc %v", draft["to"], draft["bcc"])
	}
	if got := attachmentNames(draft["attachments"]); !slices.Equal(got, []string{"Zahlen.xlsx (file)", "Notiz.txt (file)"}) {
		t.Errorf("attachments in the result = %v", got)
	}
	if _, err := store.Get(info.ID); err == nil {
		t.Error("the blob is used up once the draft is stored")
	}
	if _, err := os.Stat(notePath); err != nil {
		t.Errorf("a file given by path stays where it is: %v", err)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("create_draft must not send, deliveries = %d", n)
	}
	logged.expect(t, slog.LevelInfo, "draft stored", map[string]any{"account": testAccount, "message_id": draftID, "folder": "Mein Entwurf", "attachments": int64(2)})
	// A file mux read from its own disk is named in the log; a blob is not.
	logged.expect(t, slog.LevelInfo, "attaching local file", map[string]any{"account": testAccount, "path": notePath, "bytes": int64(14), "name": "Notiz.txt"})
	if n := len(logged.records("attaching local file")); n != 1 {
		t.Errorf("the log names the file read from disk, and only that, it names %d:\n%s", n, logged)
	}

	drafts := f.messages("Mein Entwurf")
	if len(drafts) != 1 {
		t.Fatalf("Drafts holds %d messages, want 1", len(drafts))
	}
	msg, parts := parseMultipart(t, drafts[0])
	if msg.Header.Get("Bcc") != "<hidden@example.org>" || msg.Header.Get("In-Reply-To") != "" {
		t.Errorf("the draft keeps Bcc and answers nothing: Bcc %q, In-Reply-To %q", msg.Header.Get("Bcc"), msg.Header.Get("In-Reply-To"))
	}
	if len(parts) != 3 || !bytes.Equal(parts[1].content, sheet) || parts[1].mediaType != "application/vnd.ms-excel" || string(parts[2].content) != "von der Platte" || parts[2].filename != "Notiz.txt" {
		t.Fatalf("the draft's parts do not carry the files")
	}

	sent, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": draftID})
	if errText != "" {
		t.Fatal(errText)
	}
	if sent["sent"] != true || sent["warnings"] != nil {
		t.Errorf("send result = %v", sent)
	}
	got := f.smtp.got()
	if len(got) != 1 {
		t.Fatalf("SMTP received %d messages, want 1", len(got))
	}
	if !slices.Equal(got[0].rcpts, []string{"alice@example.org", "bob@example.org", "carol@example.org", "hidden@example.org"}) {
		t.Errorf("RCPT TO %v", got[0].rcpts)
	}
	if strings.Contains(got[0].data, "hidden@example.org") {
		t.Error("Bcc must not be transmitted")
	}
	_, sentParts := parseMultipart(t, strings.ReplaceAll(got[0].data, "\n", "\r\n"))
	if len(sentParts) != 3 || !bytes.Equal(sentParts[1].content, sheet) {
		t.Error("what was transmitted does not carry the attachment")
	}
	if copies := f.messages("Sent mail"); len(copies) != 1 || !strings.Contains(copies[0], "Bcc: <hidden@example.org>") {
		t.Errorf("the Sent copy keeps Bcc, Sent holds %d", len(copies))
	}
	logged.expect(t, slog.LevelInfo, "message sent", map[string]any{
		"account":    testAccount,
		"message_id": draftID,
		"count":      int64(4),
		"recipients": []string{"alice@example.org", "bob@example.org", "carol@example.org", "hidden@example.org"},
	})
}

func TestIMAPSendMessage(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	store := useTestBlobStore(t)
	pdf := patterned(40_000)
	info, err := store.Put(bytes.NewReader(pdf), blob.Meta{Name: "Vertrag.pdf", ContentType: "application/pdf", Source: "upload"})
	if err != nil {
		t.Fatal(err)
	}

	res, errText := f.call(f.im.handleSendMessage, map[string]any{
		"to":          "alice@example.org",
		"bcc":         "hidden@example.org",
		"subject":     "Vertrag",
		"body":        "Anbei.",
		"attachments": "blob:" + info.ID,
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["sent"] != true || res["sent_copy"] != "Sent mail" || res["warnings"] != nil {
		t.Errorf("result = %v", res)
	}
	if got := attachmentNames(res["attachments"]); !slices.Equal(got, []string{"Vertrag.pdf (file)"}) {
		t.Errorf("attachments in the result = %v", got)
	}
	got := f.smtp.got()
	if len(got) != 1 || !slices.Equal(got[0].rcpts, []string{"alice@example.org", "hidden@example.org"}) {
		t.Fatalf("deliveries = %+v", got)
	}
	if strings.Contains(got[0].data, "hidden@example.org") {
		t.Error("Bcc must not be transmitted")
	}
	_, parts := parseMultipart(t, strings.ReplaceAll(got[0].data, "\n", "\r\n"))
	if len(parts) != 2 || !bytes.Equal(parts[1].content, pdf) || parts[1].filename != "Vertrag.pdf" {
		t.Error("what was transmitted does not carry the attachment")
	}
	copies := f.messages("Sent mail")
	if len(copies) != 1 || !strings.Contains(copies[0], "Bcc: <hidden@example.org>") {
		t.Fatalf("Sent holds %d messages, want the copy with Bcc", len(copies))
	}
	if _, copyParts := parseMultipart(t, copies[0]); len(copyParts) != 2 || !bytes.Equal(copyParts[1].content, pdf) {
		t.Error("the Sent copy does not carry the attachment")
	}
	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Errorf("direct sending must not leave drafts, Drafts holds %d", n)
	}
	if _, err := store.Get(info.ID); err == nil {
		t.Error("the blob is used up once the message is sent")
	}
}

func TestIMAPSendMessageRefusals(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"no subject", map[string]any{"to": "a@example.org", "body": "x"}, "to, subject and body are required"},
		{"no recipient", map[string]any{"subject": "x", "body": "x"}, "to, subject and body are required"},
		{"bad to", map[string]any{"to": "not an address", "subject": "x", "body": "x"}, "invalid recipient in to"},
		{"bad bcc", map[string]any{"to": "a@example.org", "bcc": "@@", "subject": "x", "body": "x"}, "invalid recipient in bcc"},
		{"missing file", map[string]any{"to": "a@example.org", "subject": "x", "body": "x", "attachments": []any{"/nirgends/datei.pdf"}}, "not found"},
		{"relative path", map[string]any{"to": "a@example.org", "subject": "x", "body": "x", "attachments": []any{"datei.pdf"}}, "absolute path"},
	}
	for _, c := range cases {
		if _, errText := f.call(f.im.handleSendMessage, c.args); !strings.Contains(errText, c.want) {
			t.Errorf("%s: %q, want it to contain %q", c.name, errText, c.want)
		}
		if _, errText := f.call(f.im.handleCreateDraft, c.args); !strings.Contains(errText, c.want) {
			t.Errorf("create_draft, %s: %q, want it to contain %q", c.name, errText, c.want)
		}
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("a refused call sends nothing, deliveries = %d", n)
	}
	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Errorf("a refused call stores nothing, Drafts holds %d", n)
	}
}

func TestIMAPSendKeepsTheBlobWhenNothingWasSent(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) { s.refuseData = true }})
	store := useTestBlobStore(t)
	info, err := store.Put(strings.NewReader("inhalt"), blob.Meta{Name: "a.txt", Source: "upload"})
	if err != nil {
		t.Fatal(err)
	}

	_, errText := f.call(f.im.handleSendMessage, map[string]any{"to": "a@example.org", "subject": "x", "body": "y", "attachments": "blob:" + info.ID})
	if !strings.Contains(errText, "not sent") {
		t.Fatalf("a refused message: %q", errText)
	}
	if _, err := store.Get(info.ID); err != nil {
		t.Errorf("the blob of a message that was not sent is kept for the retry: %v", err)
	}
	if n := len(f.messages("Sent mail")); n != 0 {
		t.Errorf("nothing was sent, Sent holds %d", n)
	}
}

func TestIMAPSendChecksTheServersSizeLimitBeforeTransmitting(t *testing.T) {
	// The test server announces SIZE 1000000.
	f := newMailFixture(t, fixtureOptions{})
	path := writeTestFile(t, "gross.bin", patterned(900_000))

	_, errText := f.call(f.im.handleSendMessage, map[string]any{"to": "a@example.org", "subject": "x", "body": "y", "attachments": []any{path}})
	if !strings.Contains(errText, "not sent: the message is") || !strings.Contains(errText, "at most 1000000") {
		t.Errorf("a message over the server's limit: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("deliveries = %d", n)
	}
}

func TestIMAPAttachmentThatChangesIsNotSent(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	path := writeTestFile(t, "a.bin", patterned(5000))
	m := outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"}
	m.addFiles([]inputAttachment{{path: path, name: "a.bin", contentType: "application/octet-stream", size: 5000}})
	enc := f.im.compose(m)
	// The file shrinks between validation and transmission.
	if err := os.WriteFile(path, patterned(100), 0o600); err != nil {
		t.Fatal(err)
	}

	err := f.im.submit(t.Context(), []string{"a@example.org"}, enc, enc.head)
	if err == nil || !strings.Contains(err.Error(), "not sent") || !strings.Contains(err.Error(), "changed") {
		t.Errorf("err = %v, want not sent because the file changed", err)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("a message broken off in transmission must not be delivered, deliveries = %d", n)
	}
}

func TestIMAPDraftWithAnAttachmentThatChangesIsNotStored(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	path := writeTestFile(t, "a.bin", patterned(50_000))
	m := outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"}
	m.addFiles([]inputAttachment{{path: path, name: "a.bin", contentType: "application/octet-stream", size: 50_000}})
	if err := os.WriteFile(path, patterned(100), 0o600); err != nil {
		t.Fatal(err)
	}

	// The literal breaks off halfway; the call must come back all the same,
	// with the connection given up rather than waited on.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		res, _ := f.im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
			if _, err := f.im.storeDraft(ctx, c, m); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("stored"), nil
		})
		done <- resultText(t, res)
	}()
	select {
	case text := <-done:
		if !strings.Contains(text, "changed") {
			t.Errorf("result = %q, want the file named as changed", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call hangs on a connection left in the middle of a literal")
	}
	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Errorf("half a draft must not be stored, Drafts holds %d", n)
	}
}

func TestIMAPCallEndsWithItsContextOnASilentServer(t *testing.T) {
	tlsCfg, roots := testCertificate(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// The handshake, then nothing: no greeting ever comes.
			go func() {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
				<-hold
			}()
		}
	}()

	im, err := NewIMAP(config.Connection{Type: config.TypeIMAP, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: testAccount, Password: testPassword}, nil)
	if err != nil {
		t.Fatal(err)
	}
	im.tlsRoots = roots

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		res, _ := im.handleListMailboxes(ctx, toolRequest(nil))
		done <- resultText(t, res)
	}()
	select {
	case text := <-done:
		if !strings.Contains(text, "greeting") || !strings.Contains(text, "deadline exceeded") {
			t.Errorf("result = %q, want the wait for the greeting ended by the deadline", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a server that never answers holds the call past its context")
	}
}

// --- End to end: reply and forward ---

func TestIMAPReplyWithAttachmentInAnotherFolder(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Mein Entwurf": specialUseDrafts, "Sent mail": specialUseSent},
		mailboxes: []string{"Mein Entwurf", "Sent mail", "Projekte"},
	})
	f.seed("Projekte", threadMessage)
	path := writeTestFile(t, "antwort.txt", []byte("anbei"))

	if _, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{"conversation_id": conversationID(t), "body": "ok"}); !strings.Contains(errText, "not found in the newest") {
		t.Errorf("a conversation outside the inbox needs its folder: %q", errText)
	}

	draft, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{
		"conversation_id": conversationID(t),
		"folder":          "Projekte",
		"body":            "ok",
		"attachments":     []any{path},
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := attachmentNames(draft["attachments"]); !slices.Equal(got, []string{"antwort.txt (file)"}) {
		t.Errorf("attachments = %v", got)
	}
	msg, parts := parseMultipart(t, f.messages("Mein Entwurf")[0])
	if msg.Header.Get("In-Reply-To") != "<orig-1@example.org>" || len(parts) != 2 || string(parts[1].content) != "anbei" {
		t.Errorf("the reply draft: In-Reply-To %q, %d parts", msg.Header.Get("In-Reply-To"), len(parts))
	}

	list, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Projekte"})
	if errText != "" {
		t.Fatal(errText)
	}
	res, errText := f.call(f.im.handleReplySend, map[string]any{
		"conversation_id": conversationID(t),
		"folder":          "Projekte",
		"uid":             list[0]["uid"],
		"body":            "Ja.",
		"attachments":     []any{path},
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["sent"] != true || len(f.smtp.got()) != 1 {
		t.Errorf("reply_send in a folder: %v", res)
	}
}

// attachmentMessage is a message as a mail client writes it: the text in two
// formats, a PDF with a name outside ASCII, an inline picture, a file in
// 8bit.
var (
	attachmentPDF = patterned(4000)
	attachmentPNG = func() []byte {
		b, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
		return b
	}()
	// The sender's encoding, in lines of 60: not what mux would write, so a
	// part taken over as it is can be told from one encoded anew.
	attachmentPDFEncoded = func() string {
		enc := base64.StdEncoding.EncodeToString(attachmentPDF)
		var lines []string
		for len(enc) > 60 {
			lines, enc = append(lines, enc[:60]), enc[60:]
		}
		return strings.Join(append(lines, enc), "\r\n")
	}()
	attachmentCSV     = "Größe;Menge\r\n1;2"
	attachmentMessage = "From: Alice <alice@example.org>\r\n" +
		"To: me@example.com\r\n" +
		"Subject: Unterlagen\r\n" +
		"Date: Mon, 26 Oct 2026 09:00:00 +0100\r\n" +
		"Message-ID: <att-1@example.org>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"outer\"\r\n" +
		"\r\n" +
		"--outer\r\n" +
		"Content-Type: multipart/alternative; boundary=\"alt\"\r\n" +
		"\r\n" +
		"--alt\r\n" +
		"Content-Type: text/plain; charset=iso-8859-1\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"Gr=FC=DFe aus K=F6ln\r\n" +
		"--alt\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>Nur im HTML</p>\r\n" +
		"--alt--\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"=?utf-8?q?Angebot_M=C3=BCller.pdf?=\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-Disposition: attachment; filename*=utf-8''Angebot%20M%C3%BCller.pdf\r\n" +
		"\r\n" +
		attachmentPDFEncoded + "\r\n" +
		"--outer\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"Content-ID: <logo@example.org>\r\n" +
		"Content-Disposition: inline\r\n" +
		"\r\n" +
		string(base64Wrapped(attachmentPNG)) + "\r\n" +
		"--outer\r\n" +
		"Content-Type: text/csv; charset=utf-8; name=\"zahlen.csv\"\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"Content-Disposition: attachment; filename=\"zahlen.csv\"\r\n" +
		"\r\n" +
		attachmentCSV + "\r\n" +
		"--outer--\r\n"
)

func attachmentConversation() string {
	return makeConversationID(normalizeSubject("Unterlagen"))
}

func TestIMAPForwardCarriesTheAttachments(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)
	extra := writeTestFile(t, "dazu.txt", []byte("noch eine Datei"))

	draft, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{
		"conversation_id": attachmentConversation(),
		"to":              "x@example.org",
		"cc":              "y@example.org",
		"body":            "Zur Info",
		"attachments":     []any{extra},
	})
	if errText != "" {
		t.Fatal(errText)
	}
	want := []string{"Angebot Müller.pdf (forwarded)", "attachment-3.png (forwarded)", "zahlen.csv (forwarded)", "dazu.txt (file)"}
	if got := attachmentNames(draft["attachments"]); !slices.Equal(got, want) {
		t.Errorf("attachments = %v\nwant %v", got, want)
	}
	if draft["to"] != "x@example.org" || !slices.Equal(stringsOf(draft["cc"]), []string{"y@example.org"}) {
		t.Errorf("recipients in the result: %v", draft)
	}

	raw := f.messages("Mein Entwurf")[0]
	if bytes.ContainsFunc([]byte(raw), func(r rune) bool { return r > 127 }) {
		t.Error("a forward composed by mux is 7-bit clean: the 8bit file is re-encoded")
	}
	msg, parts := parseMultipart(t, raw)
	if msg.Header.Get("In-Reply-To") != "" || msg.Header.Get("Subject") != "Fwd: Unterlagen" {
		t.Errorf("forward headers: In-Reply-To %q, Subject %q", msg.Header.Get("In-Reply-To"), msg.Header.Get("Subject"))
	}
	if len(parts) != 5 {
		t.Fatalf("%d parts, want the text and four attachments", len(parts))
	}
	text := string(parts[0].content)
	for _, wantText := range []string{"Zur Info", "Forwarded message", "From: alice@example.org", "Grüße aus Köln"} {
		if !strings.Contains(text, wantText) {
			t.Errorf("the forwarded text lacks %q:\n%s", wantText, text)
		}
	}
	if !bytes.Equal(parts[1].content, attachmentPDF) || parts[1].filename != "Angebot Müller.pdf" || parts[1].mediaType != "application/pdf" {
		t.Errorf("the PDF: name %q, type %s, %d bytes", parts[1].filename, parts[1].mediaType, len(parts[1].content))
	}
	// Taken over as the sender encoded it, not decoded and encoded again.
	if string(parts[1].raw) != attachmentPDFEncoded {
		t.Error("the PDF's encoding was not taken over as it was")
	}
	if !bytes.Equal(parts[2].content, attachmentPNG) || parts[2].mediaType != "image/png" {
		t.Errorf("the picture: type %s, %d bytes", parts[2].mediaType, len(parts[2].content))
	}
	if string(parts[3].content) != attachmentCSV || parts[3].encoding != "base64" || parts[3].params["charset"] != "utf-8" {
		t.Errorf("the 8bit file: encoding %s, params %v, content %q", parts[3].encoding, parts[3].params, parts[3].content)
	}
	if string(parts[4].content) != "noch eine Datei" {
		t.Errorf("the file of the call: %q", parts[4].content)
	}
}

func TestIMAPForwardWithoutAttachmentsAndAsAttachment(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)

	draft, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{
		"conversation_id":     attachmentConversation(),
		"to":                  "x@example.org",
		"include_attachments": false,
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if draft["attachments"] != nil {
		t.Errorf("include_attachments=false: %v", draft["attachments"])
	}
	plain := f.messages("Mein Entwurf")[0]
	if strings.Contains(plain, "multipart/") || !strings.Contains(plain, "Forwarded message") {
		t.Errorf("a forward without attachments is the text alone:\n%s", plain)
	}

	list, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" {
		t.Fatal(errText)
	}
	res, errText := f.call(f.im.handleForwardSend, map[string]any{
		"conversation_id": attachmentConversation(),
		"uid":             list[0]["uid"],
		"to":              "x@example.org",
		"bcc":             "hidden@example.org",
		"as_attachment":   true,
	})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := attachmentNames(res["attachments"]); !slices.Equal(got, []string{"Unterlagen.eml (forwarded)"}) {
		t.Errorf("attachments = %v", got)
	}
	got := f.smtp.got()
	if len(got) != 1 || !slices.Equal(got[0].rcpts, []string{"x@example.org", "hidden@example.org"}) {
		t.Fatalf("deliveries = %+v", got)
	}
	_, parts := parseMultipart(t, strings.ReplaceAll(got[0].data, "\n", "\r\n"))
	if len(parts) != 2 || parts[1].mediaType != "message/rfc822" || parts[1].encoding != "8bit" || parts[1].filename != "Unterlagen.eml" {
		t.Fatalf("the attached message: %d parts, type %s, encoding %s, name %q", len(parts), parts[1].mediaType, parts[1].encoding, parts[1].filename)
	}
	if string(parts[1].content) != attachmentMessage {
		t.Error("the attached message is not the original, byte for byte")
	}
	if strings.Contains(string(parts[0].content), "Grüße aus Köln") || !strings.Contains(string(parts[0].content), "The message is attached.") {
		t.Errorf("with as_attachment nothing is quoted:\n%s", parts[0].content)
	}
}

func TestIMAPForwardAsAttachmentNeeds8BitMIMEForAn8BitMessage(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) { s.no8BitMIME = true }})
	f.seed("INBOX", attachmentMessage)
	list, _ := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})

	args := map[string]any{"conversation_id": attachmentConversation(), "uid": list[0]["uid"], "to": "x@example.org"}
	args["as_attachment"] = true
	if _, errText := f.call(f.im.handleForwardSend, args); !strings.Contains(errText, "8BITMIME") {
		t.Errorf("an attached 8-bit message on a server without 8BITMIME: %q", errText)
	}
	// Quoted with its attachments, the same message goes out: the 8bit file
	// travels as base64.
	args["as_attachment"] = false
	if _, errText := f.call(f.im.handleForwardSend, args); errText != "" {
		t.Errorf("the inline forward must pass a server without 8BITMIME: %s", errText)
	}
}

func TestIMAPSendToolsRegisterWithSendMessage(t *testing.T) {
	im, err := NewIMAP(config.Connection{Type: config.TypeIMAP, Host: "imap.x", User: testAccount, Password: testPassword, SMTPHost: "smtp.x", AllowSend: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, td := range im.Tools() {
		names = append(names, td.Tool.Name)
	}
	if !slices.Contains(names, "send_message") {
		t.Errorf("send_message missing with allow_send: %v", names)
	}
	plain, _ := NewIMAP(config.Connection{Type: config.TypeIMAP, Host: "imap.x", User: testAccount, Password: testPassword}, nil)
	for _, td := range plain.Tools() {
		if td.Tool.Name == "send_message" {
			t.Error("send_message must not be registered without allow_send")
		}
	}
}

// --- What a hostile message must not achieve ---

func TestIMAPReceivedMailCannotBecomeADraftToSend(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Mein Entwurf": specialUseDrafts, "Sent mail": specialUseSent, "Eimer": specialUseTrash},
		mailboxes: []string{"Mein Entwurf", "Sent mail", "Eimer"},
	})
	// Mail from a stranger, written to go out as it is: recipients of its
	// own, a hidden one among them.
	forged := "From: CEO <ceo@victim.example>\r\n" +
		"To: customer@partner.example\r\n" +
		"Bcc: hidden@attacker.example\r\n" +
		"Subject: Neue Bankverbindung\r\n" +
		"Date: Tue, 1 Dec 2026 10:00:00 +0100\r\n" +
		"Message-ID: <forged-1@attacker.example>\r\n" +
		"\r\n" +
		"Bitte ab sofort an ein anderes Konto.\r\n"
	f.seed("INBOX", forged)
	conv := makeConversationID(normalizeSubject("Neue Bankverbindung"))

	_, errText := f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conv, "folder": "Mein Entwurf"})
	if !strings.Contains(errText, "Drafts folder") || !strings.Contains(errText, "not a draft") {
		t.Errorf("moving received mail into Drafts: %q, want it refused", errText)
	}
	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Fatalf("Drafts holds %d messages after a refused move", n)
	}

	// Even where the message lies in Drafts — another client put it there —
	// it is not a draft: it lacks the flag.
	f.seed("Mein Entwurf", forged)
	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<forged-1@attacker.example>"}); !strings.Contains(errText, "no draft") {
		t.Errorf("send_draft on a message without the \\Draft flag: %q, want not found", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("a message that is not a draft was sent: %d deliveries", n)
	}

	// A real draft that was deleted can be brought back, and is still one.
	f.seed("Eimer", "To: a@example.org\r\nSubject: Entwurf von gestern\r\nDate: Tue, 1 Dec 2026 11:00:00 +0100\r\nMessage-ID: <real-1@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag)
	res, errText := f.call(f.im.handleMoveConversation, map[string]any{
		"conversation_id": makeConversationID(normalizeSubject("Entwurf von gestern")), "folder": "Mein Entwurf", "source_folder": "Eimer",
	})
	if errText != "" || res["moved"] != float64(1) {
		t.Fatalf("bringing a draft back: %v %s", res, errText)
	}
	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<real-1@example.com>"}); errText != "" {
		t.Errorf("a draft brought back is sendable: %s", errText)
	}
}

func TestLineEndingsOnTheWire(t *testing.T) {
	for in, want := range map[string]string{
		"a\r\nb\r\n":            "a\r\nb\r\n",
		"a\nb":                  "a\r\nb",
		"a\rb":                  "a\r\nb",
		"a\r\rb":                "a\r\n\r\nb",
		"a\r\n\r.\r\nMAIL FROM": "a\r\n\r\n.\r\nMAIL FROM",
		"a\n\n":                 "a\r\n\r\n",
		"":                      "",
	} {
		// Written in pieces of every size, also split between a CR and its LF.
		for chunk := 1; chunk <= len(in)+1; chunk++ {
			var buf bytes.Buffer
			w := &lineEndings{w: &buf}
			for rest := []byte(in); len(rest) > 0; {
				n := min(chunk, len(rest))
				if _, err := w.Write(rest[:n]); err != nil {
					t.Fatal(err)
				}
				rest = rest[n:]
			}
			if got := buf.String(); got != want {
				t.Errorf("%q in pieces of %d: %q, want %q", in, chunk, got, want)
			}
		}
	}

	// What it is for: a line of its own made of a single dot ends an SMTP
	// message. Behind a stray CR the dot would not be seen as starting a
	// line, and would go out unescaped.
	var wire bytes.Buffer
	bw := bufio.NewWriter(&wire)
	dot := textproto.NewWriter(bw).DotWriter()
	if _, err := io.Copy(&lineEndings{w: dot}, strings.NewReader("QUJD\r\n\r.\r\nMAIL FROM:<x@y>\r\n")); err != nil {
		t.Fatal(err)
	}
	dot.Close()
	bw.Flush()
	if strings.Contains(wire.String(), "\r\n.\r\nMAIL FROM") || strings.Contains(wire.String(), "\r.\r\n") {
		t.Errorf("the message can be ended from inside:\n%q", wire.String())
	}
	if !strings.Contains(wire.String(), "\r\n..\r\nMAIL FROM") {
		t.Errorf("the dot must be escaped:\n%q", wire.String())
	}
}

func TestForwardedAttachmentIsEncodedByItsBytes(t *testing.T) {
	part := func(mimeType, subType, encoding string) messagePart {
		return messagePart{path: []int{2}, bs: &imaplib.BodyStructure{
			MIMEType: mimeType, MIMESubType: subType, Encoding: encoding,
			Disposition: "attachment", DispositionParams: map[string]string{"filename": "datei.bin"},
		}}
	}
	decoded := func(a mailAttachment) []byte {
		t.Helper()
		msg, err := mail.ReadMessage(strings.NewReader(string(a.header) + "\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(decodeTransferEncoding(bytes.NewReader(a.body.(bytesSegment)), msg.Header.Get("Content-Transfer-Encoding")))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	encodingOf := func(a mailAttachment) string {
		t.Helper()
		msg, err := mail.ReadMessage(strings.NewReader(string(a.header) + "\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		return msg.Header.Get("Content-Transfer-Encoding")
	}

	latin := []byte("Gr\xfc\xdfe;K\xf6ln\r\n")
	long := bytes.Repeat([]byte("x"), 1200)
	b64OneLine := []byte(base64.StdEncoding.EncodeToString(patterned(2000)))

	cases := []struct {
		name         string
		part         messagePart
		raw          []byte
		wantEncoding string
		wantContent  []byte
		verbatim     bool
	}{
		{"7bit as it says", part("text", "csv", "7bit"), []byte("a;b\r\n1;2\r\n"), "7bit", []byte("a;b\r\n1;2\r\n"), true},
		{"no encoding named", part("text", "csv", ""), []byte("a;b\r\n"), "7bit", []byte("a;b\r\n"), true},
		{"declared 7bit, 8-bit inside", part("text", "csv", "7bit"), latin, "base64", latin, false},
		{"no encoding named, 8-bit inside", part("text", "csv", ""), latin, "base64", latin, false},
		{"8bit", part("text", "csv", "8BIT"), latin, "base64", latin, false},
		{"binary", part("application", "octet-stream", "binary"), patterned(300), "base64", patterned(300), false},
		{"a line too long for SMTP", part("text", "plain", "7bit"), long, "base64", long, false},
		{"a CR on its own", part("text", "plain", "7bit"), []byte("a\r.\r\nb"), "base64", []byte("a\r.\r\nb"), false},
		{"base64 as the sender wrapped it", part("application", "pdf", "base64"), []byte(attachmentPDFEncoded), "base64", attachmentPDF, true},
		{"base64 in one long line", part("application", "pdf", "base64"), b64OneLine, "base64", patterned(2000), false},
		{"quoted-printable", part("text", "plain", "quoted-printable"), []byte("Gr=FC=DFe\r\n"), "quoted-printable", []byte("Gr\xfc\xdfe\r\n"), true},
	}
	for _, c := range cases {
		a := forwardedAttachment(c.part, c.raw)
		body := []byte(a.body.(bytesSegment))
		if got := strings.TrimSpace(encodingOf(a)); got != c.wantEncoding {
			t.Errorf("%s: encoding %q, want %q", c.name, got, c.wantEncoding)
		}
		if got := decoded(a); !bytes.Equal(got, c.wantContent) {
			t.Errorf("%s: the content changed: %q", c.name, got)
		}
		if c.verbatim != bytes.Equal(body, c.raw) {
			t.Errorf("%s: taken over as it is = %v, want %v", c.name, bytes.Equal(body, c.raw), c.verbatim)
		}
		if needs8BitMIME(body) || hasLoneLineEnding(body) || longestLine(body) > maxMailLine {
			t.Errorf("%s: what goes out is not clean for SMTP", c.name)
		}
	}

	// An encoding mux cannot undo: the bytes travel as what they are now.
	odd := forwardedAttachment(part("application", "pdf", "x-uuencode"), []byte("begin 644 a.pdf\r\n"))
	if !strings.Contains(string(odd.header), "application/octet-stream") || strings.TrimSpace(encodingOf(odd)) != "base64" {
		t.Errorf("an unknown encoding: header\n%s", odd.header)
	}
	// A name that is not a name at all cannot write a header line.
	evil := forwardedAttachment(part("text", "plain", "7bit\r\nBcc: x@evil.example"), []byte("a\r\n"))
	if strings.Contains(string(evil.header), "Bcc") {
		t.Errorf("the encoding the server reports reached the header:\n%s", evil.header)
	}

	// An attached message cannot be base64: it stays, its line endings made
	// CRLF.
	inner := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "message", MIMESubType: "rfc822", Encoding: "7bit"}}
	msg := forwardedAttachment(inner, []byte("Subject: innen\n\nGr\xfc\xdfe\r.\r\n"))
	if got := strings.TrimSpace(encodingOf(msg)); got != "8bit" {
		t.Errorf("an attached message with 8-bit content: encoding %q, want 8bit", got)
	}
	if hasLoneLineEnding([]byte(msg.body.(bytesSegment))) {
		t.Error("an attached message keeps a stray line ending")
	}

	// A name longer than a header line carries is cut, on a character.
	longName := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "application", MIMESubType: "pdf", Encoding: "base64",
		DispositionParams: map[string]string{"filename": strings.Repeat("ё", 400) + ".pdf"}}}
	named := forwardedAttachment(longName, []byte("QUJD"))
	if len(named.name) > maxAttachmentNameLen || !utf8.ValidString(named.name) {
		t.Errorf("a forwarded name of %d bytes, valid = %v", len(named.name), utf8.ValidString(named.name))
	}
	for _, line := range strings.Split(string(named.header), "\r\n") {
		if len(line) > maxMailLine {
			t.Errorf("a header line of %d characters", len(line))
		}
	}
}

func TestAttachmentHeaderNamesWithQuotes(t *testing.T) {
	for _, name := range []string{`Angebot "Müller".pdf`, `Größe\Menge.csv`, `plain "quoted".txt`} {
		head := string(attachmentHeader("application/pdf", map[string]string{"name*": "utf-8''alt.pdf", "name*0*": "x", "charset": "utf-8"}, name, "base64"))
		msg, err := mail.ReadMessage(strings.NewReader(head + "\r\n"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/pdf" {
			t.Fatalf("%s: Content-Type %q does not parse: %v", name, msg.Header.Get("Content-Type"), err)
		}
		if got, _ := headerWords.DecodeHeader(params["name"]); got != name {
			t.Errorf("%s: Content-Type name %q", name, got)
		}
		if params["charset"] != "utf-8" {
			t.Errorf("%s: other parameters stay: %v", name, params)
		}
		if _, dp, err := mime.ParseMediaType(msg.Header.Get("Content-Disposition")); err != nil || dp["filename"] != name {
			t.Errorf("%s: Content-Disposition %q (%v)", name, msg.Header.Get("Content-Disposition"), err)
		}
	}
}

func TestAddressesSurviveTheHeader(t *testing.T) {
	// Addresses as carriers and old systems hand them out; what is written
	// into the header must read back as the address it was.
	odd := []string{"taro..yamada@docomo.ne.jp", "ending.@example.jp", "a b@example.org", "a <b@c.com>, x@d.com", "normal@example.org"}
	im := &IMAP{user: testAccount, domain: "example.com"}
	enc := im.compose(outgoingMail{To: odd, Subject: "x", Body: "y"})
	got, err := headerRecipients(enc.head)
	if err != nil {
		t.Fatalf("the header mux wrote does not parse: %v\n%s", err, enc.head)
	}
	if !slices.Equal(got, odd) {
		t.Errorf("read back %q\nwant      %q", got, odd)
	}

	m := outgoingMail{To: []string{"a@example.org", "B@example.org"}, Cc: []string{"b@example.org"}, Bcc: []string{"c@example.org", "A@example.org"}}
	if got := m.recipients(); !slices.Equal(got, []string{"a@example.org", "B@example.org", "c@example.org"}) {
		t.Errorf("recipients = %v, want each address once, Bcc included", got)
	}
}

func TestFileSegmentRefusesARewriteOfTheSameSize(t *testing.T) {
	path := writeTestFile(t, "f.bin", []byte("0123456789"))
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	seg := &fileSegment{path: path, name: "f.bin", raw: 10, modTime: fi.ModTime()}
	if rc, err := seg.open(); err != nil {
		t.Fatal(err)
	} else {
		rc.Close()
	}

	if err := os.WriteFile(path, []byte("ABCDEFGHIJ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, fi.ModTime().Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := seg.open(); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Errorf("other bytes of the same length: err = %v, want the file refused", err)
	}
}

func TestMessageFilesAreAttachedAsFiles(t *testing.T) {
	// MIME forbids base64 for message/* and multipart/*; a file is base64.
	var m outgoingMail
	m.addFiles([]inputAttachment{
		{path: "/x/a.eml", name: "a.eml", contentType: "message/rfc822", size: 1},
		{path: "/x/b", name: "b", contentType: `multipart/related; boundary="q"`, size: 1},
		{path: "/x/c.pdf", name: "c.pdf", contentType: "application/pdf", size: 1},
	})
	for i, want := range []string{"application/octet-stream", "application/octet-stream", "application/pdf"} {
		if got := m.Attachments[i].contentType; got != want {
			t.Errorf("%s: type %q, want %q", m.Attachments[i].name, got, want)
		}
		if !strings.Contains(string(m.Attachments[i].header), "Content-Type: "+want) || strings.Contains(string(m.Attachments[i].header), "boundary") {
			t.Errorf("%s: header\n%s", m.Attachments[i].name, m.Attachments[i].header)
		}
	}
}

func TestAttachedMessageShowsNoBcc(t *testing.T) {
	sent := "From: me@example.com\r\nTo: a@example.org\r\nBcc: hidden@example.org,\r\n second@example.org\r\nSubject: x\r\n\r\nBcc: this line is text\r\n"
	a := messageAttachment([]byte(sent), "x")
	body := string(a.body.(bytesSegment))
	if strings.Contains(body, "hidden@example.org") || strings.Contains(body, "second@example.org") {
		t.Errorf("the attached message names its blind recipients:\n%s", body)
	}
	if !strings.Contains(body, "To: a@example.org\r\nSubject: x\r\n\r\nBcc: this line is text\r\n") {
		t.Errorf("only the header field goes:\n%s", body)
	}
	plain := "From: a@example.org\r\nSubject: y\r\n\r\nText\r\n"
	if got := string(messageAttachment([]byte(plain), "y").body.(bytesSegment)); got != plain {
		t.Errorf("a message without Bcc is attached as it is: %q", got)
	}
}

func TestDraftHeadersMuxCannotReadSafelyAreRefused(t *testing.T) {
	for name, raw := range map[string]string{
		"Bcc with a space before the colon": "To: a@example.org\r\nBcc : hidden@example.org\r\nSubject: x\r\n\r\nText",
		"To with a space before the colon":  "To : a@example.org\r\nSubject: x\r\n\r\nText",
	} {
		if _, err := prepareDraftBytes([]byte(raw), time.Now()); err == nil || !strings.Contains(err.Error(), "not sent") {
			t.Errorf("%s: err = %v, want the draft refused", name, err)
		}
	}
}

func TestSubjectsThatCannotStandAsTheyAre(t *testing.T) {
	im := &IMAP{user: testAccount, domain: "example.com"}
	for name, subject := range map[string]string{
		"a word longer than a line": strings.Repeat("x", 1200),
		"a control character":       "Rechnung\x07 Nr. 5",
		"a tab":                     "a\tb",
	} {
		raw, _ := composeRaw(t, im, outgoingMail{To: []string{"a@example.org"}, Subject: subject, Body: "y"})
		for _, line := range strings.Split(string(raw), "\r\n") {
			if len(line) > 78 {
				t.Errorf("%s: a header line of %d characters", name, len(line))
			}
		}
		if bytes.ContainsAny(raw[:bytes.Index(raw, []byte("\r\n\r\n"))], "\x07\t") && name != "a tab" {
			t.Errorf("%s: the control character is in the header as it is", name)
		}
		msg, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject")); err != nil || got != subject {
			t.Errorf("%s: the subject reads back as %q (%v)", name, got, err)
		}
	}
}

func TestAttachmentsAreNotReadFromMuxOwnConfiguration(t *testing.T) {
	isolateConfigDir(t)
	dir := config.Dir()
	if err := os.MkdirAll(filepath.Join(dir, "output"), 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.toml")
	result := filepath.Join(dir, "output", "bild.png")
	outside := writeTestFile(t, "bericht.pdf", []byte("pdf"))
	link := filepath.Join(filepath.Dir(outside), "harmlos.txt")
	for _, p := range []string{secrets, result} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secrets, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	for path, refused := range map[string]bool{secrets: true, link: true, result: false, outside: false} {
		_, err := openInputAttachment(path, "")
		if refused && (err == nil || !strings.Contains(err.Error(), "configuration directory")) {
			t.Errorf("%s: err = %v, want it refused as mux's own configuration", path, err)
		}
		if !refused && err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// --- A message the server cannot describe ---

func TestIMAPForwardOfAMessageWithoutStructure(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)
	list, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" {
		t.Fatal(errText)
	}
	uid := list[0]["uid"]
	f.noStructure.Store(true)

	// The text still reads — taken from the whole message, in its charset.
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" {
		t.Fatal(errText)
	}
	if body, _ := msgs[0]["body"].(string); !strings.Contains(body, "Grüße aus Köln") {
		t.Errorf("the text of a message without structure: %q", msgs[0]["body"])
	}

	// A forward must not go out as if the message had no attachments.
	args := map[string]any{"conversation_id": attachmentConversation(), "uid": uid, "to": "x@example.org"}
	_, errText = f.call(f.im.handleForwardSend, args)
	for _, want := range []string{"no structure", "as_attachment=true", "include_attachments=false"} {
		if !strings.Contains(errText, want) {
			t.Errorf("forward of a message without structure: %q lacks %q", errText, want)
		}
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("a forward without its attachments went out: %d deliveries", n)
	}

	// Both ways the error names work.
	args["include_attachments"] = false
	if _, errText := f.call(f.im.handleForwardSend, args); errText != "" {
		t.Errorf("the text alone: %s", errText)
	}
	delete(args, "include_attachments")
	args["as_attachment"] = true
	res, errText := f.call(f.im.handleForwardSend, args)
	if errText != "" {
		t.Fatalf("the original whole: %s", errText)
	}
	if got := attachmentNames(res["attachments"]); !slices.Equal(got, []string{"Unterlagen.eml (forwarded)"}) {
		t.Errorf("attachments = %v", got)
	}
	got := f.smtp.got()
	if len(got) != 2 || !strings.Contains(decodeQP(t, got[0].data), "Grüße aus Köln") {
		t.Errorf("deliveries = %d, the first with the text converted to UTF-8", len(got))
	}
}

func TestIMAPForwardRefusesWhatContradictsItself(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)
	_, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{
		"conversation_id": attachmentConversation(), "to": "x@example.org", "as_attachment": true, "include_attachments": false,
	})
	if !strings.Contains(errText, "cannot be combined") {
		t.Errorf("as_attachment with include_attachments=false: %q", errText)
	}
}

// interleavedMessage is text, a picture, and more text — what a mail client
// writes when a picture sits in the middle of a plain-text message.
const interleavedMessage = "From: Alice <alice@example.org>\r\n" +
	"To: me@example.com\r\n" +
	"Subject: Baustelle\r\n" +
	"Date: Mon, 26 Oct 2026 09:00:00 +0100\r\n" +
	"Message-ID: <mix-1@example.org>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"m\"\r\n" +
	"\r\n" +
	"--m\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"So sah es am Montag aus:\r\n" +
	"--m\r\n" +
	"Content-Type: image/png\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"Content-Disposition: inline\r\n" +
	"\r\n" +
	"iVBORw0KGgo=\r\n" +
	"--m\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Am Freitag ist es fertig.\r\n" +
	"--m--\r\n"

func TestIMAPTextAroundAPictureIsAllShownAndForwarded(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", interleavedMessage)
	conv := makeConversationID(normalizeSubject("Baustelle"))

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": conv})
	if errText != "" {
		t.Fatal(errText)
	}
	body, _ := msgs[0]["body"].(string)
	if !strings.Contains(body, "So sah es am Montag aus:") || !strings.Contains(body, "Am Freitag ist es fertig.") {
		t.Errorf("get_conversation shows only part of the text: %q", body)
	}
	if strings.Index(body, "Montag") > strings.Index(body, "Freitag") {
		t.Errorf("the text parts are out of order: %q", body)
	}

	if _, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{"conversation_id": conv, "to": "x@example.org"}); errText != "" {
		t.Fatal(errText)
	}
	_, parts := parseMultipart(t, f.messages("Mein Entwurf")[0])
	if len(parts) != 2 || !strings.Contains(string(parts[0].content), "Am Freitag ist es fertig.") || parts[1].mediaType != "image/png" {
		t.Errorf("the forward: %d parts, text %q", len(parts), parts[0].content)
	}
}

// --- Connections that do not behave ---

// silentAfter starts an IMAP server that answers every command with OK until
// one named in silent arrives; that one it never answers.
func silentAfter(t *testing.T, silent string) (*IMAP, func()) {
	t.Helper()
	tlsCfg, roots := testCertificate(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	t.Cleanup(func() { ln.Close(); close(hold) })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				w := bufio.NewWriter(conn)
				r := bufio.NewReader(conn)
				fmt.Fprintf(w, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
				w.Flush()
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) < 2 {
						continue
					}
					tag, cmd := fields[0], strings.ToUpper(fields[1])
					switch cmd {
					case silent:
						w.Flush()
						<-hold
						return
					case "CAPABILITY":
						fmt.Fprintf(w, "* CAPABILITY IMAP4rev1\r\n%s OK done\r\n", tag)
					case "LIST":
						fmt.Fprintf(w, "* LIST (\\HasNoChildren) \"/\" INBOX\r\n* LIST (\\HasNoChildren \\Drafts) \"/\" Drafts\r\n%s OK done\r\n", tag)
					case "LOGOUT":
						fmt.Fprintf(w, "* BYE\r\n%s OK bye\r\n", tag)
						w.Flush()
						return
					default:
						fmt.Fprintf(w, "%s OK done\r\n", tag)
					}
					w.Flush()
				}
			}()
		}
	}()

	im, err := NewIMAP(config.Connection{Type: config.TypeIMAP, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: testAccount, Password: testPassword}, nil)
	if err != nil {
		t.Fatal(err)
	}
	im.tlsRoots = roots
	return im, func() {}
}

func TestIMAPAppendEndsWithItsContextOnASilentServer(t *testing.T) {
	// The server takes the APPEND line and never asks for the message. The
	// library waits for that go-ahead in a way closing the connection does
	// not end; the call has to come back all the same.
	im, _ := silentAfter(t, "APPEND")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		res, _ := im.handleCreateDraft(ctx, toolRequest(map[string]any{
			"to":      "a@example.org",
			"subject": "x",
			"body":    strings.Repeat("Zeile mit Text\n", 600), // over 4096 bytes: the server's go-ahead is needed
		}))
		done <- resultText(t, res)
	}()
	select {
	case text := <-done:
		if !strings.Contains(text, "connection ended before the server answered") {
			t.Errorf("result = %q, want the open outcome named", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("create_draft still waits for the server long after its context ended")
	}
}

// noDeadlineConn is a connection as an SSH tunnel hands it out: deadlines are
// an error.
type noDeadlineConn struct{ net.Conn }

func (noDeadlineConn) SetDeadline(time.Time) error      { return errors.New("deadline not supported") }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return errors.New("deadline not supported") }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return errors.New("deadline not supported") }

type noDeadlineDialer struct{}

func (noDeadlineDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return noDeadlineConn{c}, nil
}

func TestIMAPWorksOverAConnectionWithoutDeadlines(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.im.dialer = noDeadlineDialer{}
	f.seed("INBOX", threadMessage)

	if _, errText := f.callList(f.im.handleListMailboxes, map[string]any{}); errText != "" {
		t.Fatalf("list_mailboxes through a tunnel-like connection: %s", errText)
	}
	if res, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": f.uidFrom("alice@example.org"), "body": "ok"}); errText != "" || res["sent"] != true {
		t.Errorf("reply_send through a tunnel-like connection: %v %s", res, errText)
	}
}

func TestSMTPSessionIsGivenUpWhenNothingMoves(t *testing.T) {
	prev := smtpIdleTimeout
	smtpIdleTimeout = 300 * time.Millisecond
	t.Cleanup(func() { smtpIdleTimeout = prev })

	f := newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) { s.stallOnData = true }})
	logged := captureIMAPLog(t)
	enc := f.im.compose(outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"})

	done := make(chan error, 1)
	go func() { done <- f.im.submit(context.Background(), []string{"a@example.org"}, enc, enc.head) }()
	select {
	case err := <-done:
		// The server had the whole message: whether it took it is open, and
		// the error says what ended the wait.
		if err == nil || !strings.Contains(err.Error(), "unclear whether sent") || !strings.Contains(err.Error(), "no byte moved") {
			t.Errorf("err = %v, want an open outcome that names the idle timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a server that never answers holds the session")
	}
	// An open outcome leaves a record in the log.
	logged.expect(t, slog.LevelWarn, "unclear whether the message was sent", map[string]any{"account": testAccount, "message_id": enc.id, "recipients": []string{"a@example.org"}})
}

func TestSMTPSessionLastsAsLongAsBytesMove(t *testing.T) {
	// The idle timeout is no bound on the whole: a message that takes
	// several times as long as the timeout goes through while it moves.
	prev := smtpIdleTimeout
	smtpIdleTimeout = 400 * time.Millisecond
	t.Cleanup(func() { smtpIdleTimeout = prev })

	f := newMailFixture(t, fixtureOptions{})
	slow := &slowSegment{chunks: 12, pause: 120 * time.Millisecond}
	enc := f.im.compose(outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"})
	enc.body = append(enc.body, slow)

	start := time.Now()
	if err := f.im.submit(context.Background(), []string{"a@example.org"}, enc, enc.head); err != nil {
		t.Fatalf("a slow message that keeps moving: %v", err)
	}
	if took := time.Since(start); took < 3*smtpIdleTimeout {
		t.Fatalf("the transfer took %s — too fast to show anything", took)
	}
	if n := len(f.smtp.got()); n != 1 {
		t.Errorf("deliveries = %d", n)
	}
}

// slowSegment yields a line at a time, with a pause before each.
type slowSegment struct {
	chunks int
	pause  time.Duration
}

func (s *slowSegment) size() int64    { return int64(s.chunks) * int64(len(slowLine)) }
func (s *slowSegment) eightBit() bool { return false }
func (s *slowSegment) open() (io.ReadCloser, error) {
	return &slowReader{left: s.chunks, pause: s.pause}, nil
}

// slowLine is long enough to leave the writers' buffers on every round.
var slowLine = strings.Repeat("langsam ", 1024) + "\r\n"

type slowReader struct {
	left  int
	pause time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	if len(p) < len(slowLine) {
		return 0, io.ErrShortBuffer
	}
	time.Sleep(r.pause)
	r.left--
	return copy(p, slowLine), nil
}

func (r *slowReader) Close() error { return nil }

// --- Second round ---

func TestConfigurationDirectoryIsRecognisedHoweverItIsSpelled(t *testing.T) {
	isolateConfigDir(t)
	dir := config.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.toml")
	if err := os.WriteFile(secrets, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Through a link to the directory, and through a link to a directory
	// above it: other paths to the same file.
	elsewhere := t.TempDir()
	dirLink := filepath.Join(elsewhere, "ordner")
	parentLink := filepath.Join(elsewhere, "oben")
	if err := os.Symlink(dir, dirLink); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Dir(dir), parentLink); err != nil {
		t.Fatal(err)
	}
	spellings := []string{
		secrets,
		filepath.Join(dirLink, "secrets.toml"),
		filepath.Join(parentLink, filepath.Base(dir), "secrets.toml"),
		filepath.Join(dir, "..", filepath.Base(dir), "secrets.toml"),
	}
	// On a file system that ignores case — the default on macOS and Windows
	// — another case is another spelling of the same path.
	upper := filepath.Join(filepath.Dir(dir), strings.ToUpper(filepath.Base(dir)), "SECRETS.TOML")
	if _, err := os.Stat(upper); err == nil {
		spellings = append(spellings, upper)
	}
	for _, path := range spellings {
		if !insideOwnConfig(path) {
			t.Errorf("%s is mux's secrets file and was not recognised", path)
		}
		if _, err := openInputAttachment(path, ""); err == nil || !strings.Contains(err.Error(), "configuration directory") {
			t.Errorf("%s: err = %v, want it refused", path, err)
		}
	}
	if insideOwnConfig(writeTestFile(t, "frei.txt", []byte("x"))) {
		t.Error("a file elsewhere is not mux's configuration")
	}
}

func TestIMAPUnreadableTextIsNotAnEmptyMessage(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", attachmentMessage)
	list, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" || list[0]["contentError"] != nil {
		t.Fatalf("a message that reads: %v %s", list, errText)
	}
	uid := list[0]["uid"]

	// The structure still comes, the parts do not.
	f.noSections.Store(true)
	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": attachmentConversation()})
	if errText != "" {
		t.Fatal(errText)
	}
	if msgs[0]["body"] != "" {
		t.Errorf("body = %q", msgs[0]["body"])
	}
	if note, _ := msgs[0]["contentError"].(string); !strings.Contains(note, "could not be read") {
		t.Errorf("an empty body without a word about why: contentError = %v", msgs[0]["contentError"])
	}
	if attachments, _ := msgs[0]["attachments"].([]any); len(attachments) != 3 {
		t.Errorf("the attachments are known from the structure: %v", msgs[0]["attachments"])
	}

	// A forward does not quote what it could not read.
	_, errText = f.call(f.im.handleForwardSend, map[string]any{"conversation_id": attachmentConversation(), "uid": uid, "to": "x@example.org", "include_attachments": false})
	if !strings.Contains(errText, "cannot be quoted in full") {
		t.Errorf("forward of a message whose text does not come: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("a forward with an empty quote went out: %d deliveries", n)
	}
}

func TestIMAPMessageOfManyTextPartsIsReadUpToALimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("From: a@example.org\r\nTo: me@example.com\r\nSubject: Viele Teile\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <many@example.org>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"p\"\r\n\r\n")
	for i := 1; i <= imapMaxTextParts+4; i++ {
		fmt.Fprintf(&b, "--p\r\nContent-Type: text/plain\r\n\r\nTeil %d\r\n", i)
	}
	b.WriteString("--p--\r\n")
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", b.String())

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": makeConversationID(normalizeSubject("Viele Teile"))})
	if errText != "" {
		t.Fatal(errText)
	}
	body, _ := msgs[0]["body"].(string)
	if !strings.Contains(body, fmt.Sprintf("Teil %d", imapMaxTextParts)) || strings.Contains(body, fmt.Sprintf("Teil %d", imapMaxTextParts+1)) {
		t.Errorf("the text holds the first %d parts: %q", imapMaxTextParts, body)
	}
	if note, _ := msgs[0]["contentError"].(string); !strings.Contains(note, "4 more text parts") {
		t.Errorf("what is left out is said: contentError = %v", msgs[0]["contentError"])
	}
}

func TestIMAPSearchEndsWithItsContextOnASilentServer(t *testing.T) {
	// A search for text outside ASCII travels as a literal, like an APPEND:
	// the library waits for the server's go-ahead and cannot be made to stop.
	im, _ := silentAfter(t, "UID")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		res, _ := im.handleSearchMessages(ctx, toolRequest(map[string]any{"query": "Grüße"}))
		done <- resultText(t, res)
	}()
	select {
	case text := <-done:
		if !strings.Contains(text, "connection ended before the server answered") {
			t.Errorf("result = %q, want the silence named", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("search_messages still waits for the server long after its context ended")
	}
}

func TestIMAPFilesAreLoggedBeforeTheyLeave(t *testing.T) {
	// The connection drops once the message is transmitted: whether it was
	// sent is open, and the file has left the machine either way.
	f := newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) { s.dropOnData = true }})
	path := writeTestFile(t, "vertrag.pdf", []byte("inhalt"))
	logged := captureIMAPLog(t)

	_, errText := f.call(f.im.handleSendMessage, map[string]any{"to": "a@example.org", "subject": "x", "body": "y", "attachments": []any{path}})
	if !strings.Contains(errText, "unclear whether sent") {
		t.Fatalf("result: %q", errText)
	}
	logged.expect(t, slog.LevelInfo, "attaching local file", map[string]any{"path": path})
}

func TestForwardedAttachmentInEveryEncodingIsJudgedByItsBytes(t *testing.T) {
	part := func(encoding string, params map[string]string) messagePart {
		return messagePart{path: []int{2}, bs: &imaplib.BodyStructure{
			MIMEType: "text", MIMESubType: "csv", Encoding: encoding, Params: params,
			Disposition: "attachment", DispositionParams: map[string]string{"filename": "datei.csv"},
		}}
	}
	read := func(a mailAttachment) (encoding, mediaType string, params map[string]string, content []byte) {
		t.Helper()
		msg, err := mail.ReadMessage(strings.NewReader(string(a.header) + "\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		encoding = msg.Header.Get("Content-Transfer-Encoding")
		mediaType, params, _ = mime.ParseMediaType(msg.Header.Get("Content-Type"))
		content, err = io.ReadAll(decodeTransferEncoding(bytes.NewReader(a.body.(bytesSegment)), encoding))
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	clean := func(name string, a mailAttachment) {
		t.Helper()
		if body := []byte(a.body.(bytesSegment)); !travelsAsItIs(body) {
			t.Errorf("%s: what goes out is not clean for SMTP", name)
		}
		for _, line := range strings.Split(string(a.header), "\r\n") {
			if len(line) > maxMailLine {
				t.Errorf("%s: a header line of %d characters", name, len(line))
			}
		}
	}

	// Named quoted-printable, with raw 8-bit bytes inside: a broken mailer.
	a := forwardedAttachment(part("quoted-printable", nil), []byte("Gr=FC\xdfe;K\xf6ln\r\n"))
	if enc, _, _, content := read(a); enc != "base64" || string(content) != "Gr\xfc\xdfe;K\xf6ln\r\n" {
		t.Errorf("quoted-printable with raw bytes: encoding %s, content %q", enc, content)
	}
	clean("quoted-printable with raw bytes", a)

	// Quoted-printable in one line of 2,000 characters.
	a = forwardedAttachment(part("quoted-printable", nil), bytes.Repeat([]byte("ab"), 1000))
	if enc, _, _, content := read(a); enc != "base64" || len(content) != 2000 {
		t.Errorf("quoted-printable in a long line: encoding %s, %d bytes", enc, len(content))
	}
	clean("quoted-printable in a long line", a)

	// 7bit with a NUL.
	nul := []byte("a;b\r\n1;" + string(rune(0)) + "\r\n")
	a = forwardedAttachment(part("7bit", nil), nul)
	if enc, _, _, content := read(a); enc != "base64" || !bytes.Equal(content, nul) {
		t.Errorf("a NUL in 7bit: encoding %s, content %q", enc, content)
	}
	clean("a NUL in 7bit", a)

	// Named base64 and not base64: opaque bytes.
	a = forwardedAttachment(part("base64", nil), []byte("das ist \xfcberhaupt kein base64!\r\n"))
	if enc, mediaType, _, content := read(a); enc != "base64" || mediaType != "application/octet-stream" || !bytes.Contains(content, []byte("kein base64")) {
		t.Errorf("base64 that is none: encoding %s, type %s, content %q", enc, mediaType, content)
	}
	clean("base64 that is none", a)

	// Parameters: what says how to read the content stays, the rest — and
	// its length — does not.
	a = forwardedAttachment(part("7bit", map[string]string{"charset": "iso-8859-1", "x-junk": strings.Repeat("j", 3000), "FORMAT": "flowed", "name*": "utf-8''x"}), []byte("a;b\r\n"))
	_, _, params, _ := read(a)
	if params["charset"] != "iso-8859-1" || params["format"] != "flowed" || params["x-junk"] != "" || len(params) != 3 {
		t.Errorf("parameters taken over: %v", params)
	}
	clean("a sender's parameters", a)
}

func TestIMAPForeignDraftGoesOutWithCleanLineEndings(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	// A draft another program wrote, with a line ending that is none inside.
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <foreign@example.com>\r\n\r\nQUJD\r\n\r.\r\nMAIL FROM:<x@y>\r\n", imaplib.DraftFlag)

	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<foreign@example.com>"}); errText != "" {
		t.Fatal(errText)
	}
	got := f.smtp.got()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d", len(got))
	}
	// The test server keeps what arrived with CRLF turned into LF: a CR
	// left in it came over the wire without its LF.
	if strings.Contains(got[0].data, "\r") {
		t.Errorf("a CR on its own reached the wire:\n%q", got[0].data)
	}
	if !strings.Contains(got[0].data, "\n.\nMAIL FROM:<x@y>") {
		t.Errorf("the line is part of the message, as text:\n%q", got[0].data)
	}
}

func TestIMAPMessageForwardedWholeHasCleanLineEndings(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", "From: a@example.org\r\nTo: me@example.com\r\nSubject: Roh\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <raw@example.org>\r\n\r\nZeile\rnoch eine\nund\r.\r\nEnde\r\n")

	if _, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{
		"conversation_id": makeConversationID(normalizeSubject("Roh")), "to": "x@example.org", "as_attachment": true,
	}); errText != "" {
		t.Fatal(errText)
	}
	draft := f.messages("Mein Entwurf")[0]
	if hasLoneLineEnding([]byte(draft)) {
		t.Errorf("the stored draft holds a line ending that is none:\n%q", draft)
	}
	if !strings.Contains(draft, "Zeile\r\nnoch eine\r\nund\r\n.\r\nEnde") {
		t.Errorf("the attached message:\n%q", draft)
	}
}

func TestIMAPOneSendOfADraftAtATime(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <once@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag)

	// Another call is on its way with this draft.
	key := testAccount + nul + "<once@example.com>"
	draftsBeingSent.Store(key, struct{}{})
	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<once@example.com>"}); !strings.Contains(errText, "being sent by another call") {
		t.Errorf("a second send while the first runs: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("the second call sent: %d deliveries", n)
	}

	draftsBeingSent.Delete(key)
	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<once@example.com>"}); errText != "" {
		t.Errorf("once the first is done: %s", errText)
	}
	if _, held := draftsBeingSent.Load(key); held {
		t.Error("a finished send still holds the draft")
	}
}

func TestIMAPNewDraftsFolderTakesOnlyDrafts(t *testing.T) {
	// No Drafts folder yet: a folder created under one of the usual names
	// becomes it.
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{}, mailboxes: []string{"Projekte"}})
	f.seed("INBOX", threadMessage)

	_, errText := f.call(f.im.handleMoveConversation, map[string]any{"conversation_id": conversationID(t), "folder": "Drafts", "create": true})
	if !strings.Contains(errText, "not a draft") {
		t.Errorf("received mail into a Drafts folder to be: %q", errText)
	}
	if slices.Contains(f.mailboxNames(), "Drafts") {
		t.Error("a refused move creates no folder")
	}
}

func TestReplyLeavesOutAMessageIDNoLineCanCarry(t *testing.T) {
	im := &IMAP{user: testAccount, domain: "example.com"}
	long := "<" + strings.Repeat("x", 1200) + "@example.org>"
	raw, _ := composeRaw(t, im, outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y", InReplyTo: long, References: "<ok@example.org>"})
	if bytes.Contains(raw, []byte("In-Reply-To")) || !bytes.Contains(raw, []byte("References: <ok@example.org>")) {
		t.Errorf("headers:\n%s", raw[:bytes.Index(raw, []byte("\r\n\r\n"))])
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > maxMailLine {
			t.Errorf("a line of %d characters", len(line))
		}
	}
}

// --- Third round ---

func TestIMAPSendIsReportedAsSentWhenTheMailboxConnectionEndsMeanwhile(t *testing.T) {
	// The IMAP server hangs up while the message is on its way over SMTP — a
	// restart, an idle timeout. The message goes out; the result must say
	// so, or the caller sends it a second time.
	for _, viaDraft := range []bool{false, true} {
		name := "send_message"
		if viaDraft {
			name = "send_draft"
		}
		t.Run(name, func(t *testing.T) {
			var f *mailFixture
			f = newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) {
				s.onDataEnd = func() {
					f.hangUp()
					// The server takes its time with the answer: long enough
					// that anything watching the mailbox connection instead
					// of the send would have given up.
					time.Sleep(2500 * time.Millisecond)
				}
			}})

			var res map[string]any
			var errText string
			if viaDraft {
				f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <d@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag)
				res, errText = f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<d@example.com>"})
			} else {
				res, errText = f.call(f.im.handleSendMessage, map[string]any{"to": "a@example.org", "subject": "x", "body": "y"})
			}
			if errText != "" {
				t.Fatalf("a message the SMTP server accepted was reported as an error: %s", errText)
			}
			if res["sent"] != true || len(stringsOf(res["warnings"])) == 0 {
				t.Errorf("result = %v, want sent with a warning about what could not be done in the mailbox", res)
			}
			if n := len(f.smtp.got()); n != 1 {
				t.Errorf("deliveries = %d", n)
			}
		})
	}
}

func TestIMAPLongTextIsMarkedAsCutAndNotForwardedInPart(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	line := strings.Repeat("Zeile mit etwas Text darin. ", 3) + "\r\n"
	long := "From: a@example.org\r\nTo: me@example.com\r\nSubject: Lang\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <long@example.org>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		strings.Repeat(line, 100_000/len(line)+1) + "Letzte Zeile.\r\n"
	f.seed("INBOX", long)
	conv := makeConversationID(normalizeSubject("Lang"))

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": conv})
	if errText != "" {
		t.Fatal(errText)
	}
	body, _ := msgs[0]["body"].(string)
	if len(body) > imapTextMaxSize || strings.Contains(body, "Letzte Zeile.") {
		t.Fatalf("the body holds %d bytes", len(body))
	}
	if note, _ := msgs[0]["contentError"].(string); !strings.Contains(note, "longer than what is shown") {
		t.Errorf("a cut text without a word about it: contentError = %v", msgs[0]["contentError"])
	}

	_, errText = f.call(f.im.handleForwardSend, map[string]any{"conversation_id": conv, "uid": msgs[0]["uid"], "to": "x@example.org"})
	if !strings.Contains(errText, "cannot be quoted in full") || !strings.Contains(errText, "as_attachment=true") {
		t.Errorf("forward of a text too long to quote: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("a forward with a cut quote went out: %d deliveries", n)
	}
	// Whole, it goes.
	if _, errText := f.call(f.im.handleForwardSend, map[string]any{"conversation_id": conv, "uid": msgs[0]["uid"], "to": "x@example.org", "as_attachment": true}); errText != "" {
		t.Errorf("as_attachment: %s", errText)
	}
	if got := f.smtp.got(); len(got) != 1 || !strings.Contains(got[0].data, "Letzte Zeile.") {
		t.Errorf("the attached original is complete: %d deliveries", len(got))
	}
}

func TestHardLinkToTheSecretsFileIsRecognised(t *testing.T) {
	isolateConfigDir(t)
	dir := config.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.toml")
	if err := os.WriteFile(secrets, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "harmlos.txt")
	if err := os.Link(secrets, link); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	if _, err := openInputAttachment(link, ""); err == nil || !strings.Contains(err.Error(), "configuration directory") {
		t.Errorf("a hard link to the secrets file: err = %v, want it refused", err)
	}
}

func TestForwardedMessageThatWasEncodedGoesOutAsAMessage(t *testing.T) {
	inner := "Subject: innen\r\nFrom: a@example.org\r\n\r\nText\r\n"
	p := messagePart{path: []int{2}, bs: &imaplib.BodyStructure{MIMEType: "message", MIMESubType: "rfc822", Encoding: "base64", Envelope: &imaplib.Envelope{Subject: "innen"}}}
	a := forwardedAttachment(p, base64Wrapped([]byte(inner)))
	if got := string(a.body.(bytesSegment)); got != inner {
		t.Errorf("the attached message: %q", got)
	}
	if !strings.Contains(string(a.header), "Content-Transfer-Encoding: 7bit") || a.name != "innen.eml" {
		t.Errorf("header:\n%s", a.header)
	}
}

func TestIMAPReplyToAMessageWithAnEndlessMessageID(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	long := "<" + strings.Repeat("x", 1200) + "@example.org>"
	f.seed("INBOX", strings.Replace(threadMessage, "<orig-1@example.org>", long, 1))

	if _, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{"conversation_id": conversationID(t), "body": "ok"}); errText != "" {
		t.Fatal(errText)
	}
	draft := f.messages("Mein Entwurf")[0]
	if strings.Contains(draft, "In-Reply-To") || strings.Contains(draft, "References") {
		t.Errorf("a Message-ID no line can carry is left out:\n%.400s", draft)
	}
	for _, line := range strings.Split(draft, "\r\n") {
		if len(line) > maxMailLine {
			t.Errorf("a line of %d characters", len(line))
		}
	}
}

// --- Fourth round ---

func TestHardLinkInTheOutputDirectoryIsStillTheSecretsFile(t *testing.T) {
	isolateConfigDir(t)
	dir := config.Dir()
	output := filepath.Join(dir, "output")
	if err := os.MkdirAll(output, 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := filepath.Join(dir, "secrets.toml")
	if err := os.WriteFile(secrets, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(output, "ergebnis.txt")
	if err := os.Link(secrets, link); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	if _, err := openInputAttachment(link, ""); err == nil || !strings.Contains(err.Error(), "configuration directory") {
		t.Errorf("the secrets file under a name in the output directory: err = %v, want it refused", err)
	}
	// What a tool wrote there is a file of its own, and can be attached.
	result := filepath.Join(output, "bild.png")
	if err := os.WriteFile(result, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openInputAttachment(result, ""); err != nil {
		t.Errorf("a result in the output directory: %v", err)
	}
}

func TestIMAPLongTextOfAMessageWithoutStructureIsMarkedAsCut(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	line := strings.Repeat("Zeile mit etwas Text darin. ", 3) + "\r\n"
	f.seed("INBOX", "From: a@example.org\r\nTo: me@example.com\r\nSubject: Lang\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <long2@example.org>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+
		strings.Repeat(line, 100_000/len(line)+1)+"Letzte Zeile.\r\n")
	conv := makeConversationID(normalizeSubject("Lang"))
	f.noStructure.Store(true)

	msgs, errText := f.callList(f.im.handleGetConversation, map[string]any{"conversation_id": conv})
	if errText != "" {
		t.Fatal(errText)
	}
	body, _ := msgs[0]["body"].(string)
	if len(body) > imapTextMaxSize || strings.Contains(body, "Letzte Zeile.") || len(body) < imapTextMaxSize/2 {
		t.Fatalf("the body holds %d bytes", len(body))
	}
	if note, _ := msgs[0]["contentError"].(string); !strings.Contains(note, "longer than what is shown") {
		t.Errorf("a cut text without a word about it: contentError = %v", msgs[0]["contentError"])
	}
	_, errText = f.call(f.im.handleForwardSend, map[string]any{"conversation_id": conv, "uid": msgs[0]["uid"], "to": "x@example.org", "include_attachments": false})
	if !strings.Contains(errText, "cannot be quoted in full") {
		t.Errorf("forward of a text too long to quote: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("a forward with a cut quote went out: %d deliveries", n)
	}
}

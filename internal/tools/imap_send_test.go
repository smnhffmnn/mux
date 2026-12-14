package tools

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	imaplib "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/commands"
	imapserver "github.com/emersion/go-imap/server"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/config"
)

// The tests below run the IMAP connection against go-imap's own server with
// its in-memory backend and against a small SMTP server that records what it
// receives. Both speak TLS with a certificate made for the test.

const (
	testAccount  = "me@example.com"
	testPassword = "secret"
)

// nul is the separator of an AUTH PLAIN response, written without an escape
// sequence so no tool turns it into a raw byte in this file.
var nul = string(rune(0))

// --- TLS ---

func testCertificate(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mux test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}}, pool
}

// --- IMAP server ---

// testBackend admits the test account and marks mailboxes with special-use
// attributes, which the memory backend does not know.
type testBackend struct {
	mem      *memory.Backend
	specials map[string]string // mailbox name → attribute
	// noStructure makes every fetch of BODYSTRUCTURE fail, as servers do for
	// a message they cannot parse; noSections every fetch of a message part.
	noStructure *atomic.Bool
	noSections  *atomic.Bool
}

func (b *testBackend) Login(ci *imaplib.ConnInfo, user, pass string) (backend.User, error) {
	if user != testAccount || pass != testPassword {
		return nil, errors.New("bad credentials")
	}
	u, err := b.mem.Login(ci, "username", "password")
	if err != nil {
		return nil, err
	}
	return &specialUseUser{User: u, specials: b.specials, noStructure: b.noStructure, noSections: b.noSections}, nil
}

type specialUseUser struct {
	backend.User
	specials    map[string]string
	noStructure *atomic.Bool
	noSections  *atomic.Bool
}

func (u *specialUseUser) ListMailboxes(subscribed bool) ([]backend.Mailbox, error) {
	boxes, err := u.User.ListMailboxes(subscribed)
	for i, mb := range boxes {
		if attr, ok := u.specials[mb.Name()]; ok {
			boxes[i] = &specialUseMailbox{Mailbox: mb, attr: attr}
		}
	}
	return boxes, err
}

// GetMailbox hands out mailboxes that can MOVE: go-imap's server announces
// the extension whatever the backend, and the memory backend lacks it.
func (u *specialUseUser) GetMailbox(name string) (backend.Mailbox, error) {
	mb, err := u.User.GetMailbox(name)
	if err != nil {
		return nil, err
	}
	return &movingMailbox{Mailbox: mb, noStructure: u.noStructure, noSections: u.noSections}, nil
}

type movingMailbox struct {
	backend.Mailbox
	noStructure *atomic.Bool
	noSections  *atomic.Bool
}

func (m *movingMailbox) ListMessages(uid bool, seqSet *imaplib.SeqSet, items []imaplib.FetchItem, ch chan<- *imaplib.Message) error {
	refused := m.noStructure != nil && m.noStructure.Load() && slices.Contains(items, imaplib.FetchBodyStructure)
	if m.noSections != nil && m.noSections.Load() {
		for _, item := range items {
			if strings.HasPrefix(string(item), "BODY") && item != imaplib.FetchBodyStructure {
				refused = true
			}
		}
	}
	if refused {
		close(ch)
		return errors.New("Some messages could not be FETCHed (Failure)")
	}
	return m.Mailbox.ListMessages(uid, seqSet, items, ch)
}

// MoveMessages moves as RFC 6851 asks: the messages appear in dest and are
// gone from the source, other messages flagged \Deleted stay.
func (m *movingMailbox) MoveMessages(uid bool, seqSet *imaplib.SeqSet, dest string) error {
	if err := m.CopyMessages(uid, seqSet, dest); err != nil {
		return err
	}
	mem := m.Mailbox.(*memory.Mailbox)
	kept := mem.Messages[:0]
	for i, msg := range mem.Messages {
		id := uint32(i + 1)
		if uid {
			id = msg.Uid
		}
		if !seqSet.Contains(id) {
			kept = append(kept, msg)
		}
	}
	mem.Messages = kept
	return nil
}

type specialUseMailbox struct {
	backend.Mailbox
	attr string
}

func (m *specialUseMailbox) Info() (*imaplib.MailboxInfo, error) {
	info, err := m.Mailbox.Info()
	if err == nil {
		info.Attributes = append(info.Attributes, m.attr)
	}
	return info, err
}

// --- SMTP server ---

type smtpDelivery struct {
	from  string
	rcpts []string
	data  string // dot-decoded, line endings as LF
}

// fakeSMTP is a submission server with the switches the tests need.
type fakeSMTP struct {
	ln          net.Listener
	tlsConfig   *tls.Config
	implicitTLS bool
	noSTARTTLS  bool
	no8BitMIME  bool
	authMechs   string // offered after TLS, default "PLAIN LOGIN"
	refuseData  bool   // answer the end of DATA with 554
	dropOnData  bool   // close the connection instead of answering the end of DATA
	stallOnData bool   // take the message and never answer
	onDataEnd   func() // runs once the whole message has arrived, before the answer

	mu         sync.Mutex
	deliveries []smtpDelivery
	logins     int
	hold       chan struct{} // closed when the test ends
}

func startFakeSMTP(t *testing.T, cfg *tls.Config, configure func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln, tlsConfig: cfg, authMechs: "PLAIN LOGIN", hold: make(chan struct{})}
	if configure != nil {
		configure(f)
	}
	t.Cleanup(func() { ln.Close(); close(f.hold) })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) got() []smtpDelivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]smtpDelivery{}, f.deliveries...)
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { conn.Close() }()
	secure := false
	if f.implicitTLS {
		conn = tls.Server(conn, f.tlsConfig)
		secure = true
	}
	tp := textproto.NewConn(conn)
	_ = tp.PrintfLine("220 fake ESMTP")

	authed := false
	var cur smtpDelivery
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			_ = tp.PrintfLine("500 empty command")
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "EHLO", "HELO":
			lines := []string{"fake"}
			if !secure && !f.noSTARTTLS {
				lines = append(lines, "STARTTLS")
			}
			if secure {
				lines = append(lines, "AUTH "+f.authMechs)
			}
			if !f.no8BitMIME {
				lines = append(lines, "8BITMIME")
			}
			lines = append(lines, "SIZE 1000000")
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				_ = tp.PrintfLine("250%s%s", sep, l)
			}
		case "STARTTLS":
			_ = tp.PrintfLine("220 go ahead")
			tlsConn := tls.Server(conn, f.tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			tp = textproto.NewConn(conn)
			secure = true
		case "AUTH":
			if len(fields) < 2 {
				_ = tp.PrintfLine("501 mechanism missing")
				continue
			}
			var user, pass string
			switch strings.ToUpper(fields[1]) {
			case "PLAIN":
				resp := ""
				if len(fields) > 2 {
					resp = fields[2]
				} else {
					_ = tp.PrintfLine("334 ")
					resp, _ = tp.ReadLine()
				}
				dec, _ := base64.StdEncoding.DecodeString(resp)
				if parts := strings.Split(string(dec), nul); len(parts) == 3 {
					user, pass = parts[1], parts[2]
				}
			case "LOGIN":
				_ = tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Username:")))
				u, _ := tp.ReadLine()
				_ = tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Password:")))
				p, _ := tp.ReadLine()
				du, _ := base64.StdEncoding.DecodeString(u)
				dp, _ := base64.StdEncoding.DecodeString(p)
				user, pass = string(du), string(dp)
			default:
				_ = tp.PrintfLine("504 unsupported mechanism")
				continue
			}
			if user == testAccount && pass == testPassword {
				authed = true
				f.mu.Lock()
				f.logins++
				f.mu.Unlock()
				_ = tp.PrintfLine("235 authenticated")
			} else {
				_ = tp.PrintfLine("535 bad credentials")
			}
		case "MAIL":
			if !authed {
				_ = tp.PrintfLine("530 authentication required")
				continue
			}
			cur = smtpDelivery{from: between(line, "<", ">")}
			_ = tp.PrintfLine("250 ok")
		case "RCPT":
			cur.rcpts = append(cur.rcpts, between(line, "<", ">"))
			_ = tp.PrintfLine("250 ok")
		case "DATA":
			_ = tp.PrintfLine("354 end with <CRLF>.<CRLF>")
			data, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			if f.dropOnData {
				return
			}
			if f.stallOnData {
				<-f.hold
				return
			}
			if f.onDataEnd != nil {
				f.onDataEnd()
			}
			if f.refuseData {
				_ = tp.PrintfLine("554 refused")
				continue
			}
			cur.data = string(data)
			f.mu.Lock()
			f.deliveries = append(f.deliveries, cur)
			f.mu.Unlock()
			_ = tp.PrintfLine("250 queued")
		case "RSET":
			cur = smtpDelivery{}
			_ = tp.PrintfLine("250 ok")
		case "NOOP":
			_ = tp.PrintfLine("250 ok")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("502 not implemented")
		}
	}
}

func between(s, open, close string) string {
	i := strings.Index(s, open)
	j := strings.LastIndex(s, close)
	if i < 0 || j <= i {
		return ""
	}
	return s[i+1 : j]
}

// --- Fixture ---

type mailFixture struct {
	t    *testing.T
	im   *IMAP
	user backend.User // the memory backend's user, for seeding and inspection
	smtp *fakeSMTP
	// noStructure switches the server to refusing BODYSTRUCTURE, noSections
	// to refusing the parts of a message.
	noStructure *atomic.Bool
	noSections  *atomic.Bool
	// hangUp ends every IMAP connection, as a server restart would.
	hangUp func()
}

type fixtureOptions struct {
	smtp      func(*fakeSMTP)
	conn      func(*config.Connection)
	specials  map[string]string // default: "Mein Entwurf" \Drafts, "Sent mail" \Sent
	mailboxes []string          // created besides INBOX; default: the specials' names
}

func newMailFixture(t *testing.T, opts fixtureOptions) *mailFixture {
	t.Helper()
	tlsCfg, roots := testCertificate(t)

	specials := opts.specials
	if specials == nil {
		// Names outside the fallback lists: found only through special-use.
		specials = map[string]string{"Mein Entwurf": specialUseDrafts, "Sent mail": specialUseSent}
	}
	mem := memory.New()
	user, err := mem.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	boxes := opts.mailboxes
	if boxes == nil {
		for name := range specials {
			boxes = append(boxes, name)
		}
	}
	for _, name := range boxes {
		if err := user.CreateMailbox(name); err != nil {
			t.Fatal(err)
		}
	}

	noStructure, noSections := new(atomic.Bool), new(atomic.Bool)
	srv := imapserver.New(&testBackend{mem: mem, specials: specials, noStructure: noStructure, noSections: noSections})
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })

	fs := startFakeSMTP(t, tlsCfg, opts.smtp)

	conn := config.Connection{
		Name:      "mail",
		Type:      config.TypeIMAP,
		Host:      "127.0.0.1",
		Port:      ln.Addr().(*net.TCPAddr).Port,
		User:      testAccount,
		Password:  testPassword,
		FromName:  "Jörg Müller",
		SMTPHost:  "127.0.0.1",
		SMTPPort:  fs.port(),
		AllowSend: true,
	}
	if opts.conn != nil {
		opts.conn(&conn)
	}
	im, err := NewIMAP(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	im.tlsRoots = roots
	if fs.implicitTLS && im.smtp != nil {
		im.smtp.implicitTLS = true // the test server cannot listen on 465
	}
	return &mailFixture{t: t, im: im, user: user, smtp: fs, noStructure: noStructure, noSections: noSections, hangUp: func() { srv.Close() }}
}

// seed stores a message in a mailbox of the test account.
func (f *mailFixture) seed(mailbox, raw string, flags ...string) {
	f.t.Helper()
	mb, err := f.user.GetMailbox(mailbox)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := mb.CreateMessage(flags, time.Now(), bytes.NewBufferString(raw)); err != nil {
		f.t.Fatal(err)
	}
}

// messages returns the raw messages of a mailbox, oldest first.
func (f *mailFixture) messages(mailbox string) []string {
	f.t.Helper()
	mb, err := f.user.GetMailbox(mailbox)
	if err != nil {
		f.t.Fatal(err)
	}
	return rawMessages(f.t, mb.(*memory.Mailbox))
}

func rawMessages(t *testing.T, mb *memory.Mailbox) []string {
	t.Helper()
	var out []string
	for _, m := range mb.Messages {
		if hasFlag(m.Flags, imaplib.DeletedFlag) {
			continue
		}
		out = append(out, string(m.Body))
	}
	return out
}

// call runs a tool handler and decodes its JSON result.
func (f *mailFixture) call(handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error), args map[string]any) (map[string]any, string) {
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
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		f.t.Fatalf("result is not JSON: %v\n%s", err, text)
	}
	return out, ""
}

// conversationMessages returns get_conversation's messages for the Angebot thread.
func (f *mailFixture) conversationMessages() []map[string]any {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := f.im.handleGetConversation(ctx, toolRequest(map[string]any{"conversation_id": conversationID(f.t)}))
	if err != nil {
		f.t.Fatal(err)
	}
	text := resultText(f.t, res)
	if res.IsError {
		f.t.Fatal(text)
	}
	var msgs []map[string]any
	if err := json.Unmarshal([]byte(text), &msgs); err != nil {
		f.t.Fatalf("get_conversation is not a JSON list: %v\n%s", err, text)
	}
	return msgs
}

// uidFrom returns the UID of the message from sender in the Angebot thread.
func (f *mailFixture) uidFrom(sender string) float64 {
	f.t.Helper()
	for _, m := range f.conversationMessages() {
		if m["sender"] == sender {
			return m["uid"].(float64)
		}
	}
	f.t.Fatalf("no message from %s in the conversation", sender)
	return 0
}

const threadMessage = "From: Alice <alice@example.org>\r\n" +
	"Reply-To: list@example.org\r\n" +
	"To: me@example.com, carol@example.org\r\n" +
	"Cc: bob@example.org, ME@example.com\r\n" +
	"Subject: Angebot\r\n" +
	"Date: Mon, 26 Oct 2026 08:00:00 +0100\r\n" +
	"Message-ID: <orig-1@example.org>\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Hallo, wie sieht es aus?\r\n"

func conversationID(t *testing.T) string {
	t.Helper()
	return makeConversationID(normalizeSubject("Angebot"))
}

// mailBytes writes an encoded message out under the given header, as a
// mailbox would hold it.
func mailBytes(t *testing.T, enc *encodedMail, head []byte) []byte {
	t.Helper()
	r := enc.reader(head)
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(raw)) != enc.messageSize(head) {
		t.Fatalf("the message is %d bytes, messageSize announced %d", len(raw), enc.messageSize(head))
	}
	return raw
}

// composeRaw is compose's message as bytes, with its Message-ID.
func composeRaw(t *testing.T, im *IMAP, m outgoingMail) ([]byte, string) {
	t.Helper()
	enc := im.compose(m)
	return mailBytes(t, enc, enc.head), enc.id
}

// draftOut is a draft made ready for submission, as bytes.
type draftOut struct {
	transmit   []byte
	sentCopy   []byte
	recipients []string
}

// prepareDraftBytes runs prepareDraftForSending and writes both variants out.
func prepareDraftBytes(raw []byte, now time.Time) (draftOut, error) {
	draft, out, err := prepareDraftForSending(raw, now)
	if err != nil {
		return draftOut{}, err
	}
	join := func(head []byte) []byte {
		r := draft.reader(head)
		defer r.Close()
		b, _ := io.ReadAll(r)
		return b
	}
	return draftOut{transmit: join(out.transmitHead), sentCopy: join(out.sentHead), recipients: out.recipients}, nil
}

func decodeQP(t *testing.T, s string) string {
	t.Helper()
	b, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(s)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func stringsOf(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// --- Registration ---

func TestIMAPSendToolsNeedTheSwitch(t *testing.T) {
	base := config.Connection{Type: config.TypeIMAP, Host: "imap.x", User: testAccount, Password: testPassword}
	names := func(im *IMAP) []string {
		var out []string
		for _, td := range im.Tools() {
			out = append(out, td.Tool.Name)
		}
		return out
	}

	withHost := base
	withHost.SMTPHost = "smtp.x"
	im, err := NewIMAP(withHost, nil)
	if err != nil {
		t.Fatal(err)
	}
	if im.SendEnabled() || slices.Contains(names(im), "send_draft") {
		t.Errorf("smtp_host without allow_send must not register send tools: %v", names(im))
	}

	enabled := withHost
	enabled.AllowSend = true
	im, err = NewIMAP(enabled, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"send_draft", "reply_send", "forward_send"} {
		if !slices.Contains(names(im), want) {
			t.Errorf("%s missing with allow_send: %v", want, names(im))
		}
	}
	if im.smtp.port != config.DefaultSMTPPort || im.smtp.implicitTLS {
		t.Errorf("default SMTP settings = %+v, want port %d with STARTTLS", im.smtp, config.DefaultSMTPPort)
	}

	implicit := enabled
	implicit.SMTPPort = config.ImplicitTLSSMTPPort
	im, _ = NewIMAP(implicit, nil)
	if !im.smtp.implicitTLS {
		t.Error("port 465 must use implicit TLS")
	}

	noHost := base
	noHost.AllowSend = true
	if _, err := NewIMAP(noHost, nil); err == nil || !strings.Contains(err.Error(), "smtp_host") {
		t.Errorf("allow_send without smtp_host: err = %v, want a message naming smtp_host", err)
	}
}

func TestDefaultInstructionsIMAP(t *testing.T) {
	plain := config.Connection{Type: config.TypeIMAP}
	if strings.Contains(DefaultInstructions(plain), "Sending is enabled") {
		t.Error("a connection that cannot send must not announce sending")
	}
	sending := config.Connection{Type: config.TypeIMAP, SMTPHost: "smtp.x", AllowSend: true}
	if !strings.Contains(DefaultInstructions(sending), "Sending is enabled") {
		t.Error("a connection that can send must say so")
	}
}

// --- Composing ---

func TestReplyRecipients(t *testing.T) {
	im := &IMAP{user: testAccount}
	latest := imapMsg{
		From:    "alice@example.org",
		ReplyTo: []string{"list@example.org"},
		To:      []string{"me@example.com", "carol@example.org"},
		CC:      []string{"bob@example.org", "ME@example.com"},
	}

	to, cc := im.replyRecipients(latest, false)
	if !slices.Equal(to, []string{"list@example.org"}) || len(cc) != 0 {
		t.Errorf("reply: to=%v cc=%v, want the Reply-To only", to, cc)
	}

	to, cc = im.replyRecipients(latest, true)
	if !slices.Equal(to, []string{"list@example.org"}) || !slices.Equal(cc, []string{"carol@example.org", "bob@example.org"}) {
		t.Errorf("reply all: to=%v cc=%v, want the Reply-To and everyone else but this account", to, cc)
	}

	noReplyTo := latest
	noReplyTo.ReplyTo = nil
	if to, _ := im.replyRecipients(noReplyTo, false); !slices.Equal(to, []string{"alice@example.org"}) {
		t.Errorf("without Reply-To: to=%v, want the sender", to)
	}

	own := imapMsg{From: testAccount, ReplyTo: []string{testAccount}, To: []string{"dave@example.org"}}
	if to, _ := im.replyRecipients(own, false); !slices.Equal(to, []string{"dave@example.org"}) {
		t.Errorf("reply to an own message: to=%v, want its recipients", to)
	}

	// No usable sender (From: root, or none): nobody to reply to — not the
	// message's other recipients.
	noSender := imapMsg{To: []string{"carol@example.org", "dave@example.org"}}
	if to, _ := im.replyRecipients(noSender, false); len(to) != 0 {
		t.Errorf("reply to a message without sender: to=%v, want none", to)
	}
}

func TestComposeEncoding(t *testing.T) {
	im := &IMAP{user: testAccount, fromName: "Jörg Müller", domain: "example.com"}

	raw, id := composeRaw(t, im, outgoingMail{To: []string{"a@example.org"}, Subject: "Grüße", Body: "Grüße aus Düsseldorf\nZeile zwei"})
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header.Get("Content-Transfer-Encoding"); got != "quoted-printable" {
		t.Errorf("non-ASCII body: encoding %q, want quoted-printable", got)
	}
	if bytes.ContainsFunc(raw, func(r rune) bool { return r > 127 }) {
		t.Error("the composed message must be 7-bit clean")
	}
	body, _ := io.ReadAll(msg.Body)
	if got := decodeQP(t, string(body)); got != "Grüße aus Düsseldorf\r\nZeile zwei" {
		t.Errorf("decoded body = %q", got)
	}
	from, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || from.Name != "Jörg Müller" || from.Address != testAccount {
		t.Errorf("From = %q (%v), want the display name and the account", msg.Header.Get("From"), err)
	}
	if msg.Header.Get("Message-ID") != id || !strings.HasSuffix(id, ".mux@example.com>") {
		t.Errorf("Message-ID header %q, returned %q", msg.Header.Get("Message-ID"), id)
	}
	if bytes.Contains(bytes.ReplaceAll(raw, []byte("\r\n"), nil), []byte("\n")) {
		t.Error("every line must end in CRLF")
	}

	raw, id2 := composeRaw(t, im, outgoingMail{To: []string{"a@example.org"}, Subject: "Hello", Body: "plain text"})
	if !bytes.Contains(raw, []byte("Content-Transfer-Encoding: 7bit\r\n")) {
		t.Error("an ASCII body should stay 7bit")
	}
	if id2 == id {
		t.Error("two messages must not share a Message-ID")
	}

	plain := &IMAP{user: testAccount, domain: "example.com"}
	raw, _ = composeRaw(t, plain, outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"})
	if !bytes.HasPrefix(raw, []byte("From: <me@example.com>\r\n")) {
		t.Errorf("without a display name From stays the bare address: %q", raw[:40])
	}
}

func TestPrepareDraftForSending(t *testing.T) {
	raw := "From: <me@example.com>\r\n" +
		"To: a@example.org, B <b@example.org>\r\n" +
		"Cc: a@example.org\r\n" +
		"Bcc: hidden@example.org,\r\n" +
		" second@example.org\r\n" +
		"Subject: x\r\n" +
		"Date: Mon, 1 Jan 2024 00:00:00 +0000\r\n" +
		"X-Client-Note: kept\r\n" +
		"\r\n" +
		"Body\r\n"
	now := time.Date(2026, 10, 26, 9, 30, 0, 0, time.UTC)

	out, err := prepareDraftBytes([]byte(raw), now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a@example.org", "b@example.org", "hidden@example.org", "second@example.org"}
	if !slices.Equal(out.recipients, want) {
		t.Errorf("recipients = %v, want %v", out.recipients, want)
	}
	transmit := string(out.transmit)
	if strings.Contains(transmit, "Bcc") || strings.Contains(transmit, "second@example.org") {
		t.Errorf("Bcc must not be transmitted, folded line included:\n%s", transmit)
	}
	if !strings.Contains(transmit, "Date: "+now.Format(time.RFC1123Z)+"\r\n") || strings.Contains(transmit, "2024") {
		t.Errorf("Date must be the moment of sending:\n%s", transmit)
	}
	if !strings.Contains(transmit, "X-Client-Note: kept\r\n") || !strings.HasSuffix(transmit, "\r\n\r\nBody\r\n") {
		t.Errorf("other headers and the body must stay:\n%s", transmit)
	}
	if !strings.Contains(string(out.sentCopy), "Bcc: hidden@example.org,\r\n second@example.org\r\n") {
		t.Errorf("the Sent copy keeps Bcc:\n%s", out.sentCopy)
	}

	if _, err := prepareDraftBytes([]byte("Subject: x\r\n\r\nno one"), now); err == nil {
		t.Error("a draft without recipients must not be sent")
	}
	if _, err := prepareDraftBytes([]byte("To: a@example.org"), now); err == nil {
		t.Error("a draft without a header/body separator must be refused")
	}
}

func TestUIDExpungeCommand(t *testing.T) {
	seqSet := new(imaplib.SeqSet)
	seqSet.AddNum(7)
	cmd := (&commands.Uid{Cmd: uidExpunge{seqSet}}).Command()
	if cmd.Name != "UID" || len(cmd.Arguments) != 2 {
		t.Fatalf("command = %+v", cmd)
	}
	if name, ok := cmd.Arguments[0].(imaplib.RawString); !ok || name != "EXPUNGE" {
		t.Errorf("first argument = %#v, want EXPUNGE", cmd.Arguments[0])
	}
	if cmd.Arguments[1] != seqSet {
		t.Errorf("second argument = %#v, want the UID set", cmd.Arguments[1])
	}
}

// --- End to end ---

func TestIMAPReplyDraftThenSendDraft(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)

	draft, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{
		"conversation_id": conversationID(t),
		"body":            "Passt, danke.\nGrüße",
		"reply_all":       true,
	})
	if errText != "" {
		t.Fatal(errText)
	}
	draftID, _ := draft["draft_id"].(string)
	if draftID == "" || draft["folder"] != "Mein Entwurf" {
		t.Fatalf("draft result = %v, want a draft_id and the special-use Drafts folder", draft)
	}
	if got := stringsOf(draft["cc"]); !slices.Equal(got, []string{"carol@example.org", "bob@example.org"}) {
		t.Errorf("draft cc = %v", got)
	}
	if n := len(f.messages("Mein Entwurf")); n != 1 {
		t.Fatalf("Drafts holds %d messages, want 1", n)
	}

	sent, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": draftID})
	if errText != "" {
		t.Fatal(errText)
	}
	if sent["sent"] != true || sent["sent_copy"] != "Sent mail" || sent["warnings"] != nil {
		t.Errorf("send result = %v", sent)
	}

	got := f.smtp.got()
	if len(got) != 1 {
		t.Fatalf("SMTP received %d messages, want 1", len(got))
	}
	d := got[0]
	if d.from != testAccount {
		t.Errorf("MAIL FROM %q, want the account", d.from)
	}
	if !slices.Equal(d.rcpts, []string{"list@example.org", "carol@example.org", "bob@example.org"}) {
		t.Errorf("RCPT TO %v", d.rcpts)
	}
	for _, want := range []string{"Subject: Re: Angebot", "In-Reply-To: <orig-1@example.org>", "Message-ID: " + draftID, "Content-Transfer-Encoding: quoted-printable"} {
		if !strings.Contains(d.data, want) {
			t.Errorf("transmitted message lacks %q:\n%s", want, d.data)
		}
	}

	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Errorf("the draft must be gone after sending, Drafts holds %d", n)
	}
	copies := f.messages("Sent mail")
	if len(copies) != 1 || !strings.Contains(copies[0], "Message-ID: "+draftID) {
		t.Errorf("Sent holds %d messages, want the sent draft", len(copies))
	}

	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": draftID}); !strings.Contains(errText, "no draft") {
		t.Errorf("sending the same draft twice: %q, want a not-found error", errText)
	}
	if n := len(f.smtp.got()); n != 1 {
		t.Errorf("the second attempt must not reach SMTP, deliveries = %d", n)
	}
}

func TestIMAPReplySendAndForwardSend(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)

	alice := f.uidFrom("alice@example.org")
	res, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": alice, "body": "Ja."})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["sent"] != true || !slices.Equal(stringsOf(res["to"]), []string{"list@example.org"}) {
		t.Errorf("reply_send result = %v", res)
	}

	res, errText = f.call(f.im.handleForwardSend, map[string]any{
		"conversation_id": conversationID(t),
		"uid":             alice,
		"to":              "x@example.org, Yvonne <y@example.org>",
		"body":            "Zur Info",
	})
	if errText != "" {
		t.Fatal(errText)
	}
	got := f.smtp.got()
	if len(got) != 2 || !slices.Equal(got[1].rcpts, []string{"x@example.org", "y@example.org"}) {
		t.Fatalf("deliveries = %+v", got)
	}
	if !strings.Contains(got[1].data, "Subject: Fwd: Angebot") || !strings.Contains(got[1].data, "Forwarded message") {
		t.Errorf("forward content:\n%s", got[1].data)
	}
	if n := len(f.messages("Mein Entwurf")); n != 0 {
		t.Errorf("direct sending must not leave drafts, Drafts holds %d", n)
	}
	if n := len(f.messages("Sent mail")); n != 2 {
		t.Errorf("Sent holds %d copies, want 2", n)
	}

	if _, errText := f.call(f.im.handleForwardSend, map[string]any{"conversation_id": conversationID(t), "uid": alice, "to": "not an address"}); !strings.Contains(errText, "invalid recipient") {
		t.Errorf("invalid recipient: %q", errText)
	}
}

func TestIMAPSendDraftWrittenElsewhere(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("Mein Entwurf", "From: Jörg <me@example.com>\r\n"+
		"To: a@example.org\r\n"+
		"Bcc: hidden@example.org\r\n"+
		"Subject: von Hand\r\n"+
		"Message-ID: <hand-1@example.com>\r\n"+
		"\r\n"+
		"Text\r\n", imaplib.DraftFlag)

	res, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "hand-1@example.com"})
	if errText != "" {
		t.Fatal(errText)
	}
	if !slices.Equal(stringsOf(res["recipients"]), []string{"a@example.org", "hidden@example.org"}) {
		t.Errorf("recipients = %v", res["recipients"])
	}
	d := f.smtp.got()[0]
	if strings.Contains(d.data, "Bcc") || !slices.Contains(d.rcpts, "hidden@example.org") {
		t.Errorf("Bcc must be a recipient but not a header:\n%s", d.data)
	}
	if copies := f.messages("Sent mail"); len(copies) != 1 || !strings.Contains(copies[0], "Bcc: hidden@example.org") {
		t.Errorf("the Sent copy keeps Bcc: %v", copies)
	}
}

func TestIMAPSendDraftTwoCopies(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	draft := "To: a@example.org\r\nSubject: x\r\nMessage-ID: <dup@example.com>\r\n\r\nText\r\n"
	f.seed("Mein Entwurf", draft, imaplib.DraftFlag)
	f.seed("Mein Entwurf", draft, imaplib.DraftFlag)

	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<dup@example.com>"}); !strings.Contains(errText, "2 drafts") {
		t.Errorf("two drafts with one Message-ID: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("nothing may be sent when the draft is ambiguous, deliveries = %d", n)
	}
}

func TestIMAPSendFallbackFoldersAndSavesSent(t *testing.T) {
	// No special-use attributes: the common names are used.
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{},
		mailboxes: []string{"Drafts", "Sent"},
		conn:      func(c *config.Connection) { c.SMTPSavesSent = true },
	})
	f.seed("INBOX", threadMessage)

	draft, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{"conversation_id": conversationID(t), "body": "ok"})
	if errText != "" || draft["folder"] != "Drafts" {
		t.Fatalf("draft = %v %s", draft, errText)
	}
	res, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": draft["draft_id"]})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["sent_copy"] != "" {
		t.Errorf("smtp_saves_sent: sent_copy = %v, want none", res["sent_copy"])
	}
	if n := len(f.messages("Sent")); n != 0 {
		t.Errorf("smtp_saves_sent: mux stored %d copies itself", n)
	}
	if n := len(f.messages("Drafts")); n != 0 {
		t.Errorf("the draft must be removed, Drafts holds %d", n)
	}
}

func TestIMAPSendWithoutSentFolderWarns(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{specials: map[string]string{"Mein Entwurf": specialUseDrafts}})
	f.seed("INBOX", threadMessage)

	res, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": f.uidFrom("alice@example.org"), "body": "ok"})
	if errText != "" {
		t.Fatalf("a missing Sent folder must not turn a sent message into an error: %s", errText)
	}
	if res["sent"] != true || len(stringsOf(res["warnings"])) != 1 {
		t.Errorf("result = %v, want sent with one warning", res)
	}
}

func TestSMTPSessionVariants(t *testing.T) {
	tests := []struct {
		name    string
		smtp    func(*fakeSMTP)
		conn    func(*config.Connection)
		wantErr string // empty: delivered
	}{
		{name: "STARTTLS with PLAIN"},
		{name: "implicit TLS", smtp: func(f *fakeSMTP) { f.implicitTLS = true }},
		{name: "LOGIN only", smtp: func(f *fakeSMTP) { f.authMechs = "LOGIN" }},
		{name: "no STARTTLS", smtp: func(f *fakeSMTP) { f.noSTARTTLS = true }, wantErr: "offers no STARTTLS"},
		{name: "no usable mechanism", smtp: func(f *fakeSMTP) { f.authMechs = "CRAM-MD5" }, wantErr: "neither AUTH PLAIN nor LOGIN"},
		{name: "wrong password", conn: func(c *config.Connection) { c.Password = "wrong" }, wantErr: "SMTP login"},
		{name: "refused message", smtp: func(f *fakeSMTP) { f.refuseData = true }, wantErr: "not sent: the SMTP server refused"},
		{name: "connection lost after the message", smtp: func(f *fakeSMTP) { f.dropOnData = true }, wantErr: "unclear whether sent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newMailFixture(t, fixtureOptions{smtp: tt.smtp})
			if tt.conn != nil {
				// The IMAP side keeps the right password; only SMTP sees the change.
				c := config.Connection{Password: testPassword}
				tt.conn(&c)
				if c.Password != testPassword {
					f.im.password = c.Password
				}
			}
			enc := f.im.compose(outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := f.im.submit(ctx, []string{"a@example.org"}, enc, enc.head)

			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if n := len(f.smtp.got()); n != 1 {
					t.Errorf("deliveries = %d, want 1", n)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want %q", err, tt.wantErr)
			}
			if n := len(f.smtp.got()); n != 0 {
				t.Errorf("deliveries = %d, want none", n)
			}
		})
	}
}

func TestSMTPRefusesEightBitWithout8BITMIME(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{smtp: func(s *fakeSMTP) { s.no8BitMIME = true }})
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <8bit@example.com>\r\nContent-Transfer-Encoding: 8bit\r\n\r\nGrüße\r\n", imaplib.DraftFlag)

	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<8bit@example.com>"}); !strings.Contains(errText, "8BITMIME") {
		t.Errorf("8-bit draft to a server without 8BITMIME: %q", errText)
	}
	if n := len(f.messages("Mein Entwurf")); n != 1 {
		t.Errorf("an unsent draft must stay, Drafts holds %d", n)
	}

	// What mux composes itself is 7-bit clean and goes through.
	f.seed("INBOX", threadMessage)
	if _, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": f.uidFrom("alice@example.org"), "body": "Grüße"}); errText != "" {
		t.Errorf("a composed reply must pass a server without 8BITMIME: %s", errText)
	}
}

func TestIMAPVerifySignsInToSMTP(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.im.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	f.smtp.mu.Lock()
	logins := f.smtp.logins
	f.smtp.mu.Unlock()
	if logins != 1 {
		t.Errorf("SMTP logins = %d, want 1", logins)
	}

	f.im.smtp.port = 1 // nothing listens there
	if err := f.im.Verify(ctx); err == nil || !strings.Contains(err.Error(), "SMTP") {
		t.Errorf("Verify with an unreachable SMTP server: %v", err)
	}
}

// --- Review fixes ---

func TestRegisterIMAPDropsSendToolsWhenSwitchedOff(t *testing.T) {
	s := server.NewMCPServer("test", "0", server.WithToolCapabilities(true))
	conn := config.Connection{
		Name: "mail", Type: config.TypeIMAP, Host: "imap.x", User: testAccount, Password: testPassword,
		SMTPHost: "smtp.x", AllowSend: true,
	}
	// Registered like at startup: the caller keeps no list of the names.
	if _, _, err := RegisterConnection(s, conn, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ListTools()["mail_send_draft"]; !ok {
		t.Fatal("mail_send_draft missing with allow_send")
	}

	conn.AllowSend = false
	if _, _, err := RegisterConnection(s, conn, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range imapSendToolNames("mail") {
		if _, ok := s.ListTools()[name]; ok {
			t.Errorf("%s still registered after sending was switched off", name)
		}
	}
	if _, ok := s.ListTools()["mail_create_reply_draft"]; !ok {
		t.Error("the reading and draft tools must stay")
	}

	// A configuration that fails to register leaves no send tool behind either.
	conn.AllowSend = true
	_, _, _ = RegisterConnection(s, conn, nil)
	conn.SMTPHost = ""
	if _, _, err := RegisterConnection(s, conn, nil); err == nil {
		t.Fatal("allow_send without smtp_host must fail")
	}
	if _, ok := s.ListTools()["mail_send_draft"]; ok {
		t.Error("a failed registration must not keep the old send tools")
	}
}

func TestSendToolDescriptionsCarryTheRule(t *testing.T) {
	for _, td := range (&IMAP{}).sendTools() {
		if !strings.Contains(td.Tool.Description, "never send it again") {
			t.Errorf("%s: description lacks the never-send-again rule", td.Tool.Name)
		}
	}
}

func TestPrepareDraftRefusesBareLineBreaks(t *testing.T) {
	raw := "To: <a@example.org>\nBcc: <secret@example.net>\r\nSubject: x\r\n\r\nBody\r\n"
	if _, err := prepareDraftBytes([]byte(raw), time.Now()); err == nil || !strings.Contains(err.Error(), "CRLF") {
		t.Errorf("a header with a bare LF: err = %v, want a refusal", err)
	}
	raw = "To: <a@example.org>\rBcc: <secret@example.net>\r\nSubject: x\r\n\r\nBody\r\n"
	if _, err := prepareDraftBytes([]byte(raw), time.Now()); err == nil {
		t.Error("a header with a bare CR must be refused too")
	}
	// The body may contain whatever the client wrote.
	raw = "To: <a@example.org>\r\nSubject: x\r\n\r\nline\nline\r\n"
	if _, err := prepareDraftBytes([]byte(raw), time.Now()); err != nil {
		t.Errorf("bare LF in the body: %v", err)
	}
}

func TestComposeFoldsLongHeaders(t *testing.T) {
	im := &IMAP{user: testAccount, domain: "example.com"}
	var refs []string
	for i := 0; i < 40; i++ {
		refs = append(refs, fmt.Sprintf("<%d.some-long-message-id-from-a-mail-client@mail.example.org>", i))
	}
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, fmt.Sprintf("person%d@example.org", i))
	}
	subject := strings.Repeat("Größere Anfrage zur Lieferung ", 30)
	raw, _ := composeRaw(t, im, outgoingMail{
		To: many, Cc: many, Subject: subject,
		InReplyTo: refs[len(refs)-1], References: strings.Join(trimReferences(refs), " "),
		Body: "x",
	})

	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 78 && !strings.HasPrefix(line, "References:") && !strings.HasPrefix(line, " <") {
			t.Errorf("line of %d characters: %.60q…", len(line), line)
		}
		if len(line) > 998 {
			t.Fatalf("line beyond the SMTP limit: %d", len(line))
		}
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := (&mime.WordDecoder{}).DecodeHeader(msg.Header.Get("Subject")); got != subject {
		t.Errorf("subject after unfolding = %q", got)
	}
	gotRefs := strings.Fields(msg.Header.Get("References"))
	if len(gotRefs) != maxReferences || gotRefs[0] != refs[0] || gotRefs[len(gotRefs)-1] != refs[len(refs)-1] {
		t.Errorf("References = %d IDs (first %q, last %q), want the root and the newest", len(gotRefs), gotRefs[0], gotRefs[len(gotRefs)-1])
	}
	if list, err := msg.Header.AddressList("Cc"); err != nil || len(list) != len(many) {
		t.Errorf("Cc after unfolding: %d addresses, %v", len(list), err)
	}
}

// A subject that needs encoded-words keeps its first word on the line of the
// field name. A field whose first line holds the name alone is legal, but a
// server may hand the unfolded value out with the space of the fold in front
// (Cyrus does, in ENVELOPE), and every reader of the mailbox then sees a
// subject that begins with a space.
func TestSubjectStaysOnTheLineOfItsFieldName(t *testing.T) {
	im := &IMAP{user: testAccount, domain: "example.com"}
	for name, subject := range map[string]string{
		"umlauts, longer than one encoded-word":   "mux-Probe 1 — Entwurf mit Anhängen (äöü) — bitte ignorieren",
		"umlauts, many words":                     strings.Repeat("Größere Anfrage zur Lieferung ", 6),
		"no space at all":                         strings.Repeat("日本語", 30),
		"one long ASCII word":                     "https://example.org/" + strings.Repeat("a", 90),
		"a long ASCII word after a short one":     "Link " + strings.Repeat("b", 90),
		"an ASCII word one too long for the line": strings.Repeat("c", 70) + " d",
		"an ASCII word that just fits":            strings.Repeat("e", 69) + " f",
		"spaces before a word that just fits":     "  " + strings.Repeat("g", 69),
	} {
		raw, _ := composeRaw(t, im, outgoingMail{To: []string{"a@example.org"}, Subject: subject, Body: "y"})
		head := string(raw[:bytes.Index(raw, []byte("\r\n\r\n"))])
		for _, line := range strings.Split(head, "\r\n") {
			if rest, ok := strings.CutPrefix(line, "Subject:"); ok && strings.TrimSpace(rest) == "" {
				t.Errorf("%s: the field name stands alone on its line:\n%s", name, head)
			}
			if strings.Contains(line, "=?") && len(line) > 76 {
				t.Errorf("%s: a line with an encoded-word has %d characters (RFC 2047: 76): %q", name, len(line), line)
			}
		}
		msg, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject")); err != nil || got != strings.TrimLeft(subject, " ") {
			t.Errorf("%s: the subject reads back as %q (%v)", name, got, err)
		}
	}
}

// finishes runs fn and ends the test binary when it has not returned in
// time — for code whose failure is a loop without an end. Not t.Fatal: the
// loop would run on beside the tests that follow, and the one seen here took
// more than a gigabyte of memory a second.
func finishes(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		panic(t.Name() + ": " + what + " did not return")
	}
}

// A subject is not always text mux wrote: the one of a reply or a forward
// comes from a mail anybody can send, and an encoded-word may decode to bytes
// that are no UTF-8. Such a subject is encoded like any other — the bytes
// that are no character replaced, and the splitting into words comes to an
// end where no character begins for a whole word's length.
func TestEncodeHeaderEndsOnInvalidUTF8(t *testing.T) {
	for name, s := range map[string]string{
		"continuation bytes only":            strings.Repeat("\x80", 100),
		"continuation bytes after a word":    "Re: " + strings.Repeat("\x80", 40),
		"a lead byte without its tail":       strings.Repeat("ä", 30) + "\xe2",
		"continuation bytes between umlauts": "Größe " + strings.Repeat("\xbf", 80) + " für",
	} {
		var header, words string
		finishes(t, "encodeHeader, "+name, func() { header = encodeHeader(s) })
		want := strings.ToValidUTF8(s, "\uFFFD")
		if got, err := new(mime.WordDecoder).DecodeHeader(header); err != nil || got != want {
			t.Errorf("%s: reads back as %q (%v), want %q", name, got, err, want)
		}
		// encodedWords on its own, with the bytes as they are: it ends, and
		// loses none of them.
		finishes(t, "encodedWords, "+name, func() { words = encodedWords(s) })
		var raw []byte
		for _, w := range strings.Fields(words) {
			b, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(w, "=?utf-8?b?"), "?="))
			if err != nil || len(b) == 0 || len(w) > 64 {
				t.Errorf("%s: word %q (%v)", name, w, err)
			}
			raw = append(raw, b...)
		}
		if string(raw) != s {
			t.Errorf("%s: the words hold %q", name, raw)
		}
	}
}

// The same from the outside: a mail whose subject decodes to 40 bytes that
// begin no character is answered and forwarded.
func TestIMAPReplyToASubjectThatIsNoUTF8(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", "From: Mallory <mallory@example.org>\r\n"+
		"To: me@example.com\r\n"+
		"Subject: =?utf-8?b?"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x80}, 40))+"?=\r\n"+
		"Date: Mon, 26 Oct 2026 08:00:00 +0100\r\n"+
		"Message-ID: <no-utf8@example.org>\r\n"+
		"Content-Type: text/plain; charset=utf-8\r\n"+
		"\r\n"+
		"Text\r\n")
	list, errText := f.callList(f.im.handleListConversations, map[string]any{})
	if errText != "" {
		t.Fatal(errText)
	}
	var id any
	for _, c := range list {
		if latest, _ := c["latestMessage"].(map[string]any); latest["sender"] == "mallory@example.org" {
			id = c["conversationId"]
		}
	}
	if id == nil {
		t.Fatalf("the mail is not among the %d conversations", len(list))
	}
	args := map[string]any{"conversation_id": id, "body": "ok", "to": "x@example.org"}
	for name, handler := range map[string]func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error){
		"create_reply_draft":   f.im.handleCreateReplyDraft,
		"create_forward_draft": f.im.handleCreateForwardDraft,
	} {
		var res *mcp.CallToolResult
		var err error
		finishes(t, name, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			res, err = handler(ctx, toolRequest(args))
		})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %s", name, err, resultText(t, res))
		}
	}
	var subjects []string
	for _, raw := range f.messages("Mein Entwurf") {
		msg, err := mail.ReadMessage(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		if err != nil || !utf8.ValidString(subject) {
			t.Errorf("subject of a draft = %q (%v)", subject, err)
		}
		subjects = append(subjects, subject)
	}
	slices.Sort(subjects)
	if want := []string{"Fwd: \uFFFD", "Re: \uFFFD"}; !slices.Equal(subjects, want) {
		t.Errorf("drafts = %q, want %q", subjects, want)
	}
}

// What a server hands out as the subject may carry the white space of a
// folded field; the subject mux shows, quotes and derives "Re:" and "Fwd:"
// from does not.
func TestSubjectFromTheServerIsTrimmed(t *testing.T) {
	env := &imaplib.Envelope{Subject: " Angebot für die Größe\t"}
	msgs := msgsFromIMAP([]*imaplib.Message{{Uid: 7, Envelope: env}})
	if len(msgs) != 1 {
		t.Fatalf("%d messages, want 1", len(msgs))
	}
	if msgs[0].Subject != "Angebot für die Größe" {
		t.Errorf("subject = %q", msgs[0].Subject)
	}
	if got := attachmentOrigin(&imaplib.Message{Uid: 7, Envelope: env}, "INBOX")["subject"]; got != "Angebot für die Größe" {
		t.Errorf("subject of an attachment's message = %q", got)
	}
}

// An empty folder lists as an empty array, like a search without a hit.
func TestNoConversationsAreAnEmptyList(t *testing.T) {
	out, err := json.Marshal(buildConversations(map[string][]imapMsg{}, 25))
	if err != nil || string(out) != "[]" {
		t.Errorf("no conversations = %s (%v), want []", out, err)
	}
}

func TestFoldHeaderRoundTrip(t *testing.T) {
	value := "a  b " + strings.Repeat("word ", 40) + "end"
	folded := foldHeader("X-Test", value)
	unfolded := strings.TrimSuffix(strings.ReplaceAll(folded, "\r\n ", " "), "\r\n")
	if unfolded != "X-Test: "+value {
		t.Errorf("unfolding does not restore the value:\n%q\n%q", unfolded, "X-Test: "+value)
	}
}

func TestIMAPForwardDraftKeepsToAString(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)
	res, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{"conversation_id": conversationID(t), "to": "x@example.org, y@example.org"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["to"] != "x@example.org, y@example.org" {
		t.Errorf("to = %#v, want the string it was before", res["to"])
	}
}

func TestIMAPSendDraftSkipsDeletedDrafts(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("Mein Entwurf", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <gone@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag, imaplib.DeletedFlag)

	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<gone@example.com>"}); !strings.Contains(errText, "no draft") {
		t.Errorf("a draft flagged \\Deleted: %q, want not found", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("a discarded draft was sent: %d deliveries", n)
	}
}

func TestSubmitDialErrorSaysNotSent(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.im.smtp.port = 1 // nothing listens there
	enc := f.im.compose(outgoingMail{To: []string{"a@example.org"}, Subject: "x", Body: "y"})
	err := f.im.submit(context.Background(), []string{"a@example.org"}, enc, enc.head)
	if err == nil || !strings.HasPrefix(err.Error(), "not sent:") {
		t.Errorf("err = %v, want it to start with \"not sent:\"", err)
	}
}

// --- Reply target ---

// hijackMessage joins the Angebot thread by subject, claims a later Date and
// asks for replies elsewhere.
const hijackMessage = "From: Mallory <mallory@evil.example>\r\n" +
	"Reply-To: mallory@evil.example\r\n" +
	"To: me@example.com\r\n" +
	"Subject: Re: Angebot\r\n" +
	"Date: Fri, 01 Jan 2100 00:00:00 +0000\r\n" +
	"Message-ID: <hijack-1@evil.example>\r\n" +
	"\r\n" +
	"Antwort bitte an mich.\r\n"

func TestIMAPSendsToTheMessageGivenByUID(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)
	f.seed("INBOX", hijackMessage)

	if _, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "body": "x"}); !strings.Contains(errText, "uid is required") {
		t.Errorf("reply_send without uid: %q", errText)
	}
	if _, errText := f.call(f.im.handleForwardSend, map[string]any{"conversation_id": conversationID(t), "to": "x@example.org"}); !strings.Contains(errText, "uid is required") {
		t.Errorf("forward_send without uid: %q", errText)
	}
	if _, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": 99999, "body": "x"}); !strings.Contains(errText, "not part of conversation") {
		t.Errorf("reply_send with a foreign uid: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Fatalf("refused calls must not send, deliveries = %d", n)
	}

	res, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": f.uidFrom("alice@example.org"), "body": "Passt."})
	if errText != "" {
		t.Fatal(errText)
	}
	if !slices.Equal(stringsOf(res["to"]), []string{"list@example.org"}) {
		t.Errorf("reply went to %v, want Alice's Reply-To", res["to"])
	}
	d := f.smtp.got()[0]
	if slices.Contains(d.rcpts, "mallory@evil.example") || !strings.Contains(d.data, "In-Reply-To: <orig-1@example.org>") {
		t.Errorf("reply pinned to Alice's message: rcpts %v\n%s", d.rcpts, d.data)
	}
	if strings.Contains(d.data, "hijack-1") {
		t.Error("References must stop at the message answered")
	}

	// A draft without uid still answers the latest message, as before.
	draft, errText := f.call(f.im.handleCreateReplyDraft, map[string]any{"conversation_id": conversationID(t), "body": "x"})
	if errText != "" || draft["reply_to"] != "mallory@evil.example" {
		t.Errorf("draft without uid: %v %s", draft, errText)
	}
}

func TestIMAPReadToolsShowADistinctReplyTo(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)
	f.seed("INBOX", "From: Bob <bob@example.org>\r\nTo: me@example.com\r\nSubject: Re: Angebot\r\nDate: Mon, 26 Oct 2026 09:00:00 +0100\r\nMessage-ID: <bob-1@example.org>\r\n\r\nOk\r\n")

	for _, m := range f.conversationMessages() {
		switch m["sender"] {
		case "alice@example.org":
			if got := stringsOf(m["replyTo"]); !slices.Equal(got, []string{"list@example.org"}) {
				t.Errorf("Alice's message: replyTo = %v", got)
			}
		case "bob@example.org":
			if _, ok := m["replyTo"]; ok {
				t.Errorf("Bob has no Reply-To of his own, replyTo should be absent: %v", m["replyTo"])
			}
		}
	}
}

func TestUIDArg(t *testing.T) {
	for _, tt := range []struct {
		name     string
		args     map[string]any
		required bool
		want     uint32
		wantErr  bool
	}{
		{"absent, optional", map[string]any{}, false, 0, false},
		{"null, optional", map[string]any{"uid": nil}, false, 0, false},
		{"absent, required", map[string]any{}, true, 0, true},
		{"number", map[string]any{"uid": float64(7)}, true, 7, false},
		{"numeric string", map[string]any{"uid": "12"}, true, 12, false},
		{"Go int", map[string]any{"uid": 9}, true, 9, false},
		{"json.Number", map[string]any{"uid": json.Number("11")}, true, 11, false},
		{"fraction", map[string]any{"uid": 7.9}, true, 0, true},
		{"zero", map[string]any{"uid": float64(0)}, true, 0, true},
		{"negative", map[string]any{"uid": float64(-1)}, true, 0, true},
		{"beyond 32 bits", map[string]any{"uid": float64(5e9)}, true, 0, true},
		{"boolean", map[string]any{"uid": true}, true, 0, true},
		{"word", map[string]any{"uid": "latest"}, true, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := uidArg(toolRequest(tt.args), tt.required)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("uidArg(%v) = %d, %v; want %d, err=%v", tt.args, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestIMAPReplyToAMessageWithoutSender(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", "From: root\r\nTo: me@example.com, carol@example.org\r\nSubject: Angebot\r\nDate: Mon, 26 Oct 2026 08:00:00 +0100\r\nMessage-ID: <cron-1@example.org>\r\n\r\nJob done\r\n")

	msgs := f.conversationMessages()
	if len(msgs) != 1 {
		t.Fatalf("conversation = %v", msgs)
	}
	if _, errText := f.call(f.im.handleReplySend, map[string]any{"conversation_id": conversationID(t), "uid": msgs[0]["uid"], "body": "x"}); !strings.Contains(errText, "names no address to reply to") {
		t.Errorf("reply to a message without sender: %q", errText)
	}
	if n := len(f.smtp.got()); n != 0 {
		t.Errorf("nothing may be sent, deliveries = %d", n)
	}
}

func TestPrepareDraftRepeatedRecipientFields(t *testing.T) {
	raw := "To: a@example.org\r\nTo: b@example.org\r\nBcc: c@example.org\r\nBcc: d@example.org\r\nSubject: x\r\n\r\nBody\r\n"
	out, err := prepareDraftBytes([]byte(raw), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a@example.org", "b@example.org", "c@example.org", "d@example.org"}; !slices.Equal(out.recipients, want) {
		t.Errorf("recipients = %v, want %v", out.recipients, want)
	}
	if strings.Contains(string(out.transmit), "Bcc") {
		t.Errorf("no Bcc line may be transmitted:\n%s", out.transmit)
	}
}

func TestIMAPForwardChecksItsRecipients(t *testing.T) {
	f := newMailFixture(t, fixtureOptions{})
	f.seed("INBOX", threadMessage)

	if _, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{"conversation_id": conversationID(t), "to": "undisclosed-recipients:;"}); !strings.Contains(errText, "no recipient") {
		t.Errorf("forward to an empty group: %q", errText)
	}
	res, errText := f.call(f.im.handleCreateForwardDraft, map[string]any{"conversation_id": conversationID(t), "to": "Yvonne <y@example.org>"})
	if errText != "" || res["to"] != "Yvonne <y@example.org>" {
		t.Errorf("forward draft echoes its input as before: %v %s", res, errText)
	}
}

func TestIMAPSendWhenSentIsDrafts(t *testing.T) {
	// One mailbox: found as Drafts by its name, marked \Sent by the server.
	f := newMailFixture(t, fixtureOptions{
		specials:  map[string]string{"Drafts": specialUseSent},
		mailboxes: []string{"Drafts"},
	})
	f.seed("Drafts", "To: a@example.org\r\nSubject: x\r\nMessage-ID: <same@example.com>\r\n\r\nText\r\n", imaplib.DraftFlag)

	res, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<same@example.com>"})
	if errText != "" {
		t.Fatal(errText)
	}
	if res["sent_copy"] != "" || len(stringsOf(res["warnings"])) != 1 {
		t.Errorf("result = %v, want no copy and one warning", res)
	}
	if _, errText := f.call(f.im.handleSendDraft, map[string]any{"draft_id": "<same@example.com>"}); !strings.Contains(errText, "no draft") {
		t.Errorf("the draft must not be found again: %q", errText)
	}
	if n := len(f.smtp.got()); n != 1 {
		t.Errorf("deliveries = %d, want 1", n)
	}
}

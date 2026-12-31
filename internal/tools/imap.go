package tools

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

const (
	imapFetchLimit  = 200        // page size: newest messages read per list window / lookup page
	imapScanMax     = 5000       // max messages scanned (newest first) when locating a conversation
	imapBodyMaxSize = 256 * 1024 // max raw message size for body extraction
	imapTextMaxSize = 64 * 1024  // max extracted text body size
)

// DefaultIMAPInstructions provides guidance for LLMs using IMAP tools.
const DefaultIMAPInstructions = `IMAP mailbox with conversation threading. Conversations are grouped by subject.
Conversation IDs are stable as long as the subject doesn't change.
The tools work in the inbox unless folder names another folder (list_mailboxes shows them); a conversation ID is the same in every folder.
list_conversations reads a window of the newest 200 messages of the folder; page backwards with offset (0, 200, 400 …).
list_mailboxes reports messages/unseen per folder, so the number of pages can be computed.
get/archive/delete/move/reply/forward locate a conversation beyond the window (newest 5000 messages, thread completed via subject search).
Each tool call opens a fresh IMAP connection (no persistent session).
A uid belongs to the folder it was read in: pass that folder along with it.
archive_conversation and delete_conversation move messages to the Archive and Trash folders; move_conversation files them in any folder or brings them back. Nothing is deleted for good. create_folder and delete_folder manage the folders; delete_folder takes empty folders only. An account without an Archive or Trash folder gets one through create_folder.
get_conversation lists each message's attachments; get_attachment fetches one by the message's uid and the attachment's id.
Replies and forwards act on the message given by uid (from list_conversations/get_conversation); drafts default to the latest message. A reply goes to that message's Reply-To (shown as replyTo where it differs from the sender, else its sender); reply_all adds everyone else on its To and Cc.
create_draft writes a new message; a forward carries the original's attachments along. Files of your own go into attachments on every tool that writes mail.
Draft creation saves to the Drafts folder and returns a draft_id (the draft's Message-ID) — it does NOT send.`

// IMAPSendInstructions are appended to DefaultIMAPInstructions when the
// connection may send (allow_send with smtp_host).
const IMAPSendInstructions = `Sending is enabled: send_draft sends a draft by its draft_id; send_message, reply_send and forward_send compose and send in one step.
Sent mail cannot be recalled. sent=true means the SMTP server accepted the message — never send it again, even when warnings report that the Sent copy or the draft cleanup failed.`

var imapLog = logging.For("imap")

// IMAP wraps an IMAP mailbox as MCP tools with conversation threading.
type IMAP struct {
	host     string
	port     int
	user     string
	password string
	fromName string // display name in the From header
	domain   string // extracted from user for Message-ID generation
	dialer   Dialer
	smtp     *smtpSettings // nil: the connection does not send

	// tlsRoots replaces the system roots when verifying the IMAP and SMTP
	// servers. Only tests set it, to trust their own certificate.
	tlsRoots *x509.CertPool
	// withoutMove makes moves take the path of a server without MOVE. Only
	// tests set it: their server always offers the extension.
	withoutMove bool
}

// smtpSettings is the sending side of an IMAP connection.
type smtpSettings struct {
	host        string
	port        int
	implicitTLS bool // TLS from the first byte (port 465) instead of STARTTLS
	savesSent   bool // the server files submitted mail in Sent itself
}

// NewIMAP creates an IMAP connection from config.
func NewIMAP(conn config.Connection, dialer Dialer) (*IMAP, error) {
	if conn.Host == "" || conn.User == "" || conn.Password == "" {
		return nil, fmt.Errorf("imap: host, user, and password are required")
	}
	if err := config.ValidateIMAPSending(conn); err != nil {
		return nil, fmt.Errorf("imap: %w", err)
	}
	port := conn.Port
	if port == 0 {
		port = 993
	}

	// Extract domain from email for Message-ID generation (N6)
	domain := "mux.local"
	if idx := strings.LastIndex(conn.User, "@"); idx >= 0 {
		domain = conn.User[idx+1:]
	}

	im := &IMAP{
		host:     conn.Host,
		port:     port,
		user:     conn.User,
		password: conn.Password,
		fromName: strings.TrimSpace(conn.FromName),
		domain:   domain,
		dialer:   dialer,
	}
	if conn.SendEnabled() {
		smtpPort := conn.SMTPPort
		if smtpPort == 0 {
			smtpPort = config.DefaultSMTPPort
		}
		im.smtp = &smtpSettings{
			host:        conn.SMTPHost,
			port:        smtpPort,
			implicitTLS: smtpPort == config.ImplicitTLSSMTPPort,
			savesSent:   conn.SMTPSavesSent,
		}
	}
	return im, nil
}

// SendEnabled reports whether the connection registers its send tools.
func (im *IMAP) SendEnabled() bool {
	return im.smtp != nil
}

// tlsConfig verifies serverName against the system roots (or the test roots).
func (im *IMAP) tlsConfig(serverName string) *tls.Config {
	return &tls.Config{ServerName: serverName, RootCAs: im.tlsRoots}
}

// Tools returns the MCP tools for this IMAP connection. The send tools are
// registered only when the connection may send.
func (im *IMAP) Tools() []ToolDef {
	folder := mcp.WithString("folder", mcp.Description(folderArgDescription))
	tools := []ToolDef{
		{
			Tool: mcp.NewTool("list_conversations",
				mcp.WithDescription("List the conversations of a folder (default: the inbox), grouped by thread. Reads a window of the newest 200 messages (offset 0); page backwards with offset 200, 400, … until list_mailboxes' message count is reached. Returns conversations with latest message, participants, and message count."),
				mcp.WithNumber("limit", mcp.Description("Max conversations to return (default: 20)")),
				mcp.WithNumber("offset", mcp.Description("Skip this many of the newest messages before reading the 200-message window (default: 0). Counts messages, not conversations — a thread can appear on two adjacent pages.")),
				mcp.WithString("folder", mcp.Description("Folder to list, as list_mailboxes names it (default: the inbox)")),
			),
			Handler: im.handleListConversations,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("get_conversation",
				mcp.WithDescription("Get all messages of a conversation in one folder with their text. Each message carries its uid — valid in this folder only; pass the same folder with it to the other tools — and its attachments (id, filename, contentType, size as transferred); fetch one with get_attachment. A message whose text is missing, incomplete or longer than what is shown says so in contentError."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				folder,
			),
			Handler: im.handleGetConversation,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("search_messages",
				mcp.WithDescription("Search the messages of a folder (default: the inbox) by text. Results grouped by conversation, IDs consistent with list_conversations."),
				mcp.WithString("query", mcp.Required(), mcp.Description("Search text (searched in subject and body)")),
				mcp.WithNumber("limit", mcp.Description("Max conversations to return (default: 25)")),
				mcp.WithString("folder", mcp.Description("Folder to search, as list_mailboxes names it (default: the inbox)")),
			),
			Handler: im.handleSearchMessages,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_mailboxes",
				mcp.WithDescription("List all folders of the account with their message and unseen counts, their hierarchy delimiter and the attributes the server gives them (\\Drafts, \\Sent, \\Trash, \\Archive mark the folders with a role)."),
			),
			Handler: im.handleListMailboxes,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("list_attachments",
				mcp.WithDescription("List the attachments of a message: id, filename, content type, size as transferred, inline flag. get_conversation reports the same list per message."),
				mcp.WithNumber("uid", mcp.Required(), mcp.Description("UID of the message, from list_conversations (latestMessage.uid) or get_conversation in the same folder")),
				mcp.WithString("folder", mcp.Description("Folder the message lies in, as list_mailboxes names it (default: the inbox)")),
			),
			Handler: im.handleListAttachments,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("get_attachment",
				mcp.WithDescription("Get the content of an attachment. The bytes are stored as a blob you fetch from mux (fields blob, blobUrl, blobRef); images up to 5 MB also come back as image content to look at. With output_file the bytes go to that path instead — the way to hand a file to an agent that shares a folder with the machine running mux but cannot reach mux's loopback listener. A stdio instance without a blob store returns contentBytes as base64 unless output_file names a path — up to 6 MiB; a larger attachment needs output_file with a path there. The result's size is the file's, and message names the mail it came from (folder, subject, sender): a uid means something only in its folder."),
				mcp.WithNumber("uid", mcp.Required(), mcp.Description("UID of the message, from list_conversations (latestMessage.uid) or get_conversation")),
				mcp.WithString("attachment_id", mcp.Required(), mcp.Description("Attachment id from get_conversation or list_attachments (the part's number in the message, e.g. \"2\" or \"1.2\")")),
				mcp.WithString("folder", mcp.Description("Folder the message lies in, as list_mailboxes names it (default: the inbox)")),
				mcp.WithString("output_file", mcp.Description("Save the attachment instead of returning a blob: an absolute path on the machine running mux (~/ expands to the home directory) — it must not exist, missing directories are created — or \"blob\" for a blob you fetch from mux.")),
				// The tool reads the mailbox and changes nothing in it. With
				// output_file it writes a file whose content a mail's sender
				// chose; that file is recorded with the call (writeOutputFile).
				// It adds one and never overwrites, so it is not destructive.
				mcp.WithDestructiveHintAnnotation(false),
			),
			Handler: im.handleGetAttachment,
			Access:  AccessRead,
		},
		{
			Tool: mcp.NewTool("archive_conversation",
				mcp.WithDescription("Archive a conversation: move its messages to the Archive folder (on Gmail to All Mail; the result names the folder). An account without an Archive folder gets an error that says so — create one with create_folder; mail is never archived into Trash."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				folder,
			),
			Handler: im.handleArchiveConversation,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("delete_conversation",
				mcp.WithDescription("Delete a conversation: move its messages to the Trash folder (not permanent; move_conversation with source_folder brings them back)."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				folder,
			),
			Handler: im.handleDeleteConversation,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("move_conversation",
				mcp.WithDescription("Move the messages of a conversation from one folder to another (default source: the inbox). Use it to file mail or to bring it back from Trash or Archive. Into the Drafts folder only drafts are moved (messages flagged \\Draft)."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("folder", mcp.Required(), mcp.Description("Target folder, as list_mailboxes names it")),
				mcp.WithString("source_folder", mcp.Description("Folder to move from (default: the inbox)")),
				mcp.WithBoolean("create", mcp.Description("Create the target folder when it does not exist (default: false)")),
			),
			Handler: im.handleMoveConversation,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_folder",
				mcp.WithDescription("Create a folder and subscribe to it. A subfolder is written with the hierarchy delimiter list_mailboxes shows (Projects/2026, or INBOX.Projects on accounts that keep every folder below the inbox). A folder that already exists is reported as such, not as an error."),
				mcp.WithString("name", mcp.Required(), mcp.Description("Full name of the folder, as list_mailboxes would show it")),
				mcp.WithDestructiveHintAnnotation(false),
			),
			Handler: im.handleCreateFolder,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("delete_folder",
				mcp.WithDescription("Delete an empty folder. A folder that still holds messages or subfolders is refused — move the messages first (move_conversation, delete_conversation) —, and so are the inbox and the folders with a role (Drafts, Sent, Trash, Archive, and whatever the server marks as Junk, All, Flagged or Important): mux deletes no mail for good."),
				mcp.WithString("name", mcp.Required(), mcp.Description("Name of the folder, as list_mailboxes shows it")),
				mcp.WithDestructiveHintAnnotation(true),
			),
			Handler: im.handleDeleteFolder,
			Access:  AccessWrite,
		},
	}
	tools = append(tools, im.draftTools()...)
	if im.smtp != nil {
		tools = append(tools, im.sendTools()...)
	}
	return tools
}

// --- IMAP client helpers ---

// connect creates a new IMAP TLS connection, bound to ctx from the first byte
// on: when ctx ends, the connection is closed, which ends what the client is
// waiting for — the greeting, the answer to a command, the logout. go-imap
// takes no context, and without the binding a server that stops answering
// would hold a tool call for good. One wait the closed connection does not
// end: the go-ahead for a literal (awaited deals with it). The caller calls
// release once it is done with the connection; it closes it.
func (im *IMAP) connect(ctx context.Context) (c *imapclient.Client, release func(), err error) {
	addr := fmt.Sprintf("%s:%d", im.host, im.port)

	var rawConn net.Conn
	if im.dialer != nil {
		rawConn, err = im.dialer.DialContext(ctx, "tcp", addr)
	} else {
		d := &net.Dialer{}
		rawConn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	// go-imap sets a deadline on the connection before every command — to
	// clear it, as long as no timeout is configured — and gives the command
	// up when that fails. A connection through an SSH tunnel knows no
	// deadlines and says so with an error; nothing is lost by not having
	// them, since the context ends the connection.
	rawConn = deadlineTolerant{rawConn}
	stop := context.AfterFunc(ctx, func() { rawConn.Close() })
	release = func() {
		stop()
		rawConn.Close() // after the logout; a second Close is harmless
	}

	tlsConn := tls.Client(rawConn, im.tlsConfig(im.host))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		release()
		rawConn.Close()
		return nil, nil, fmt.Errorf("TLS handshake: %w", err)
	}

	c, err = imapclient.New(tlsConn)
	if err != nil {
		release()
		tlsConn.Close()
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return nil, nil, fmt.Errorf("waiting for the IMAP server's greeting: %w", err)
	}
	return c, release, nil
}

// logout ends the session politely, unless the connection is gone already.
// Then there is no one to say goodbye to — and where a call was given up
// with it (awaited), a goroutine of the library is still parked on it, which
// nothing else may write past.
func logout(c *imapclient.Client) {
	select {
	case <-c.LoggedOut():
	default:
		_ = c.Logout()
	}
}

// deadlineTolerant is a connection on which a deadline that cannot be set is
// not an error.
type deadlineTolerant struct{ net.Conn }

func (c deadlineTolerant) SetDeadline(t time.Time) error {
	_ = c.Conn.SetDeadline(t)
	return nil
}

func (c deadlineTolerant) SetReadDeadline(t time.Time) error {
	_ = c.Conn.SetReadDeadline(t)
	return nil
}

func (c deadlineTolerant) SetWriteDeadline(t time.Time) error {
	_ = c.Conn.SetWriteDeadline(t)
	return nil
}

// Verify connects and logs in, then logs out — the connection test's way to
// exercise exactly the dial/TLS/login path the live tools use (including the
// tunnel dialer when one was passed to NewIMAP). A connection that may send
// also signs in to its SMTP server, so a wrong host or a password that only
// works for IMAP shows up here and not on the first send.
func (im *IMAP) Verify(ctx context.Context) error {
	return im.session(ctx, func(*imapclient.Client) error {
		if im.smtp != nil {
			ctx, op := telemetry.StartMail(ctx, "smtp", im.smtp.host, im.smtp.port)
			sc, err := im.dialSMTP(ctx)
			if err != nil {
				op.End(err)
				return err
			}
			defer sc.close()
			_ = sc.Quit()
			op.End(nil)
		}
		return nil
	})
}

// withClient connects, logs in, runs fn, then logs out. The connection lives
// no longer than ctx (connect).
func (im *IMAP) withClient(ctx context.Context, fn func(*imapclient.Client) (*mcp.CallToolResult, error)) (*mcp.CallToolResult, error) {
	var (
		res   *mcp.CallToolResult
		fnErr error
	)
	err := im.session(ctx, func(c *imapclient.Client) error {
		res, fnErr = fn(c)
		return nil
	})
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return res, fnErr
}

// session connects, logs in, runs fn and logs out. It is the one place a
// session with the IMAP server begins and ends, so it is where the session is
// recorded: one operation per use, from the dial to the logout, failed when
// the server could not be reached or signed in to — or when fn failed.
func (im *IMAP) session(ctx context.Context, fn func(*imapclient.Client) error) (err error) {
	ctx, op := telemetry.StartMail(ctx, "imap", im.host, im.port)
	// Registered first, so it runs last: after the logout and the release.
	defer func() { op.End(err) }()

	c, release, err := im.connect(ctx)
	if err != nil {
		return fmt.Errorf("IMAP connect failed: %w", err)
	}
	defer release()
	defer logout(c)

	// A password outside ASCII travels as a literal (awaited).
	if _, err := awaited(c, func() (struct{}, error) { return struct{}{}, c.Login(im.user, im.password) }); err != nil {
		return fmt.Errorf("IMAP login failed: login as %s: %w", im.user, err)
	}
	return fn(c)
}

// awaited runs one call into go-imap that may have to send a literal — an
// APPEND, a SEARCH for text outside ASCII, a LOGIN with such a password —
// and returns when the call does, or when the connection is gone.
//
// It is needed for one wait. Before a literal goes out, go-imap waits for
// the server's go-ahead on a channel that only an answer from the server
// feeds. Closing the connection ends every other wait in the library; this
// one it does not, so a server that falls silent at that moment would hold
// the call for good, whatever its context says. The call therefore runs in a
// goroutine of its own, and awaited watches the connection, which ends with
// the context (connect). When it is gone and the call has not come back,
// awaited returns errConnectionGone and leaves the goroutine parked.
//
// After errConnectionGone the client must not be used again: the parked
// goroutine is still inside it. logout knows; callers that go on working
// after a failed step ask connectionGone first.
func awaited[T any](c *imapclient.Client, call func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		// This goroutine is not the tool call's: a panic in it would end
		// the process, past the recovery every tool call runs under.
		defer func() {
			if r := recover(); r != nil {
				imapLog.Error("panic in a call to the IMAP library", "panic", redact.Text(fmt.Sprint(r), 300), "stack", string(debug.Stack()))
				var zero T
				done <- outcome{zero, fmt.Errorf("internal error in the IMAP library: %v", r)}
			}
		}()
		value, err := call()
		done <- outcome{value, err}
	}()
	select {
	case o := <-done:
		return o.value, o.err
	case <-c.LoggedOut():
	}
	select {
	case o := <-done: // it had finished just as the connection went
		return o.value, o.err
	case <-time.After(awaitGrace):
		var zero T
		return zero, errConnectionGone
	}
}

// awaitGrace is how long awaited gives a call to notice that its connection
// is gone: a call that was waiting for an answer returns at once with the
// connection's error, and that error is the better one to report.
const awaitGrace = time.Second

// errConnectionGone marks a call given up because its connection ended
// before the server answered.
var errConnectionGone = errors.New("the connection ended before the server answered")

// connectionGone reports whether the client's connection has ended.
func connectionGone(c *imapclient.Client) bool {
	select {
	case <-c.LoggedOut():
		return true
	default:
		return false
	}
}

// envelopeWindow computes the sequence-number range of one page of the newest
// messages: offset skips the newest messages, limit is the page size. ok is false
// when the page lies beyond the mailbox (or the mailbox is empty).
func envelopeWindow(total, offset, limit uint32) (from, to uint32, ok bool) {
	if total == 0 || limit == 0 || offset >= total {
		return 0, 0, false
	}
	to = total - offset
	from = 1
	if to > limit {
		from = to - limit + 1
	}
	return from, to, true
}

// fetchEnvelopes fetches the newest N messages from the given mailbox.
func fetchEnvelopes(c *imapclient.Client, mailbox string, limit uint32) ([]*imaplib.Message, error) {
	msgs, _, err := fetchEnvelopesWindow(c, mailbox, 0, limit)
	return msgs, err
}

// fetchEnvelopesWindow fetches one page of envelopes (see envelopeWindow) and
// returns the mailbox's total message count alongside, so callers can page.
func fetchEnvelopesWindow(c *imapclient.Client, mailbox string, offset, limit uint32) ([]*imaplib.Message, uint32, error) {
	mbox, err := c.Select(mailbox, true)
	if err != nil {
		return nil, 0, fmt.Errorf("SELECT %s: %w", mailbox, err)
	}
	from, to, ok := envelopeWindow(mbox.Messages, offset, limit)
	if !ok {
		return nil, mbox.Messages, nil
	}

	seqSet := new(imaplib.SeqSet)
	seqSet.AddRange(from, to)

	msgs, err := fetchEnvelopeSet(c, seqSet, false)
	return msgs, mbox.Messages, err
}

// fetchEnvelopesByUID fetches envelopes for the given UIDs of the selected mailbox.
func fetchEnvelopesByUID(c *imapclient.Client, uids []uint32) ([]*imaplib.Message, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	seqSet := new(imaplib.SeqSet)
	seqSet.AddNum(uids...)
	return fetchEnvelopeSet(c, seqSet, true)
}

func fetchEnvelopeSet(c *imapclient.Client, seqSet *imaplib.SeqSet, byUID bool) ([]*imaplib.Message, error) {
	items := []imaplib.FetchItem{imaplib.FetchEnvelope, imaplib.FetchUid, imaplib.FetchFlags}

	messages := make(chan *imaplib.Message, 100)
	done := make(chan error, 1)
	go func() {
		if byUID {
			done <- c.UidFetch(seqSet, items, messages)
		} else {
			done <- c.Fetch(seqSet, items, messages)
		}
	}()

	var result []*imaplib.Message
	for msg := range messages {
		result = append(result, msg)
	}
	if err := <-done; err != nil {
		return nil, fmt.Errorf("FETCH: %w", err)
	}

	return result, nil
}

// fetchBodies fetches full messages by UID and extracts their text (B4: MIME
// decoding) — the way for a message whose structure the server does not
// report. cut names the messages whose text does not reach its end.
func fetchBodies(c *imapclient.Client, uids []uint32) (bodies map[uint32]string, cut map[uint32]bool, err error) {
	if len(uids) == 0 {
		return nil, nil, nil
	}

	seqSet := new(imaplib.SeqSet)
	for _, uid := range uids {
		seqSet.AddNum(uid)
	}

	// Fetch the entire message for MIME parsing (not just TEXT specifier)
	section := &imaplib.BodySectionName{Peek: true}

	messages := make(chan *imaplib.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seqSet, []imaplib.FetchItem{section.FetchItem(), imaplib.FetchUid}, messages)
	}()

	bodies = make(map[uint32]string)
	cut = make(map[uint32]bool)
	for msg := range messages {
		if body := msg.GetBody(section); body != nil {
			text, wasCut := extractText(body)
			if text != "" {
				bodies[msg.Uid] = text
				cut[msg.Uid] = wasCut
			}
		}
	}
	if err := <-done; err != nil {
		return bodies, cut, fmt.Errorf("UID FETCH bodies: %w", err)
	}

	return bodies, cut, nil
}

// extractTextFromMessage parses an RFC822 message and extracts the text/plain body.
// Handles multipart MIME messages and content-transfer-encoding.
func extractTextFromMessage(r io.Reader) string {
	text, _ := extractText(r)
	return text
}

// extractText is extractTextFromMessage with the word on its limits: cut
// reports that the text does not reach its end — the message was longer
// than the imapBodyMaxSize read of it, or its text longer than the
// imapTextMaxSize kept.
func extractText(r io.Reader) (text string, cut bool) {
	// Buffer the entire message first so we can fall back to raw content on parse failure.
	raw, err := io.ReadAll(io.LimitReader(r, imapBodyMaxSize+1))
	if err != nil || len(raw) == 0 {
		return "", false
	}
	truncated := len(raw) > imapBodyMaxSize
	if truncated {
		raw = raw[:imapBodyMaxSize]
	}

	msg, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		// Not a valid RFC822 message — return raw content as fallback
		if len(raw) > imapTextMaxSize {
			return string(raw[:imapTextMaxSize]), true
		}
		return string(raw), truncated
	}

	ct := msg.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	mediaType, params, _ := mime.ParseMediaType(ct)

	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary != "" {
			if text, cut := extractFromMultipart(msg.Body, boundary); text != "" {
				return text, cut
			}
		}
		// Multipart but no text part found — return empty
		return "", false
	}

	// Single-part message
	encoding := msg.Header.Get("Content-Transfer-Encoding")
	data, partCut := readTextLimited(decodeTransferEncoding(msg.Body, encoding))
	cut = partCut || truncated
	if cut {
		data = withoutCutRune(data)
	}
	text = decodeCharset(data, params["charset"])
	if mediaType == "text/html" {
		text = stripHTMLTags(text)
	}
	return text, cut
}

// readTextLimited reads a text part up to imapTextMaxSize. cut reports that
// the part goes on — past the limit, or past the end of what was read of the
// message (the reader then fails before the part's end).
func readTextLimited(r io.Reader) (data []byte, cut bool) {
	data, err := io.ReadAll(io.LimitReader(r, imapTextMaxSize+1))
	if len(data) > imapTextMaxSize {
		return data[:imapTextMaxSize], true
	}
	return data, err != nil
}

// extractFromMultipart walks MIME parts to find text/plain content.
func extractFromMultipart(r io.Reader, boundary string) (text string, cut bool) {
	mr := multipart.NewReader(r, boundary)
	var (
		htmlFallback string
		htmlCut      bool
	)

	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}

		ct := part.Header.Get("Content-Type")
		if ct == "" {
			ct = "text/plain"
		}
		mediaType, params, _ := mime.ParseMediaType(ct)

		if strings.HasPrefix(mediaType, "multipart/") {
			// Nested multipart
			if b := params["boundary"]; b != "" {
				if text, cut := extractFromMultipart(part, b); text != "" {
					return text, cut
				}
			}
			continue
		}

		if mediaType == "text/plain" {
			encoding := part.Header.Get("Content-Transfer-Encoding")
			data, cut := readTextLimited(decodeTransferEncoding(part, encoding))
			if cut {
				data = withoutCutRune(data)
			}
			return decodeCharset(data, params["charset"]), cut
		}

		if mediaType == "text/html" && htmlFallback == "" {
			encoding := part.Header.Get("Content-Transfer-Encoding")
			data, cut := readTextLimited(decodeTransferEncoding(part, encoding))
			if cut {
				data = withoutCutRune(data)
			}
			htmlFallback, htmlCut = stripHTMLTags(decodeCharset(data, params["charset"])), cut
		}
	}

	return htmlFallback, htmlCut
}

// decodeTransferEncoding wraps a reader with content-transfer-encoding decoding.
func decodeTransferEncoding(r io.Reader, encoding string) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	default:
		return r // 7bit, 8bit, binary — pass through
	}
}

// stripHTMLTags reduces HTML to the text a reader would see: tags are
// dropped, and with them what <script> and <style> enclose — code and
// styling, which a mail may also use to hide text from the eye but not from
// whoever reads the source —, and character references (&amp;, &#228;) are
// resolved.
func stripHTMLTags(s string) string {
	var b strings.Builder
	for {
		open := strings.IndexByte(s, '<')
		if open < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:open])
		closing := strings.IndexByte(s[open:], '>')
		if closing < 0 {
			break // an unfinished tag ends the text
		}
		name := s[open+1 : open+closing]
		s = s[open+closing+1:]
		if i := strings.IndexAny(name, " \t\r\n/"); i >= 0 {
			name = name[:i]
		}
		// EqualFold on these ASCII names matches no other letters; lowering
		// the tag first would ("İ" lowers to "i").
		isScript, isStyle := strings.EqualFold(name, "script"), strings.EqualFold(name, "style")
		if isScript || isStyle {
			name = "script"
			if isStyle {
				name = "style"
			}
			// Up to the element's own end tag, whatever stands in between —
			// a "<" in a script is not a tag.
			end := indexEndTag(s, name)
			if end < 0 {
				break
			}
			s = s[end:]
		}
	}
	return strings.TrimSpace(html.UnescapeString(b.String()))
}

// indexEndTag finds the end tag of the element name ("</name", in any case)
// in s. The comparison is made on s itself: lowering s first would move the
// positions, since some letters change their length in bytes with their
// case.
func indexEndTag(s, name string) int {
	for from := 0; ; {
		i := strings.Index(s[from:], "</")
		if i < 0 {
			return -1
		}
		at := from + i
		if rest := s[at+2:]; len(rest) >= len(name) && strings.EqualFold(rest[:len(name)], name) {
			// The name has to end there: "</scripts>" is not the end tag.
			if after := rest[len(name):]; after == "" || strings.ContainsRune(" \t\r\n/>", rune(after[0])) {
				return at
			}
		}
		from = at + 2
	}
}

// --- Threading ---

type imapMsg struct {
	UID       uint32
	MessageID string
	InReplyTo string
	Subject   string
	From      string
	FromName  string
	ReplyTo   []string
	To        []string
	CC        []string
	Date      time.Time
	Flags     []string
}

func msgsFromIMAP(messages []*imaplib.Message) []imapMsg {
	var result []imapMsg
	for _, msg := range messages {
		if msg.Envelope == nil {
			continue
		}
		env := msg.Envelope
		m := imapMsg{
			UID:       msg.Uid,
			MessageID: normalizeMessageID(env.MessageId),
			InReplyTo: normalizeMessageID(env.InReplyTo),
			Subject:   strings.TrimSpace(env.Subject), // a folded field may arrive with its fold's space
			Date:      env.Date,
			Flags:     msg.Flags,
		}
		if len(env.From) > 0 {
			m.From = addrString(env.From[0])
			m.FromName = env.From[0].PersonalName
		}
		for _, a := range env.ReplyTo {
			if s := addrString(a); s != "" {
				m.ReplyTo = append(m.ReplyTo, s)
			}
		}
		for _, a := range env.To {
			if s := addrString(a); s != "" {
				m.To = append(m.To, s)
			}
		}
		for _, a := range env.Cc {
			if s := addrString(a); s != "" {
				m.CC = append(m.CC, s)
			}
		}
		result = append(result, m)
	}
	return result
}

// normalizeMessageID ensures angle brackets on Message-IDs for consistent hashing (N22).
func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if !strings.HasPrefix(id, "<") {
		id = "<" + id
	}
	if !strings.HasSuffix(id, ">") {
		id = id + ">"
	}
	return id
}

// addrString formats an IMAP address as "user@host". Returns "" for invalid addresses (N5).
func addrString(a *imaplib.Address) string {
	if a == nil || a.MailboxName == "" || a.HostName == "" {
		return ""
	}
	return a.MailboxName + "@" + a.HostName
}

// threadMessages groups messages into conversations using normalized subject (C6: stable IDs).
// Within each conversation, messages are ordered chronologically.
func threadMessages(msgs []imapMsg) map[string][]imapMsg {
	// Group by normalized subject — this produces stable conversation IDs
	// regardless of which messages are in the fetch window.
	groups := make(map[string][]imapMsg)
	for _, m := range msgs {
		convID := makeConversationID(normalizeSubject(m.Subject))
		groups[convID] = append(groups[convID], m)
	}

	// Sort each group chronologically
	for convID := range groups {
		sort.Slice(groups[convID], func(i, j int) bool {
			return groups[convID][i].Date.Before(groups[convID][j].Date)
		})
	}

	return groups
}

func makeConversationID(normalizedSubject string) string {
	h := sha256.Sum256([]byte(normalizedSubject))
	return hex.EncodeToString(h[:8]) // 16 hex chars
}

// normalizeSubject strips reply/forward prefixes for consistent grouping (N4: German prefixes).
func normalizeSubject(s string) string {
	s = strings.TrimSpace(s)
	for {
		lower := strings.ToLower(s)
		changed := false
		for _, prefix := range []string{
			"re:", "fw:", "fwd:", "aw:", "wg:", "sv:", "betr.:",
			"re[", "fw[", "aw[", // "Re[2]:" style
		} {
			if strings.HasPrefix(lower, prefix) {
				// Find end of prefix (skip past any [...] suffix)
				cut := len(prefix)
				rest := s[cut:]
				if strings.HasPrefix(prefix, "re[") || strings.HasPrefix(prefix, "fw[") || strings.HasPrefix(prefix, "aw[") {
					if idx := strings.Index(rest, "]:"); idx >= 0 {
						cut += idx + 2
					}
				}
				s = strings.TrimSpace(s[cut:])
				changed = true
				break
			}
		}
		if !changed {
			break
		}
	}
	return s
}

// --- Conversation data models ---

type imapConversation struct {
	ConversationID string           `json:"conversationId"`
	Subject        string           `json:"subject"`
	MessageCount   int              `json:"messageCount"`
	MessageUIDs    []uint32         `json:"messageUids"`
	Participants   []string         `json:"participants"`
	LatestMessage  imapMessageBrief `json:"latestMessage"`
	IsRead         bool             `json:"isRead"`
	IsFlagged      bool             `json:"isFlagged"`
}

type imapMessageBrief struct {
	UID        uint32   `json:"uid"`
	Sender     string   `json:"sender"`
	SenderName string   `json:"senderName"`
	ReplyTo    []string `json:"replyTo,omitempty"` // only where it differs from the sender
	To         []string `json:"to"`
	CC         []string `json:"cc,omitempty"`
	Date       string   `json:"date"`
	Subject    string   `json:"subject"`
}

type imapMessageFull struct {
	UID        uint32   `json:"uid"`
	Sender     string   `json:"sender"`
	SenderName string   `json:"senderName"`
	ReplyTo    []string `json:"replyTo,omitempty"` // only where it differs from the sender
	To         []string `json:"to"`
	CC         []string `json:"cc,omitempty"`
	Date       string   `json:"date"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	IsRead     bool     `json:"isRead"`
	IsFlagged  bool     `json:"isFlagged"`
	// Attachments are the parts of the message that are not its text;
	// get_attachment fetches one by the message's UID and the entry's ID.
	Attachments []imapAttachmentInfo `json:"attachments,omitempty"`
	// ContentError says that body and attachments are missing because they
	// could not be fetched, not because the message has none.
	ContentError string `json:"contentError,omitempty"`
}

func buildConversations(groups map[string][]imapMsg, limit int) []imapConversation {
	type entry struct {
		convID string
		latest time.Time
	}
	var entries []entry
	for convID, msgs := range groups {
		latest := msgs[len(msgs)-1].Date
		entries = append(entries, entry{convID, latest})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].latest.After(entries[j].latest)
	})

	result := []imapConversation{} // an empty folder is an empty list, not null
	for _, e := range entries {
		if len(result) >= limit {
			break
		}
		msgs := groups[e.convID]
		latest := msgs[len(msgs)-1]

		pSet := make(map[string]bool)
		allRead := true
		anyFlagged := false
		uids := make([]uint32, len(msgs))

		for i, m := range msgs {
			uids[i] = m.UID
			if m.From != "" {
				pSet[m.From] = true
			}
			for _, to := range m.To {
				pSet[to] = true
			}
			if !hasFlag(m.Flags, imaplib.SeenFlag) {
				allRead = false
			}
			if hasFlag(m.Flags, imaplib.FlaggedFlag) {
				anyFlagged = true
			}
		}

		participants := make([]string, 0, len(pSet))
		for p := range pSet {
			participants = append(participants, p)
		}
		sort.Strings(participants)

		result = append(result, imapConversation{
			ConversationID: e.convID,
			Subject:        msgs[0].Subject,
			MessageCount:   len(msgs),
			MessageUIDs:    uids,
			Participants:   participants,
			LatestMessage: imapMessageBrief{
				UID:        latest.UID,
				Sender:     latest.From,
				SenderName: latest.FromName,
				ReplyTo:    distinctReplyTo(latest),
				To:         latest.To,
				CC:         latest.CC,
				Date:       latest.Date.Format(time.RFC3339),
				Subject:    latest.Subject,
			},
			IsRead:    allRead,
			IsFlagged: anyFlagged,
		})
	}

	return result
}

func hasFlag(flags []string, flag string) bool {
	for _, f := range flags {
		if strings.EqualFold(f, flag) {
			return true
		}
	}
	return false
}

// --- Handlers ---

func (im *IMAP) handleListConversations(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit := 20
	if v, ok := req.GetArguments()["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	var offset uint32
	if v, ok := req.GetArguments()["offset"].(float64); ok && v > 0 {
		offset = uint32(v)
	}

	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		mailbox, err := sourceFolder(c, folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		rawMsgs, _, err := fetchEnvelopesWindow(c, mailbox, offset, imapFetchLimit)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		msgs := msgsFromIMAP(rawMsgs)
		groups := threadMessages(msgs)
		conversations := buildConversations(groups, limit)

		return imapJSONResult(conversations)
	})
}

func (im *IMAP) handleGetConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		mailbox, err := sourceFolder(c, folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		thread, err := im.findConversation(c, mailbox, convID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		uids := make([]uint32, len(thread))
		for i, m := range thread {
			uids[i] = m.UID
		}
		contents, err := fetchContents(c, uids)
		if err != nil {
			im.logger().WarnContext(ctx, "body fetch partially failed", logging.Err(err))
		}

		var fullMsgs []imapMessageFull
		cut := 0
		for _, m := range thread {
			content, fetched := contents[m.UID]
			if content.cut {
				cut++
			}
			// Said in the result: an empty or shortened body would read
			// as what the message says.
			contentError := content.incomplete
			if !fetched {
				contentError = "the text and the attachments of this message could not be read"
				if err != nil {
					contentError += ": " + err.Error()
				}
			}
			fullMsgs = append(fullMsgs, imapMessageFull{
				ContentError: contentError,
				UID:          m.UID,
				Sender:       m.From,
				SenderName:   m.FromName,
				ReplyTo:      distinctReplyTo(m),
				To:           m.To,
				CC:           m.CC,
				Date:         m.Date.Format(time.RFC3339),
				Subject:      m.Subject,
				Body:         content.text,
				IsRead:       hasFlag(m.Flags, imaplib.SeenFlag),
				IsFlagged:    hasFlag(m.Flags, imaplib.FlaggedFlag),
				Attachments:  content.attachments,
			})
		}
		if cut > 0 {
			// Each of them says so in its contentError.
			telemetry.Truncated(ctx, fmt.Sprintf("text of %d message(s) at %d KiB or %d text parts", cut, imapTextMaxSize>>10, imapMaxTextParts))
		}

		return imapJSONResult(fullMsgs)
	})
}

// handleSearchMessages searches messages and groups results by conversation (C7: consistent IDs).
// Fetches all recent messages for threading, then filters to conversations containing search hits.
func (im *IMAP) handleSearchMessages(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, _ := req.RequireString("query")
	if query == "" {
		return mcp.NewToolResultError("query is required"), nil
	}
	limit := 25
	if v, ok := req.GetArguments()["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}

	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		mailbox, err := sourceFolder(c, folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// The newest window is threaded completely (consistent with list_conversations);
		// matches older than the window are fetched by UID and threaded among themselves.
		rawMsgs, err := fetchEnvelopes(c, mailbox, imapFetchLimit)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// SEARCH runs server-side over the whole mailbox.
		criteria := imaplib.NewSearchCriteria()
		criteria.Text = []string{query}
		matchedUIDs, err := awaited(c, func() ([]uint32, error) { return c.UidSearch(criteria) })
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("SEARCH failed: %v", err)), nil
		}
		if len(matchedUIDs) == 0 {
			return imapJSONResult([]imapConversation{})
		}
		if len(matchedUIDs) > imapScanMax {
			matchedUIDs = matchedUIDs[len(matchedUIDs)-imapScanMax:] // UIDs ascend with age: keep the newest
		}

		matchSet := make(map[uint32]bool, len(matchedUIDs))
		for _, uid := range matchedUIDs {
			matchSet[uid] = true
		}
		inWindow := make(map[uint32]bool, len(rawMsgs))
		for _, m := range rawMsgs {
			inWindow[m.Uid] = true
		}
		var older []uint32
		for _, uid := range matchedUIDs {
			if !inWindow[uid] {
				older = append(older, uid)
			}
		}
		if len(older) > 0 {
			olderMsgs, err := fetchEnvelopesByUID(c, older)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			rawMsgs = append(rawMsgs, olderMsgs...)
		}

		// Thread everything, then keep conversations with at least one match
		msgs := msgsFromIMAP(rawMsgs)
		groups := threadMessages(msgs)

		matchedGroups := make(map[string][]imapMsg)
		for convID, thread := range groups {
			for _, m := range thread {
				if matchSet[m.UID] {
					matchedGroups[convID] = thread
					break
				}
			}
		}

		conversations := buildConversations(matchedGroups, limit)
		return imapJSONResult(conversations)
	})
}

func (im *IMAP) handleListMailboxes(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		var result []map[string]any
		for _, mbox := range boxes.boxes {
			entry := map[string]any{
				"name":       mbox.Name,
				"delimiter":  string(mbox.Delimiter),
				"attributes": mbox.Attributes,
			}
			if !hasFlag(mbox.Attributes, imaplib.NoSelectAttr) {
				// STATUS is cheap and lets callers size their paging (messages / 200 windows).
				if st, err := c.Status(mbox.Name, []imaplib.StatusItem{imaplib.StatusMessages, imaplib.StatusUnseen}); err == nil {
					entry["messages"] = st.Messages
					entry["unseen"] = st.Unseen
				} else {
					entry["statusError"] = err.Error()
				}
			}
			result = append(result, entry)
		}

		return imapJSONResult(result)
	})
}

// --- Shared helpers ---

// findConversation locates a conversation anywhere in the newest imapScanMax
// messages of a mailbox: it scans page by page (newest first) until the thread
// appears, then completes the thread with a server-side subject search, so
// messages of the same conversation older than that page are included too.
// The mailbox is left selected read-only.
func (im *IMAP) findConversation(c *imapclient.Client, mailbox, convID string) ([]imapMsg, error) {
	var (
		thread []imapMsg
		total  uint32
	)
	for offset := uint32(0); ; offset += imapFetchLimit {
		rawMsgs, mboxTotal, err := fetchEnvelopesWindow(c, mailbox, offset, imapFetchLimit)
		if err != nil {
			return nil, err
		}
		total = mboxTotal
		if len(rawMsgs) == 0 {
			break
		}
		if t, ok := threadMessages(msgsFromIMAP(rawMsgs))[convID]; ok {
			thread = t
			break
		}
		next := offset + imapFetchLimit
		if next >= total || next >= imapScanMax {
			break
		}
	}
	if len(thread) == 0 {
		scanned := total
		if scanned > imapScanMax {
			scanned = imapScanMax
		}
		hint := ""
		if mailbox == inboxName {
			hint = " — a conversation in another folder needs that folder named"
		}
		return nil, fmt.Errorf("conversation %s not found in the newest %d messages of %s%s", convID, scanned, mailbox, hint)
	}

	// SEARCH SUBJECT is a case-insensitive substring match, so the normalized subject
	// finds every Re:/Fwd: variant on any page; re-threading keeps only the messages
	// whose conversation ID matches.
	if core := normalizeSubject(thread[0].Subject); core != "" {
		criteria := imaplib.NewSearchCriteria()
		criteria.Header.Add("Subject", core)
		uids, err := awaited(c, func() ([]uint32, error) { return c.UidSearch(criteria) })
		if errors.Is(err, errConnectionGone) {
			return nil, fmt.Errorf("completing conversation %s: %w", convID, err)
		}
		if err == nil && len(uids) > len(thread) {
			if len(uids) > imapScanMax {
				uids = uids[len(uids)-imapScanMax:]
			}
			if raw, err := fetchEnvelopesByUID(c, uids); err == nil {
				if full, ok := threadMessages(msgsFromIMAP(raw))[convID]; ok && len(full) > len(thread) {
					thread = full
				}
			}
		}
	}
	return thread, nil
}

func imapJSONResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("JSON marshal error: %v", err)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

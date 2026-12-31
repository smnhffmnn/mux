package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// smtpIdleTimeout ends an SMTP session in which nothing moves: no byte read
// or written for this long. It is no bound on the session as a whole — a
// large message on a slow line takes as long as it takes, as long as it
// keeps moving.
var smtpIdleTimeout = 2 * time.Minute // a variable for the tests, which cannot wait that long

// sentMeansDone closes every send tool's description: the rule must reach the
// agent also when the connection's own instructions replace the defaults.
const sentMeansDone = "sent=true means the SMTP server accepted the message — never send it again, even when warnings report that the Sent copy or the draft cleanup failed."

// draftsBeingSent holds the drafts a send_draft call is working on, by
// account and Message-ID.
var draftsBeingSent sync.Map

// sendTools are registered only on connections that may send.
func (im *IMAP) sendTools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("send_draft",
				mcp.WithDescription("Send a draft from the Drafts folder over SMTP. The email goes out immediately and cannot be recalled. Recipients are the draft's To, Cc and Bcc; Bcc is not transmitted. Only a message flagged \\Draft is sent — what a mail client or a draft tool stored there, not mail that was moved into the folder. The draft is held in memory while it is sent. On success the draft is removed and a copy is stored in Sent. "+sentMeansDone),
				mcp.WithString("draft_id", mcp.Required(), mcp.Description("Message-ID of the draft, as returned by create_draft, create_reply_draft or create_forward_draft")),
				mcp.WithDestructiveHintAnnotation(true),
				mcp.WithOpenWorldHintAnnotation(true),
			),
			Handler: im.handleSendDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("send_message",
				mcp.WithDescription("Write a new message — one that answers no other — and send it immediately over SMTP, optionally with attachments — no draft, cannot be recalled. Bcc recipients receive the message without being named in it. A copy is stored in Sent. "+sentMeansDone),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("subject", mcp.Required(), mcp.Description("Subject")),
				mcp.WithString("body", mcp.Required(), mcp.Description("Message text (plain text)")),
				mcp.WithString("cc", mcp.Description("Cc recipient(s), comma-separated")),
				mcp.WithString("bcc", mcp.Description("Bcc recipient(s), comma-separated")),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithOpenWorldHintAnnotation(true),
			),
			Handler: im.handleSendMessage,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("reply_send",
				mcp.WithDescription("Reply to a message of an IMAP conversation and send the reply immediately over SMTP, optionally with attachments — no draft, cannot be recalled. The reply goes to that message's Reply-To (its sender when it has none); a copy is stored in Sent. "+sentMeansDone),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithNumber("uid", mcp.Required(), mcp.Description(uidDescription)),
				mcp.WithString("body", mcp.Required(), mcp.Description("Reply text (plain text)")),
				mcp.WithBoolean("reply_all", mcp.Description("Also address everyone else on the message's To and Cc, except this account (default: false)")),
				mcp.WithString("folder", mcp.Description(folderArgDescription)),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithOpenWorldHintAnnotation(true),
			),
			Handler: im.handleReplySend,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("forward_send",
				mcp.WithDescription("Forward a message of an IMAP conversation and send it immediately over SMTP — no draft, cannot be recalled. "+forwardDescription+" A copy is stored in Sent. "+sentMeansDone),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithNumber("uid", mcp.Required(), mcp.Description(uidDescription)),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("body", mcp.Description("Optional comment to include above the forwarded message")),
				mcp.WithString("cc", mcp.Description("Cc recipient(s), comma-separated")),
				mcp.WithString("bcc", mcp.Description("Bcc recipient(s), comma-separated")),
				mcp.WithBoolean("include_attachments", mcp.Description("Attach the forwarded message's attachments (default: true)")),
				mcp.WithBoolean("as_attachment", mcp.Description("Attach the forwarded message itself as an .eml file instead of quoting it (default: false)")),
				mcp.WithString("folder", mcp.Description(folderArgDescription)),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithOpenWorldHintAnnotation(true),
			),
			Handler: im.handleForwardSend,
			Access:  AccessWrite,
		},
	}
}

// imapSendToolNames are the registered names of the send tools of the
// connection connName, whether or not they are registered right now.
func imapSendToolNames(connName string) []string {
	var names []string
	for _, td := range (&IMAP{}).sendTools() {
		names = append(names, config.SanitizeToolName(connName+"_"+td.Tool.Name))
	}
	return names
}

// --- Handlers ---

func (im *IMAP) handleSendDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	draftID := normalizeMessageID(req.GetString("draft_id", ""))
	if draftID == "" {
		return mcp.NewToolResultError("draft_id is required"), nil
	}

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		folder := boxes.drafts()
		if folder == "" {
			return mcp.NewToolResultError(noRoleFolder("Drafts", specialUseDrafts, draftsFolderNames)), nil
		}
		if _, err := c.Select(folder, false); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("SELECT %s: %v", folder, err)), nil
		}

		// One send of a draft at a time. The draft is flagged as sent only
		// once the server has taken it; a second call arriving while a large
		// one is still on its way would find it unflagged and send it again.
		inFlight := im.user + "\x00" + draftID
		if _, busy := draftsBeingSent.LoadOrStore(inFlight, struct{}{}); busy {
			return mcp.NewToolResultError(fmt.Sprintf("draft %s is being sent by another call right now — wait for its result instead of sending again", draftID)), nil
		}
		defer draftsBeingSent.Delete(inFlight)

		uid, raw, err := fetchDraft(c, draftID)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("%v in %s", err, folder)), nil
		}
		draft, out, err := prepareDraftForSending(raw, time.Now())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		draft.id = draftID
		if err := im.submit(ctx, out.recipients, draft, out.transmitHead); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		im.logSent(ctx, draft.id, out.recipients)

		// Sent from here on: what fails now is reported as a warning, never as
		// an error an agent might answer by sending again. The draft is flagged
		// \Deleted first — fetchDraft skips flagged drafts, so even a call that
		// hangs in the steps below cannot be retried into a second send.
		var warnings []string
		seqSet := new(imaplib.SeqSet)
		seqSet.AddNum(uid)
		flagged := flagDeleted(c, seqSet)
		if flagged != nil {
			warnings = append(warnings, fmt.Sprintf("sent, but flagging the draft in %s failed: %v — it is still there", folder, flagged))
		}
		sentCopy, warning := im.saveSentCopy(c, draft, out.sentHead)
		if warning != "" {
			warnings = append(warnings, warning)
		}
		switch {
		case flagged != nil:
		case connectionGone(c):
			// The Sent copy was given up with the connection; the client
			// must not be used again.
			warnings = append(warnings, fmt.Sprintf("sent, but the connection ended before the draft was removed from %s — it is flagged \\Deleted", folder))
		default:
			// Asked only now: whatever else is marked for deletion in
			// Drafts at this moment is another client's, and stays
			// (expungeUIDs leaves the draft itself out of that list).
			others, err := otherDeleted(c)
			if err == nil {
				err = im.expungeUIDs(c, seqSet, others)
			}
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("sent, but removing the draft from %s failed: %v — it is flagged \\Deleted", folder, err))
			}
		}

		return imapJSONResult(map[string]any{
			"sent":       true,
			"draft_id":   draftID,
			"recipients": out.recipients,
			"sent_copy":  sentCopy,
			"warnings":   warnings,
		})
	})
}

func (im *IMAP) handleSendMessage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	m, err := prepareNew(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		return im.sendComposed(ctx, c, m)
	})
}

func (im *IMAP) handleReplySend(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	body, _ := req.RequireString("body")
	if convID == "" || body == "" {
		return mcp.NewToolResultError("conversation_id and body are required"), nil
	}
	replyAll := req.GetBool("reply_all", false)
	uid, err := uidArg(req, true)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	files, err := parseIMAPAttachments(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		mailbox, err := sourceFolder(c, folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		m, err := im.prepareReply(c, mailbox, convID, body, replyAll, uid)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		m.addFiles(files)
		return im.sendComposed(ctx, c, m)
	})
}

func (im *IMAP) handleForwardSend(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	f, err := forwardRequestArgs(req, true)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	files, err := parseIMAPAttachments(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		if f.mailbox, err = sourceFolder(c, folderArg); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		m, err := im.prepareForward(c, f)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		m.addFiles(files)
		return im.sendComposed(ctx, c, m)
	})
}

// sendComposed encodes m, submits it and stores the Sent copy. The blobs of
// its files are used up once the server has accepted the message.
func (im *IMAP) sendComposed(ctx context.Context, c *imapclient.Client, m outgoingMail) (*mcp.CallToolResult, error) {
	enc := im.compose(m)
	// The envelope is what the caller addressed, not what a parser makes of
	// the header mux just wrote: the two cannot drift apart.
	recipients := m.recipients()
	out := sendHeads(enc.head, time.Now())
	// Before the transfer, so the line is there however it ends.
	im.logAttachedFiles(ctx, m)
	if err := im.submit(ctx, recipients, enc, out.transmitHead); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	im.logSent(ctx, enc.id, recipients)

	var warnings []string
	sentCopy, warning := im.saveSentCopy(c, enc, out.sentHead)
	if warning != "" {
		warnings = append(warnings, warning)
	}
	m.consumeBlobs()

	result := map[string]any{
		"sent":       true,
		"message_id": enc.id,
		"to":         m.To,
		"cc":         m.Cc,
		"subject":    m.Subject,
		"sent_copy":  sentCopy,
		"warnings":   warnings,
	}
	if len(m.Bcc) > 0 {
		result["bcc"] = m.Bcc
	}
	if len(m.Attachments) > 0 {
		result["attachments"] = m.attachmentSummaries()
	}
	return imapJSONResult(result)
}

// logSent records a message the SMTP server accepted: which one, and to
// whom. ctx is the tool call's, so the record carries the call it belongs to.
func (im *IMAP) logSent(ctx context.Context, messageID string, recipients []string) {
	im.logger().InfoContext(ctx, "message sent", "message_id", messageID, "count", len(recipients), "recipients", recipients)
}

// --- Drafts ---

// fetchDraft finds the draft with the given Message-ID in the selected
// mailbox and returns its UID and raw message. Exactly one draft must match:
// two drafts with one Message-ID (a client that copied it) leave the choice
// of what to send open, so neither is sent.
//
// Only a message flagged \Draft is a draft. The flag is what a mail client
// sets when it stores one, and what a message that was merely moved into the
// folder does not have — mail from a stranger filed under Drafts must not
// become something send_draft sends in this account's name.
func fetchDraft(c *imapclient.Client, messageID string) (uint32, []byte, error) {
	criteria := imaplib.NewSearchCriteria()
	criteria.Header.Add("Message-Id", messageID)
	criteria.WithFlags = []string{imaplib.DraftFlag}
	// A draft flagged \Deleted was discarded (by a client that only flags) or
	// was already sent by an earlier call whose cleanup did not finish.
	criteria.WithoutFlags = []string{imaplib.DeletedFlag}
	uids, err := awaited(c, func() ([]uint32, error) { return c.UidSearch(criteria) })
	if err != nil {
		return 0, nil, fmt.Errorf("SEARCH: %w", err)
	}

	// SEARCH HEADER is a substring match; keep the drafts whose Message-ID is
	// exactly the one asked for. The envelopes decide, so only the one draft
	// that is sent is downloaded.
	var matches []uint32
	if len(uids) > 0 {
		envelopes, err := fetchEnvelopesByUID(c, uids)
		if err != nil {
			return 0, nil, err
		}
		for _, msg := range envelopes {
			if msg.Envelope != nil && normalizeMessageID(msg.Envelope.MessageId) == messageID && hasFlag(msg.Flags, imaplib.DraftFlag) {
				matches = append(matches, msg.Uid)
			}
		}
	}

	switch len(matches) {
	case 0:
		return 0, nil, fmt.Errorf("no draft with Message-ID %s (already sent or deleted? a message without the \\Draft flag is not a draft)", messageID)
	case 1:
		raw, err := fetchSection(c, matches[0], nil)
		if err != nil {
			return 0, nil, fmt.Errorf("reading the draft: %w", err)
		}
		return matches[0], raw, nil
	default:
		return 0, nil, fmt.Errorf("%d drafts carry Message-ID %s — remove the copies, then send again", len(matches), messageID)
	}
}

// prepareDraftForSending takes a draft as the Drafts folder holds it apart
// and makes its header ready for submission: the recipients come from its
// To, Cc and Bcc fields, Date becomes the moment of sending and Bcc is
// dropped from what is transmitted (sendHeads). Everything else — the
// threading headers, whatever another client added — stays as it is; the
// body is not touched.
func prepareDraftForSending(raw []byte, now time.Time) (*encodedMail, sendable, error) {
	draft, err := splitRawMail(raw)
	if err != nil {
		return nil, sendable{}, err
	}
	recipients, err := headerRecipients(draft.head)
	if err != nil {
		return nil, sendable{}, err
	}
	out := sendHeads(draft.head, now)
	out.recipients = recipients
	return draft, out, nil
}

// sendable is a message header made ready for submission.
type sendable struct {
	transmitHead []byte   // what goes to the SMTP server: no Bcc
	sentHead     []byte   // the header of the copy for Sent: keeps Bcc, so the sender sees it
	recipients   []string // a draft's To, Cc and Bcc addresses, deduplicated
}

// headerRecipients reads the recipients of a draft from its To, Cc and Bcc
// fields. A header that mux and the mail parser could read differently is
// refused rather than repaired: what is transmitted and whom it is addressed
// to must not come apart.
func headerRecipients(head []byte) ([]string, error) {
	// net/mail also ends a header line at a bare LF, headerFields only at
	// CRLF: such a header would yield a Bcc recipient whose line is
	// transmitted all the same.
	if bytes.Count(head, []byte("\n")) != bytes.Count(head, []byte("\r\n")) || bytes.Count(head, []byte("\r")) != bytes.Count(head, []byte("\r\n")) {
		return nil, fmt.Errorf("the draft header has line breaks other than CRLF — not sent")
	}
	// "Bcc : x" (a space before the colon, obsolete syntax): net/mail files
	// it under a name of its own, so x would not be addressed, while "To : y"
	// would be transmitted without y being a recipient.
	for _, field := range headerFields(head) {
		if field.name != field.rawName {
			return nil, fmt.Errorf("the draft header field %q has white space before its colon — not sent", field.name)
		}
	}

	msg, err := mail.ReadMessage(io.MultiReader(bytes.NewReader(head), strings.NewReader("\r\n")))
	if err != nil {
		return nil, fmt.Errorf("parsing the draft: %w", err)
	}
	var recipients []string
	seen := map[string]bool{}
	for _, field := range []string{"To", "Cc", "Bcc"} {
		// Every occurrence of the field, not only the first: a client may
		// write two To lines, and what is transmitted must also be addressed.
		var list []*mail.Address
		for _, value := range msg.Header[field] {
			if strings.TrimSpace(value) == "" {
				continue
			}
			l, err := (&mail.AddressParser{WordDecoder: &mime.WordDecoder{}}).ParseList(value)
			if err != nil {
				return nil, fmt.Errorf("draft header %s: %w", field, err)
			}
			list = append(list, l...)
		}
		for _, a := range list {
			key := strings.ToLower(a.Address)
			if !seen[key] {
				seen[key] = true
				recipients = append(recipients, a.Address)
			}
		}
	}
	if len(recipients) == 0 {
		return nil, fmt.Errorf("the draft has no recipients (To, Cc or Bcc)")
	}
	return recipients, nil
}

// sendHeads derives the two headers of a send from a message's header block:
// Date is set to the moment of sending in both, Bcc is dropped from the one
// transmitted and kept in the one filed in Sent.
func sendHeads(head []byte, now time.Time) sendable {
	date := "Date: " + now.Format(time.RFC1123Z)
	var transmit, sentCopy bytes.Buffer
	hasDate := false
	for _, field := range headerFields(head) {
		switch strings.ToLower(field.name) {
		case "date":
			hasDate = true
			transmit.WriteString(date + "\r\n")
			sentCopy.WriteString(date + "\r\n")
		case "bcc":
			sentCopy.Write(field.raw)
		default:
			transmit.Write(field.raw)
			sentCopy.Write(field.raw)
		}
	}
	if !hasDate {
		transmit.WriteString(date + "\r\n")
		sentCopy.WriteString(date + "\r\n")
	}
	return sendable{transmitHead: transmit.Bytes(), sentHead: sentCopy.Bytes()}
}

// headerField is one header field with its folded continuation lines, raw
// and CRLF-terminated.
type headerField struct {
	name    string // without surrounding white space
	rawName string // as written before the colon
	raw     []byte
}

// headerFields splits a header block — its fields, each ending in CRLF,
// without the blank line that ends the header — into the fields.
func headerFields(head []byte) []headerField {
	var fields []headerField
	for _, line := range bytes.SplitAfter(head, []byte("\r\n")) {
		if len(line) == 0 {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(fields) > 0 {
			last := &fields[len(fields)-1]
			last.raw = append(last.raw, line...)
			continue
		}
		name := string(line)
		if i := strings.IndexByte(name, ':'); i >= 0 {
			name = name[:i]
		} else {
			name = strings.TrimRight(name, "\r\n")
		}
		fields = append(fields, headerField{name: strings.TrimSpace(name), rawName: name, raw: append([]byte{}, line...)})
	}
	return fields
}

// saveSentCopy stores the message, under the header given, in the Sent
// folder, unless the provider files submitted mail there itself. It runs
// after the message went out, so it returns a warning instead of an error.
func (im *IMAP) saveSentCopy(c *imapclient.Client, msg *encodedMail, head []byte) (folder, warning string) {
	if im.smtp.savesSent {
		return "", ""
	}
	boxes, err := listAllMailboxes(c)
	if err != nil {
		return "", fmt.Sprintf("sent, but the folders could not be listed (%v) — no copy stored", err)
	}
	folder = boxes.sent()
	if folder == "" {
		return "", "sent, but no Sent folder was found — no copy stored"
	}
	// A copy in Drafts would carry the draft's Message-ID unflagged, and
	// send_draft would find it and send it again.
	if folder == boxes.drafts() {
		return "", fmt.Sprintf("sent, but %s is both the Sent and the Drafts folder — no copy stored", folder)
	}
	if err := appendMail(c, folder, []string{imaplib.SeenFlag}, msg, head); err != nil {
		return "", fmt.Sprintf("sent, but storing the copy in %s failed: %v", folder, err)
	}
	return folder, ""
}

// --- SMTP ---

// submit hands the message, under the header given, to the SMTP server for
// the given recipients. Until the server has the complete message nothing is
// sent; an error after that point — the connection lost while waiting for
// the final reply — leaves open whether the server accepted it, and says so.
//
// The session with the SMTP server is one operation of the call: from the
// dial to the server's answer, failed whenever submit fails.
func (im *IMAP) submit(ctx context.Context, recipients []string, msg *encodedMail, head []byte) (err error) {
	// ctx stays the call's: what is logged below belongs to the call, not
	// to this one of its operations.
	sessionCtx, op := telemetry.StartMail(ctx, "smtp", im.smtp.host, im.smtp.port)
	defer func() { op.End(err) }()

	c, err := im.dialSMTP(sessionCtx)
	if err != nil {
		return fmt.Errorf("not sent: %w", err)
	}
	defer c.close()

	if msg.eightBit(head) {
		if ok, _ := c.Extension("8BITMIME"); !ok {
			return fmt.Errorf("not sent: the message contains 8-bit content and the SMTP server does not offer 8BITMIME — that is a draft another program wrote, or a forwarded message that travels whole (as_attachment, or a message attached to the one forwarded); mux encodes everything else it writes")
		}
	}
	size := msg.messageSize(head)
	if ok, param := c.Extension("SIZE"); ok {
		if limit, err := strconv.ParseInt(strings.TrimSpace(param), 10, 64); err == nil && limit > 0 && size > limit {
			return fmt.Errorf("not sent: the message is %d bytes, the SMTP server accepts at most %d", size, limit)
		}
	}

	if err := c.Mail(im.user); err != nil {
		return fmt.Errorf("not sent: MAIL FROM %s: %w", im.user, c.explain(err))
	}
	for _, r := range recipients {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("not sent: recipient %s refused: %w", r, c.explain(err))
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("not sent: DATA: %w", c.explain(err))
	}
	// The message is streamed: a file attachment is read from disk as it
	// goes out. A failure here — the line, or a file that changed — ends
	// the session before the closing line of DATA, so the server discards
	// what it got.
	body := msg.reader(head)
	_, err = io.Copy(&lineEndings{w: w}, body)
	body.Close()
	if err != nil {
		return fmt.Errorf("not sent: transmitting the message: %w", c.explain(err))
	}
	if err := w.Close(); err != nil {
		var refused *textproto.Error
		if errors.As(err, &refused) {
			return fmt.Errorf("not sent: the SMTP server refused the message: %w", err)
		}
		im.logger().WarnContext(ctx, "unclear whether the message was sent", "message_id", msg.id, "count", len(recipients), "recipients", recipients, logging.Err(c.explain(err)))
		return fmt.Errorf("unclear whether sent: the connection failed after the message was transmitted (%v) — check the recipient or the Sent folder before sending again", c.explain(err))
	}
	_ = c.Quit()
	return nil
}

// lineEndings writes a message to the SMTP data stream with every line
// ending as CRLF: a CR or an LF on its own becomes a CRLF. What mux composes
// has none; a draft another client wrote, or a part or message taken over
// from one that was received, may. They must not reach the wire: SMTP allows
// CR and LF only as a pair (RFC 5321 2.3.8), and a server that takes
// <CR>.<CR><LF> for the end of the message would read the rest of it as
// commands — in this account's signed-in session.
type lineEndings struct {
	w  io.Writer
	cr bool // the last byte written was a CR whose LF is still due
}

func (l *lineEndings) Write(p []byte) (int, error) {
	out := make([]byte, 0, len(p)+16)
	for _, b := range p {
		switch {
		case b == '\n':
			if !l.cr {
				out = append(out, '\r')
			}
			out = append(out, '\n')
			l.cr = false
		case l.cr:
			// A CR that no LF followed.
			out = append(out, '\n')
			l.cr = b == '\r'
			out = append(out, b)
		default:
			l.cr = b == '\r'
			out = append(out, b)
		}
	}
	if _, err := l.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// smtpSession is a signed-in SMTP client whose connection is closed when the
// caller's context ends or when nothing has moved on it for smtpIdleTimeout.
type smtpSession struct {
	*smtp.Client
	release func()      // ends the bindings
	stalled func() bool // the idle watchdog closed the connection
}

// close ends the session; after Quit it only releases the bindings.
func (s *smtpSession) close() {
	s.release()
	_ = s.Client.Close()
}

// explain names the idle timeout as the cause of an error where it was: what
// the caller sees otherwise is only that the connection was closed.
func (s *smtpSession) explain(err error) error {
	if err != nil && s.stalled() {
		return fmt.Errorf("no byte moved for %s, the session was given up (%w)", smtpIdleTimeout, err)
	}
	return err
}

// watchedConn reports every read and write that moved bytes.
type watchedConn struct {
	net.Conn
	moved func()
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.moved()
	}
	return n, err
}

func (c *watchedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.moved()
	}
	return n, err
}

// dialSMTP connects to the submission server — through the connection's
// tunnel if it has one —, secures the session (implicit TLS on port 465,
// STARTTLS on any other port; the password is never sent unencrypted) and
// signs in with the IMAP credentials. The caller closes the session.
func (im *IMAP) dialSMTP(ctx context.Context) (*smtpSession, error) {
	s := im.smtp
	addr := net.JoinHostPort(s.host, strconv.Itoa(s.port))

	var (
		raw net.Conn
		err error
	)
	dialCtx, cancelDial := context.WithTimeout(ctx, smtpIdleTimeout)
	if im.dialer != nil {
		raw, err = im.dialer.DialContext(dialCtx, "tcp", addr)
	} else {
		d := &net.Dialer{}
		raw, err = d.DialContext(dialCtx, "tcp", addr)
	}
	cancelDial()
	if err != nil {
		return nil, fmt.Errorf("SMTP dial %s: %w", addr, err)
	}

	// net/smtp has no context, and a deadline on the connection would not
	// hold on tunnel connections that do not implement deadlines. So the
	// connection is closed from outside: when the caller's context ends, and
	// by a watchdog when no byte has moved for smtpIdleTimeout. The watchdog
	// is re-armed by every read and write, so it bounds silence, not the
	// size of a message.
	var stalled, released atomic.Bool
	watchdog := time.AfterFunc(smtpIdleTimeout, func() {
		stalled.Store(true)
		raw.Close()
	})
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	release := func() {
		released.Store(true)
		watchdog.Stop()
		stop()
	}
	session := &smtpSession{release: release, stalled: stalled.Load}
	fail := func(err error) (*smtpSession, error) {
		err = session.explain(err)
		release()
		raw.Close()
		return nil, err
	}

	var conn net.Conn = &watchedConn{Conn: raw, moved: func() {
		if !released.Load() {
			watchdog.Reset(smtpIdleTimeout)
		}
	}}
	if s.implicitTLS {
		tlsConn := tls.Client(conn, im.tlsConfig(s.host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fail(fmt.Errorf("SMTP TLS handshake with %s: %w", addr, err))
		}
		conn = tlsConn
	}

	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return fail(fmt.Errorf("SMTP greeting from %s: %w", addr, err))
	}
	if !s.implicitTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fail(fmt.Errorf("SMTP server %s offers no STARTTLS — mux does not send the password unencrypted (use port %d for implicit TLS)", addr, config.ImplicitTLSSMTPPort))
		}
		if err := c.StartTLS(im.tlsConfig(s.host)); err != nil {
			return fail(fmt.Errorf("SMTP STARTTLS with %s: %w", addr, err))
		}
	}

	auth, err := smtpAuth(c, im.user, im.password, s.host)
	if err != nil {
		return fail(err)
	}
	if err := c.Auth(auth); err != nil {
		return fail(fmt.Errorf("SMTP login as %s: %w", im.user, err))
	}
	session.Client = c
	return session, nil
}

// smtpAuth picks PLAIN, else LOGIN, from the mechanisms the server offers.
func smtpAuth(c *smtp.Client, user, password, host string) (smtp.Auth, error) {
	ok, mechs := c.Extension("AUTH")
	if !ok {
		return nil, fmt.Errorf("SMTP server %s offers no AUTH", host)
	}
	offered := strings.Fields(strings.ToUpper(mechs))
	switch {
	case slices.Contains(offered, "PLAIN"):
		return smtp.PlainAuth("", user, password, host), nil
	case slices.Contains(offered, "LOGIN"):
		return &loginAuth{user: user, password: password}, nil
	}
	return nil, fmt.Errorf("SMTP server %s offers neither AUTH PLAIN nor LOGIN (it offers %s)", host, mechs)
}

// loginAuth is the LOGIN mechanism, which some servers offer instead of
// PLAIN. Like smtp.PlainAuth it refuses an unencrypted session.
type loginAuth struct {
	user, password string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(fromServer))) {
	case "username:", "username", "user name":
		return []byte(a.user), nil
	case "password:", "password":
		return []byte(a.password), nil
	}
	return nil, fmt.Errorf("unexpected LOGIN challenge %q", fromServer)
}

// needs8BitMIME reports whether msg carries bytes outside 7-bit ASCII — a
// draft another client wrote with 8bit encoding. Messages composed by mux
// never do.
func needs8BitMIME(msg []byte) bool {
	for _, b := range msg {
		if b >= 0x80 {
			return true
		}
	}
	return false
}

package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// Composing mail. What an agent asks for — a new message, a reply, a forward,
// with or without files — becomes an outgoingMail, and compose encodes that
// into an encodedMail: the header block and the body in segments. A file
// attachment is a segment that reads its file while the message is written,
// so a large file is never held in memory as a whole; the message can be
// written more than once (to Drafts, to the SMTP server, to Sent).

// --- Arguments ---

// uidDescription documents the uid argument of the reply and forward tools.
const uidDescription = "UID of the message to act on, from list_conversations (latestMessage.uid) or get_conversation in the same folder"

// imapAttachmentsDescription documents the attachments argument of the tools
// that write mail.
const imapAttachmentsDescription = "Files to attach, one attachment each: blob:<id> of a blob uploaded to mux (POST /blob, named with X-Blob-Name or ?name=), or an absolute path on the machine running mux (supports ~) — any file mux may read there, except those in its own directories (configuration, log and activity journal). An entry may be an object {\"file\": \"blob:<id>\", \"name\": \"report.xlsx\"} to attach the file under another name (a blob uploaded without a name needs this). Names are unique within the call (case-insensitive); each blob or path may appear once. mux sets no size limit of its own — the mail server's applies, and a send checks the SMTP server's announced maximum before anything is transmitted. A blob is deleted once the draft is stored or the message is sent; after an error it is kept."

// maxAttachmentNameLen keeps an attachment's name within what a header line
// carries once it is encoded (RFC 5322: 998 octets a line).
const maxAttachmentNameLen = 255

// parseIMAPAttachments reads the attachments argument (parseInputAttachments).
// An entry that names a file in a place mux attaches nothing from — its own
// configuration, its own state — makes the call a refused one.
func parseIMAPAttachments(ctx context.Context, req mcp.CallToolRequest) ([]inputAttachment, error) {
	files, err := parseInputAttachments(req, func(f inputAttachment) error {
		if len(f.name) > maxAttachmentNameLen {
			return fmt.Errorf("attachments: the name %q… is %d bytes long, more than the %d a mail header carries", truncateName(f.name, 40), len(f.name), maxAttachmentNameLen)
		}
		return nil
	})
	markAttachmentRefusal(ctx, err)
	return files, err
}

// uidArg reads the uid argument: 0 when it is optional and absent (or null).
// A UID is a whole number from 1 to 2^32-1; a fraction is refused rather than
// truncated to another message.
func uidArg(req mcp.CallToolRequest, required bool) (uint32, error) {
	raw, ok := req.GetArguments()["uid"]
	if !ok || raw == nil {
		if required {
			return 0, fmt.Errorf("uid is required: the UID of the message to act on, from list_conversations or get_conversation — a message sent at once needs a fixed target")
		}
		return 0, nil
	}
	bad := fmt.Errorf("uid must be a message UID from list_conversations or get_conversation, got %v", raw)
	var v int64
	switch n := raw.(type) {
	case float64:
		if n != math.Trunc(n) || n < 1 || n > math.MaxUint32 {
			return 0, bad
		}
		v = int64(n)
	case int:
		v = int64(n)
	case int64:
		v = n
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, bad
		}
		v = i
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err != nil {
			return 0, bad
		}
		v = i
	default:
		return 0, fmt.Errorf("uid must be a number, got %T", raw)
	}
	if v < 1 || v > math.MaxUint32 {
		return 0, bad
	}
	return uint32(v), nil
}

// recipientsArg parses an address argument (comma-separated, display names
// allowed) into bare addresses. An empty argument is no recipients.
func recipientsArg(field, value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	list, err := mail.ParseAddressList(value)
	if err != nil {
		return nil, fmt.Errorf("invalid recipient in %s %q: %v", field, value, err)
	}
	addrs := make([]string, 0, len(list))
	for _, a := range list {
		addrs = append(addrs, a.Address)
	}
	return addrs, nil
}

// pickMessage returns the index of the message with the given UID in a
// conversation, the latest when uid is 0. Choosing by UID keeps a reply away
// from a message that only joined the conversation by subject or by a Date
// header its sender set.
func pickMessage(thread []imapMsg, convID string, uid uint32) (int, error) {
	if uid == 0 {
		return len(thread) - 1, nil
	}
	for i, m := range thread {
		if m.UID == uid {
			return i, nil
		}
	}
	return 0, fmt.Errorf("message %d is not part of conversation %s", uid, convID)
}

// distinctReplyTo is a message's Reply-To where it differs from its sender —
// servers report the sender there when the header is absent.
func distinctReplyTo(m imapMsg) []string {
	if len(m.ReplyTo) == 0 || (len(m.ReplyTo) == 1 && strings.EqualFold(m.ReplyTo[0], m.From)) {
		return nil
	}
	return m.ReplyTo
}

// --- The message before encoding ---

// outgoingMail is a message before it is encoded: a draft or a message to
// send. The text is plain; everything else travels as an attachment.
type outgoingMail struct {
	To, Cc, Bcc []string // bare addresses
	Subject     string
	InReplyTo   string
	References  string
	Body        string
	Attachments []mailAttachment
}

// mailAttachment is one part after the text of an outgoing message.
type mailAttachment struct {
	name        string
	contentType string
	size        int64  // bytes of the file; for a part taken from another message, as transferred
	source      string // "file": the attachments argument; "forwarded": the message forwarded

	header []byte      // the part's MIME header fields, each ending in CRLF
	body   mailSegment // the part's content in its transfer encoding

	file *inputAttachment // source "file": the entry, for its blob
}

// attachmentSummary is an attachment as a tool result reports it.
type attachmentSummary struct {
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	Source      string `json:"source"`
}

func (m outgoingMail) attachmentSummaries() []attachmentSummary {
	out := make([]attachmentSummary, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		out = append(out, attachmentSummary{Name: a.name, ContentType: a.contentType, Size: a.size, Source: a.source})
	}
	return out
}

// recipients returns every envelope recipient of m — To, Cc and Bcc —, each
// address once.
func (m outgoingMail) recipients() []string {
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]string{m.To, m.Cc, m.Bcc} {
		for _, a := range list {
			if key := strings.ToLower(a); !seen[key] {
				seen[key] = true
				out = append(out, a)
			}
		}
	}
	return out
}

// logAttachedFiles records the files a message takes from a path on the
// machine running mux. An agent names these paths, and mux reads whatever it
// may read there; the line lets the owner of the machine see afterwards what
// was about to leave it. It is written before the message goes anywhere: a
// transfer that fails or ends without an answer may have delivered the file
// all the same. Blobs are not logged: the agent uploaded them itself.
func (im *IMAP) logAttachedFiles(ctx context.Context, m outgoingMail) {
	for _, a := range m.Attachments {
		if a.file != nil && a.file.blob == nil {
			im.logger().InfoContext(ctx, "attaching local file", "path", a.file.path, "bytes", a.file.size, "name", a.name)
		}
	}
}

// consumeBlobs deletes the blobs the message's files came from — once the
// draft is stored or the message is sent, as every write that uses up a blob
// does.
func (m outgoingMail) consumeBlobs() {
	for _, a := range m.Attachments {
		if a.file != nil {
			consumeBlob(a.file.blob)
		}
	}
}

// addFiles appends the files of the attachments argument.
func (m *outgoingMail) addFiles(files []inputAttachment) {
	for i := range files {
		f := files[i]
		// A file travels as base64, which MIME does not allow for message/*
		// and multipart/* (RFC 2046 5.2.1, RFC 2045 6.4): an .eml given as a
		// file is attached as the file it is, not as a message to open
		// inline.
		contentType := f.contentType
		if mediaType, _, err := mime.ParseMediaType(contentType); err == nil &&
			(strings.HasPrefix(mediaType, "message/") || strings.HasPrefix(mediaType, "multipart/")) {
			contentType = "application/octet-stream"
		}
		m.Attachments = append(m.Attachments, mailAttachment{
			name:        f.name,
			contentType: contentType,
			size:        f.size,
			source:      "file",
			header:      attachmentHeader(contentType, nil, f.name, "base64"),
			body:        &fileSegment{path: f.path, name: f.name, raw: f.size, modTime: f.modTime},
			file:        &f,
		})
	}
}

// attachmentHeader renders the MIME header of an attachment part. The file
// name goes into both places clients read it from: the Content-Disposition
// (RFC 2231 for a name outside ASCII) and the Content-Type's name parameter
// (there as an RFC 2047 encoded-word — not what the standard says, but what
// mail clients write and the older ones only understand).
func attachmentHeader(contentType string, params map[string]string, name, encoding string) []byte {
	mediaType, parsed, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType == "" {
		mediaType, parsed = "application/octet-stream", nil
	}
	typeParams := map[string]string{}
	for k, v := range parsed {
		typeParams[k] = v
	}
	for k, v := range params {
		typeParams[strings.ToLower(k)] = v
	}
	for k := range typeParams {
		// The name is written below, from the decoded file name; a boundary
		// belongs to a multipart, which an attachment is not. Parameters in
		// RFC 2231's extended form (name*, name*0*) are another spelling of
		// the name and would contradict it.
		if k == "name" || k == "boundary" || strings.Contains(k, "*") {
			delete(typeParams, k)
		}
	}
	name = sanitizeHeaderValue(name)

	ct := mime.FormatMediaType(mediaType, typeParams)
	if ct == "" { // a parameter no header can carry: the type alone
		ct = mime.FormatMediaType(mediaType, nil)
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	if name != "" {
		if isASCII(name) {
			if withName := mime.FormatMediaType("x/x", map[string]string{"name": name}); withName != "" {
				ct += strings.TrimPrefix(withName, "x/x")
			}
		} else {
			// B encoding: its alphabet has neither a quote nor a backslash,
			// so the word cannot end the quoted string it stands in.
			ct += `; name="` + mime.BEncoding.Encode("utf-8", name) + `"`
		}
	}
	disposition := "attachment"
	if name != "" {
		if d := mime.FormatMediaType("attachment", map[string]string{"filename": name}); d != "" {
			disposition = d
		}
	}

	if !isToken(encoding) {
		encoding = "7bit" // unreachable for the callers here, who name a known encoding
	}

	var b bytes.Buffer
	b.WriteString(foldHeader("Content-Type", ct))
	b.WriteString("Content-Transfer-Encoding: " + encoding + "\r\n")
	b.WriteString(foldHeader("Content-Disposition", disposition))
	return b.Bytes()
}

// isToken reports a non-empty run of letters, digits and hyphens — what a
// transfer encoding's name is made of.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// --- The encoded message ---

// encodedMail is a message ready to store or send.
type encodedMail struct {
	id   string        // its Message-ID
	head []byte        // the header fields, each ending in CRLF, without the blank line that ends the header
	body []mailSegment // what follows the blank line
}

// mailSegment is a stretch of a message body. It can be opened any number of
// times and yields the same bytes each time.
type mailSegment interface {
	size() int64
	open() (io.ReadCloser, error)
	// eightBit reports bytes outside 7-bit ASCII, which need a server with
	// 8BITMIME.
	eightBit() bool
}

// bytesSegment is a stretch held in memory: headers, text, a part taken over
// from another message.
type bytesSegment []byte

func (s bytesSegment) size() int64                  { return int64(len(s)) }
func (s bytesSegment) open() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(s)), nil }
func (s bytesSegment) eightBit() bool               { return needs8BitMIME(s) }

// fileSegment is a file as base64 in lines of 76 characters, read from disk
// each time it is opened. raw is the file's size when the attachment was
// validated; the encoded length follows from it, and a file that has changed
// since fails the read instead of breaking the length the message announced.
type fileSegment struct {
	path    string
	name    string
	raw     int64
	modTime time.Time // zero: not compared
}

// base64LineBytes is the bytes of a file one base64 line of 76 characters
// carries.
const base64LineBytes = 57

func (s *fileSegment) size() int64 {
	full, rest := s.raw/base64LineBytes, s.raw%base64LineBytes
	n := full * 76
	lines := full
	if rest > 0 {
		n += int64(base64.StdEncoding.EncodedLen(int(rest)))
		lines++
	}
	if lines > 1 {
		n += 2 * (lines - 1) // CRLF between the lines, none after the last
	}
	return n
}

func (s *fileSegment) eightBit() bool { return false }

func (s *fileSegment) open() (io.ReadCloser, error) {
	f, err := os.Open(s.path)
	if err != nil {
		return nil, fmt.Errorf("attachment %s: %w", s.name, err)
	}
	fi, err := f.Stat()
	switch {
	case err != nil:
	case fi.Size() != s.raw:
		err = fmt.Errorf("it is %d bytes now, %d when the call began", fi.Size(), s.raw)
	case !s.modTime.IsZero() && !fi.ModTime().Equal(s.modTime):
		err = fmt.Errorf("it was written again at %s", fi.ModTime().Format(time.RFC3339))
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("attachment %s changed while the message was written: %w", s.name, err)
	}
	return &base64Lines{f: f, name: s.name, left: s.raw}, nil
}

// base64Lines reads a file as base64 lines (fileSegment).
type base64Lines struct {
	f       *os.File
	name    string
	left    int64  // file bytes not read yet
	started bool   // a line has been produced: the next one starts with CRLF
	out     []byte // encoded bytes not handed out yet, a view into buf
	buf     []byte
	in      [base64LineBytes * 256]byte
}

func (r *base64Lines) Read(p []byte) (int, error) {
	if len(r.out) == 0 {
		if r.left == 0 {
			return 0, io.EOF
		}
		chunk := r.in[:]
		if int64(len(chunk)) > r.left {
			chunk = chunk[:r.left]
		}
		if _, err := io.ReadFull(r.f, chunk); err != nil {
			return 0, fmt.Errorf("attachment %s changed while the message was written: %w", r.name, err)
		}
		r.left -= int64(len(chunk))
		r.buf = r.buf[:0]
		for len(chunk) > 0 {
			line := chunk
			if len(line) > base64LineBytes {
				line = line[:base64LineBytes]
			}
			chunk = chunk[len(line):]
			if r.started {
				r.buf = append(r.buf, '\r', '\n')
			}
			r.started = true
			r.buf = base64.StdEncoding.AppendEncode(r.buf, line)
		}
		r.out = r.buf
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

func (r *base64Lines) Close() error { return r.f.Close() }

// base64Wrapped encodes data held in memory the way fileSegment encodes a
// file.
func base64Wrapped(data []byte) []byte {
	out := make([]byte, 0, base64.StdEncoding.EncodedLen(len(data))+2*(len(data)/base64LineBytes+1))
	for i := 0; i < len(data); i += base64LineBytes {
		end := i + base64LineBytes
		if end > len(data) {
			end = len(data)
		}
		if i > 0 {
			out = append(out, '\r', '\n')
		}
		out = base64.StdEncoding.AppendEncode(out, data[i:end])
	}
	return out
}

// messageSize is the length of the message written with the given header.
func (e *encodedMail) messageSize(head []byte) int64 {
	n := int64(len(head)) + 2
	for _, s := range e.body {
		n += s.size()
	}
	return n
}

// reader returns the message with the given header block — its own, or the
// variant a send transmits or files — as one stream. The caller closes it.
func (e *encodedMail) reader(head []byte) *mailReader {
	segments := make([]mailSegment, 0, len(e.body)+2)
	segments = append(segments, bytesSegment(head), bytesSegment("\r\n"))
	segments = append(segments, e.body...)
	return &mailReader{pending: segments}
}

// literal is the message as the literal of an IMAP APPEND.
func (e *encodedMail) literal(head []byte) *mailLiteral {
	return &mailLiteral{r: e.reader(head), n: int(e.messageSize(head))}
}

// eightBit reports whether the message with the given header needs 8BITMIME.
func (e *encodedMail) eightBit(head []byte) bool {
	if needs8BitMIME(head) {
		return true
	}
	for _, s := range e.body {
		if s.eightBit() {
			return true
		}
	}
	return false
}

// mailReader reads segments one after the other, opening each only when its
// turn comes.
type mailReader struct {
	pending []mailSegment
	cur     io.ReadCloser
}

func (r *mailReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			if len(r.pending) == 0 {
				return 0, io.EOF
			}
			rc, err := r.pending[0].open()
			if err != nil {
				return 0, err
			}
			r.cur, r.pending = rc, r.pending[1:]
		}
		n, err := r.cur.Read(p)
		if err == io.EOF {
			r.cur.Close()
			r.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

// Close releases a segment left open by a read that did not reach the end.
func (r *mailReader) Close() error {
	r.pending = nil
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}

// truncateName cuts a name to at most n bytes without splitting a character.
func truncateName(name string, n int) string {
	if len(name) <= n {
		return name
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut]
}

// mailLiteral implements imap.Literal over a message stream. The stream can
// be let go of (release) from another goroutine than the one reading it: a
// literal handed to the library may stay in the hands of a goroutine that
// never runs again, and must not keep the message alive with it.
type mailLiteral struct {
	mu     sync.Mutex  // protects r and failed
	r      *mailReader // nil once released
	failed error       // why the message could not be read to its end
	n      int
}

func (l *mailLiteral) Len() int { return l.n }

func (l *mailLiteral) Read(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r == nil {
		return 0, errors.New("the message was let go of")
	}
	n, err := l.r.Read(p)
	if err != nil && err != io.EOF {
		l.failed = err
	}
	return n, err
}

// failure is why the message could not be read to its end, nil when it
// could.
func (l *mailLiteral) failure() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failed
}

// release closes the stream and drops it.
func (l *mailLiteral) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.r != nil {
		l.r.Close()
		l.r = nil
	}
}

// splitRawMail takes a message as a mailbox holds it apart into header block
// and body.
func splitRawMail(raw []byte) (*encodedMail, error) {
	sep := bytes.Index(raw, []byte("\r\n\r\n"))
	if sep < 0 {
		return nil, fmt.Errorf("the draft has no header/body separator")
	}
	return &encodedMail{head: raw[:sep+2], body: []mailSegment{bytesSegment(raw[sep+4:])}}, nil
}

// --- Encoding ---

// compose encodes m as an RFC 5322 message from this account. Line endings
// are CRLF (B8), non-ASCII headers RFC 2047 encoded (B5), header lines
// folded, a non-ASCII text quoted-printable and files base64, so what mux
// composes stays within SMTP's line limit and passes servers without
// 8BITMIME unchanged — except for a part taken over from a forwarded message
// that is 8-bit itself. With attachments the message is multipart/mixed, the
// text its first part. Bcc is a header of the message: a draft keeps it, a
// send takes it out of what it transmits (sendHeads).
func (im *IMAP) compose(m outgoingMail) *encodedMail {
	var h strings.Builder
	h.WriteString(foldHeader("From", im.fromHeader()))
	h.WriteString(foldHeader("To", formatAddressList(m.To)))
	if len(m.Cc) > 0 {
		h.WriteString(foldHeader("Cc", formatAddressList(m.Cc)))
	}
	if len(m.Bcc) > 0 {
		h.WriteString(foldHeader("Bcc", formatAddressList(m.Bcc)))
	}
	// Without leading spaces: they would stand on the field's first line and
	// push the first word off it.
	h.WriteString(foldHeader("Subject", encodeHeader(strings.TrimLeft(sanitizeHeaderValue(m.Subject), " "))))
	h.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	h.WriteString("MIME-Version: 1.0\r\n")

	encoding, text := encodeTextBody(normalizeCRLF(m.Body))
	textHeader := "Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: " + encoding + "\r\n"

	enc := &encodedMail{id: im.newMessageID()}
	if len(m.Attachments) == 0 {
		h.WriteString(textHeader)
		enc.body = []mailSegment{bytesSegment(text)}
	} else {
		boundary := newBoundary()
		h.WriteString("Content-Type: multipart/mixed;\r\n boundary=\"" + boundary + "\"\r\n")
		open := "--" + boundary + "\r\n"
		enc.body = append(enc.body, bytesSegment(open+textHeader+"\r\n"+text+"\r\n"))
		for _, a := range m.Attachments {
			enc.body = append(enc.body,
				bytesSegment(open+string(a.header)+"\r\n"),
				a.body,
				bytesSegment("\r\n"))
		}
		enc.body = append(enc.body, bytesSegment("--"+boundary+"--\r\n"))
	}

	if m.InReplyTo != "" && len(m.InReplyTo) <= maxMessageIDLen {
		h.WriteString(foldHeader("In-Reply-To", sanitizeHeaderValue(m.InReplyTo)))
	}
	if m.References != "" {
		h.WriteString(foldHeader("References", sanitizeHeaderValue(m.References)))
	}
	h.WriteString("Message-ID: " + enc.id + "\r\n")
	enc.head = []byte(h.String())
	return enc
}

// maxMessageIDLen is the longest Message-ID of another message that mux
// writes into In-Reply-To or References. An ID cannot be folded; one longer
// than a line holds is left out rather than sent as a line SMTP may refuse —
// the reply then threads on the rest of the chain, or by its subject.
const maxMessageIDLen = 900

// newBoundary returns a multipart boundary no content will contain by
// chance: 96 random bits.
func newBoundary() string {
	var rnd [12]byte
	_, _ = rand.Read(rnd[:]) // crypto/rand.Read never fails (Go 1.24+)
	return "=_mux_" + hex.EncodeToString(rnd[:])
}

// foldHeader renders one header field, folded before words that would take
// the line past 78 characters (RFC 5322 2.2.3) — also before the first one,
// which leaves the field name alone on its line: the place of an address or
// a message ID too long to stand behind it. A subject does not get there:
// it is written without leading spaces, and encodeHeader keeps its words
// short enough. Folding replaces a space by CRLF
// and that space, so unfolding restores the value exactly; only a single
// word longer than a line stays unbroken.
func foldHeader(name, value string) string {
	var b strings.Builder
	b.WriteString(name + ":")
	col := len(name) + 1
	for _, word := range strings.Split(value, " ") {
		if word != "" && col+1+len(word) > 78 {
			b.WriteString("\r\n")
			col = 0
		}
		b.WriteString(" " + word)
		col += 1 + len(word)
	}
	b.WriteString("\r\n")
	return b.String()
}

// maxReferences bounds the References chain of a reply: the first message
// of the conversation and the newest ones, as RFC 5322 3.6.4 allows when a
// chain grows long. Conversations group up to imapScanMax messages.
const maxReferences = 20

// trimReferences keeps the root and the newest maxReferences-1 IDs.
func trimReferences(refs []string) []string {
	if len(refs) <= maxReferences {
		return refs
	}
	return append([]string{refs[0]}, refs[len(refs)-(maxReferences-1):]...)
}

// fromHeader is the From value: the account address, with the configured
// display name quoted or RFC 2047 encoded as needed.
func (im *IMAP) fromHeader() string {
	a := mail.Address{Name: sanitizeHeaderValue(im.fromName), Address: sanitizeHeaderValue(im.user)}
	return a.String()
}

// newMessageID returns a Message-ID that is unique also for drafts created
// in the same nanosecond: send_draft finds a draft by it.
func (im *IMAP) newMessageID() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:]) // crypto/rand.Read never fails (Go 1.24+)
	return fmt.Sprintf("<%d.%s.mux@%s>", time.Now().UnixNano(), hex.EncodeToString(rnd[:]), im.domain)
}

// encodeTextBody picks the transfer encoding of a CRLF text body: 7bit when it
// is ASCII with lines SMTP accepts (998 octets), quoted-printable otherwise.
func encodeTextBody(body string) (encoding, encoded string) {
	plain := true
	for _, line := range strings.Split(body, "\r\n") {
		if len(line) > 998 {
			plain = false
			break
		}
		for i := 0; i < len(line); i++ {
			if line[i] >= 0x80 || line[i] == 0 {
				plain = false
				break
			}
		}
		if !plain {
			break
		}
	}
	if plain {
		return "7bit", body
	}
	var buf bytes.Buffer
	w := quotedprintable.NewWriter(&buf)
	_, _ = w.Write([]byte(body)) // writes to a bytes.Buffer cannot fail
	_ = w.Close()
	return "quoted-printable", buf.String()
}

// formatAddressList renders bare email addresses as a header value: each in
// angle brackets, its local part quoted where the syntax asks for it (two
// dots in a row, a space, a bracket), so that what a parser reads back is
// the address that was written. CR and LF are removed first, against header
// injection.
func formatAddressList(addrs []string) string {
	formatted := make([]string, len(addrs))
	for i, a := range addrs {
		a = sanitizeHeaderValue(a)
		if strings.HasPrefix(a, "<") && strings.HasSuffix(a, ">") {
			a = a[1 : len(a)-1] // given in brackets already
		}
		formatted[i] = (&mail.Address{Address: a}).String()
	}
	return strings.Join(formatted, ", ")
}

// sanitizeHeaderValue strips CR and LF characters to prevent CRLF header injection.
func sanitizeHeaderValue(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// encodeHeader encodes a subject with RFC 2047 where it cannot stand as it
// is: non-ASCII characters (B5), control characters, or a word too long to
// stand behind "Subject: " on a line of 78 characters — encoded-words are
// short and can be folded, a run of a thousand characters without a space
// cannot. Not with mime.QEncoding: its words run up to 75 characters, one
// that long fits behind no field name, and foldHeader would begin the field
// with a line break (see encodedWords).
//
// The subject of a reply or a forward is the one of a mail anybody can send,
// and it may hold bytes that are no UTF-8 — an encoded-word that decodes to
// them, or eight-bit text put into the header as it is: they are replaced,
// so that the subject that goes out as utf-8 is utf-8.
func encodeHeader(s string) string {
	const longestWord = 78 - len("Subject: ")
	s = strings.ToValidUTF8(s, "\uFFFD")
	word := 0
	for _, r := range s {
		if r > 126 || r < 0x20 {
			return encodedWords(s)
		}
		if r == ' ' {
			word = 0
			continue
		}
		if word++; word > longestWord {
			return encodedWords(s)
		}
	}
	return s
}

// encodedWords writes s as a row of short RFC 2047 encoded-words, also where
// every character of it could stand as it is — the mime package encodes only
// what needs it, and a word that is merely too long does not. A word is short
// enough to stand behind "Subject: " within the 76 characters RFC 2047 gives
// a line with an encoded-word: a subject whose first line is the field name
// alone comes back from some servers with the space of the fold in front
// (Cyrus, in ENVELOPE).
func encodedWords(s string) string {
	const chunk = 39 // bytes per word: 52 characters of base64, 64 with the frame
	var words []string
	for len(s) > 0 {
		// Cut where a character begins: at most three bytes back. Bytes that
		// begin none for longer than that are no UTF-8, and are cut there —
		// going back further would end at a word of nothing, and at a loop
		// that never gets through s.
		n := min(chunk, len(s))
		for back := 0; back < utf8.UTFMax-1 && n < len(s) && !utf8.RuneStart(s[n]); back++ {
			n--
		}
		words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString([]byte(s[:n]))+"?=")
		s = s[n:]
	}
	return strings.Join(words, " ")
}

// normalizeCRLF replaces lone LF with CRLF for RFC 5322 compliance (B8).
func normalizeCRLF(s string) string {
	// First normalize any existing CRLF to LF, then convert all LF to CRLF
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\n", "\r\n")
	return s
}

// --- Building the three kinds of message ---

// prepareNew builds a message that answers nothing: new recipients, a new
// subject, no threading headers.
func prepareNew(ctx context.Context, req mcp.CallToolRequest) (outgoingMail, error) {
	var m outgoingMail
	var err error
	if m.To, err = recipientsArg("to", req.GetString("to", "")); err != nil {
		return m, err
	}
	if m.Cc, err = recipientsArg("cc", req.GetString("cc", "")); err != nil {
		return m, err
	}
	if m.Bcc, err = recipientsArg("bcc", req.GetString("bcc", "")); err != nil {
		return m, err
	}
	m.Subject = req.GetString("subject", "")
	m.Body = req.GetString("body", "")
	if len(m.To) == 0 || strings.TrimSpace(m.Subject) == "" || m.Body == "" {
		return m, fmt.Errorf("to, subject and body are required")
	}
	files, err := parseIMAPAttachments(ctx, req)
	if err != nil {
		return m, err
	}
	m.addFiles(files)
	return m, nil
}

// prepareReply builds the reply to a message of a conversation — the one
// with the given UID, the latest when uid is 0 —, threaded on the chain up to
// that message and addressed by replyRecipients.
func (im *IMAP) prepareReply(c *imapclient.Client, mailbox, convID, body string, replyAll bool, uid uint32) (outgoingMail, error) {
	thread, err := im.findConversation(c, mailbox, convID)
	if err != nil {
		return outgoingMail{}, err
	}
	idx, err := pickMessage(thread, convID, uid)
	if err != nil {
		return outgoingMail{}, err
	}
	latest := thread[idx]

	subject := latest.Subject
	if !strings.HasPrefix(strings.ToLower(subject), "re:") {
		subject = "Re: " + subject
	}

	// Build References from thread Message-IDs (B6: proper chain), up to the
	// message answered
	var refs []string
	for _, m := range thread[:idx+1] {
		if m.MessageID != "" && len(m.MessageID) <= maxMessageIDLen {
			refs = append(refs, m.MessageID)
		}
	}

	to, cc := im.replyRecipients(latest, replyAll)
	if len(to) == 0 {
		return outgoingMail{}, fmt.Errorf("message %d of conversation %s names no address to reply to", latest.UID, convID)
	}
	return outgoingMail{
		To:         to,
		Cc:         cc,
		Subject:    subject,
		InReplyTo:  latest.MessageID,
		References: strings.Join(trimReferences(refs), " "),
		Body:       body,
	}, nil
}

// replyRecipients picks the addresses a reply to latest goes to: its
// Reply-To (servers report the sender there when the header is absent), and
// with all also everyone else on its To and Cc. The account's own address is
// never a recipient; a reply to a message the account sent itself answers
// that message's recipients.
func (im *IMAP) replyRecipients(latest imapMsg, all bool) (to, cc []string) {
	seen := map[string]bool{strings.ToLower(im.user): true}
	add := func(list *[]string, addrs ...string) {
		for _, a := range addrs {
			key := strings.ToLower(a)
			if a == "" || seen[key] {
				continue
			}
			seen[key] = true
			*list = append(*list, a)
		}
	}

	targets := latest.ReplyTo
	if len(targets) == 0 && latest.From != "" {
		targets = []string{latest.From}
	}
	add(&to, targets...)
	if len(to) == 0 && strings.EqualFold(latest.From, im.user) {
		add(&to, latest.To...) // a message the account sent itself
	}
	if all {
		add(&cc, latest.To...)
		add(&cc, latest.CC...)
	}
	return to, cc
}

// forwardRequest is what the forward tools ask for.
type forwardRequest struct {
	mailbox string
	convID  string
	uid     uint32 // 0: the latest message
	to      []string
	cc      []string
	bcc     []string
	comment string
	// How the original travels: quoted as text with its attachments attached
	// (the default), quoted without them, or whole, as an attached .eml file.
	includeAttachments bool
	asAttachment       bool
}

// forwardRequestArgs reads the arguments the two forward tools share. The
// recipients are checked before anything touches the network.
func forwardRequestArgs(req mcp.CallToolRequest, uidRequired bool) (forwardRequest, error) {
	f := forwardRequest{
		convID:             req.GetString("conversation_id", ""),
		comment:            req.GetString("body", ""),
		includeAttachments: req.GetBool("include_attachments", true),
		asAttachment:       req.GetBool("as_attachment", false),
	}
	to := req.GetString("to", "")
	if f.convID == "" || to == "" {
		return f, fmt.Errorf("conversation_id and to are required")
	}
	if f.asAttachment && !f.includeAttachments {
		return f, fmt.Errorf("as_attachment sends the original whole, its attachments included — it cannot be combined with include_attachments=false")
	}
	var err error
	if f.to, err = recipientsArg("to", to); err != nil {
		return f, err
	}
	if len(f.to) == 0 {
		return f, fmt.Errorf("no recipient in %q", to)
	}
	if f.cc, err = recipientsArg("cc", req.GetString("cc", "")); err != nil {
		return f, err
	}
	if f.bcc, err = recipientsArg("bcc", req.GetString("bcc", "")); err != nil {
		return f, err
	}
	if f.uid, err = uidArg(req, uidRequired); err != nil {
		return f, err
	}
	return f, nil
}

// prepareForward builds a forward of a message of a conversation — the one
// with the given UID, the latest when uid is 0. The original's text is
// quoted below the comment, and its attachments are attached again as the
// sender encoded them; with asAttachment the original goes along whole, as
// one message/rfc822 attachment, and nothing of it is quoted.
//
// A forward says "this is what I received". So whatever of the original
// cannot be read — its structure, its text, one of its attachments — fails
// the forward instead of leaving a gap the recipient cannot see.
func (im *IMAP) prepareForward(c *imapclient.Client, f forwardRequest) (outgoingMail, error) {
	thread, err := im.findConversation(c, f.mailbox, f.convID)
	if err != nil {
		return outgoingMail{}, err
	}
	idx, err := pickMessage(thread, f.convID, f.uid)
	if err != nil {
		return outgoingMail{}, err
	}
	latest := thread[idx]

	subject := latest.Subject
	if !strings.HasPrefix(strings.ToLower(subject), "fwd:") {
		subject = "Fwd: " + subject
	}

	body := ""
	if f.comment != "" {
		body = f.comment + "\n\n"
	}
	body += "---------- Forwarded message ----------\n"
	body += fmt.Sprintf("From: %s\nDate: %s\nSubject: %s\nTo: %s\n\n",
		latest.From, latest.Date.Format(time.RFC1123Z), latest.Subject, strings.Join(latest.To, ", "))

	// B7: No In-Reply-To on forwards — forwards are not replies
	m := outgoingMail{To: f.to, Cc: f.cc, Bcc: f.bcc, Subject: subject}

	if f.asAttachment {
		raw, err := fetchSection(c, latest.UID, nil)
		if err != nil {
			return outgoingMail{}, fmt.Errorf("fetching message %d to attach it: %w", latest.UID, err)
		}
		m.Body = body + "The message is attached.\n"
		m.Attachments = append(m.Attachments, messageAttachment(raw, latest.Subject))
		return m, nil
	}

	contents, err := fetchContents(c, []uint32{latest.UID})
	content, ok := contents[latest.UID]
	switch {
	case !ok && err != nil:
		return outgoingMail{}, fmt.Errorf("reading message %d to forward it: %w", latest.UID, err)
	case !ok:
		return outgoingMail{}, fmt.Errorf("message %d is no longer in %s — it was moved or deleted in the meantime", latest.UID, f.mailbox)
	case !content.structured && f.includeAttachments:
		// The text was taken from the whole message; what it has attached
		// is not known.
		return outgoingMail{}, fmt.Errorf("the server reports no structure for message %d, so its attachments cannot be told from its text — forward it with as_attachment=true (the original whole, as an .eml file) or with include_attachments=false (the text alone)", latest.UID)
	case content.incomplete != "":
		return outgoingMail{}, fmt.Errorf("message %d cannot be quoted in full (%s) — forward it with as_attachment=true, the original whole as an .eml file", latest.UID, content.incomplete)
	case content.structured && err != nil:
		return outgoingMail{}, fmt.Errorf("reading the text of message %d to forward it: %w", latest.UID, err)
	}
	m.Body = body + content.text
	if f.includeAttachments {
		for _, p := range content.parts {
			raw, err := fetchSection(c, latest.UID, p.path)
			if err != nil {
				return outgoingMail{}, fmt.Errorf("fetching attachment %s (%s) of message %d: %w — pass include_attachments=false to forward the text alone", partID(p.path), p.filename(), latest.UID, err)
			}
			m.Attachments = append(m.Attachments, forwardedAttachment(p, raw))
		}
	}
	return m, nil
}

// forwardedAttachment takes an attachment of the forwarded message over as
// its sender encoded it: where that is possible, the bytes are not decoded
// and encoded again. It is possible where they can travel as they are — and
// that is judged by the bytes, whatever encoding the message names: no
// 8-bit byte, no NUL, no CR or LF on its own, no line longer than SMTP's 998
// octets. Content that fails the test is decoded from the encoding it
// names and written as base64; where it does not even decode, the bytes as
// they stand go along as base64, as opaque data.
//
// The one exception is an attached message: MIME does not allow it to be
// encoded (RFC 2046 5.2.1). It goes out unencoded — one that arrived encoded
// all the same is decoded —, its line endings made CRLF, and needs a server
// with 8BITMIME when it holds 8-bit bytes.
func forwardedAttachment(p messagePart, raw []byte) mailAttachment {
	bs := p.bs
	mediaType := p.mediaType()
	encoding := strings.ToLower(strings.TrimSpace(bs.Encoding))
	if encoding == "" {
		encoding = "7bit"
	}

	switch {
	case strings.EqualFold(bs.MIMEType, "message"):
		// Not allowed, and seen all the same: an attached message that was
		// encoded. It is decoded, so that what goes out is the message.
		if encoding == "base64" || encoding == "quoted-printable" {
			if decoded, err := decodeTransfer(raw, encoding); err == nil {
				raw = decoded
			}
		}
		raw = normalizeLineEndings(raw)
		encoding = "7bit"
		if needs8BitMIME(raw) {
			encoding = "8bit"
		}
	case !isKnownEncoding(encoding):
		// x-uuencode, or a name that is none: mux cannot undo it.
		raw, encoding, mediaType = base64Wrapped(raw), "base64", "application/octet-stream"
	case !travelsAsItIs(raw) || encoding == "8bit" || encoding == "binary":
		if decoded, err := decodeTransfer(raw, encoding); err == nil {
			raw, encoding = base64Wrapped(decoded), "base64"
		} else {
			raw, encoding, mediaType = base64Wrapped(raw), "base64", "application/octet-stream"
		}
	}

	name := truncateName(p.filename(), maxAttachmentNameLen)
	return mailAttachment{
		name:        name,
		contentType: mediaType,
		size:        int64(len(raw)),
		source:      "forwarded",
		header:      attachmentHeader(mediaType, forwardedParams(bs.Params), name, encoding),
		body:        bytesSegment(raw),
	}
}

// forwardedParams are the Content-Type parameters of a forwarded part that
// are taken over: the ones that say how to read the content. Everything else
// a sender may have written there — and how much of it — stays behind.
func forwardedParams(params map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range params {
		switch k = strings.ToLower(k); k {
		case "charset", "format", "delsp", "method", "component", "report-type":
			if len(v) <= 64 {
				out[k] = v
			}
		}
	}
	return out
}

func isKnownEncoding(encoding string) bool {
	switch encoding {
	case "7bit", "8bit", "binary", "base64", "quoted-printable":
		return true
	}
	return false
}

// travelsAsItIs reports whether data can go out over SMTP unchanged, also
// through a server without 8BITMIME.
func travelsAsItIs(data []byte) bool {
	return !needs8BitMIME(data) && bytes.IndexByte(data, 0) < 0 && !hasLoneLineEnding(data) && longestLine(data) <= maxMailLine
}

// decodeTransfer undoes the transfer encoding of content held in memory — an
// attachment —, leniently for base64. (Text is read through
// decodeTransferEncoding, which works on a stream that a size limit may have
// cut.)
func decodeTransfer(raw []byte, encoding string) ([]byte, error) {
	switch encoding {
	case "base64":
		return decodeBase64Lenient(raw)
	case "quoted-printable":
		return io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
	}
	return raw, nil // 7bit, 8bit, binary: the bytes are the content
}

// maxMailLine is the longest line SMTP carries, without its CRLF (RFC 5322
// 2.1.1).
const maxMailLine = 998

// longestLine is the length of the longest line of data, line endings not
// counted.
func longestLine(data []byte) int {
	longest, cur := 0, 0
	for _, b := range data {
		if b == '\n' || b == '\r' {
			cur = 0
			continue
		}
		if cur++; cur > longest {
			longest = cur
		}
	}
	return longest
}

// hasLoneLineEnding reports a CR without an LF after it, or an LF without a
// CR before it.
func hasLoneLineEnding(data []byte) bool {
	for i, b := range data {
		switch b {
		case '\r':
			if i+1 >= len(data) || data[i+1] != '\n' {
				return true
			}
		case '\n':
			if i == 0 || data[i-1] != '\r' {
				return true
			}
		}
	}
	return false
}

// normalizeLineEndings makes every line ending of data a CRLF.
func normalizeLineEndings(data []byte) []byte {
	if !hasLoneLineEnding(data) {
		return data
	}
	return []byte(normalizeCRLF(string(data)))
}

// decodeBase64Lenient decodes base64 as mail carries it in practice: white
// space anywhere, padding present, short or missing.
func decodeBase64Lenient(data []byte) ([]byte, error) {
	clean := make([]byte, 0, len(data))
	for _, b := range data {
		switch {
		case b >= 'A' && b <= 'Z', b >= 'a' && b <= 'z', b >= '0' && b <= '9', b == '+', b == '/':
			clean = append(clean, b)
		case b == '=', b == '\r', b == '\n', b == ' ', b == '\t':
			// padding and white space carry nothing
		default:
			return nil, fmt.Errorf("%q is not a base64 character", b)
		}
	}
	if len(clean)%4 == 1 {
		return nil, fmt.Errorf("the base64 data breaks off in the middle of a group")
	}
	return base64.RawStdEncoding.DecodeString(string(clean))
}

// messageAttachment attaches a whole message as message/rfc822, named after
// its subject. A message cannot be base64 (RFC 2046 5.2.1), so it is attached
// as it is — 7bit, or 8bit when it carries such bytes, which then needs a
// server with 8BITMIME to send — with two changes: its line endings are made
// CRLF, and a Bcc header is taken out. A message from this account's Sent or
// Drafts folder names its blind recipients there, and a forward must not
// show them to someone else.
func messageAttachment(raw []byte, subject string) mailAttachment {
	raw = withoutBcc(normalizeLineEndings(raw))
	name := emlFileName(subject)
	encoding := "7bit"
	if needs8BitMIME(raw) {
		encoding = "8bit"
	}
	return mailAttachment{
		name:        name,
		contentType: "message/rfc822",
		size:        int64(len(raw)),
		source:      "forwarded",
		header:      attachmentHeader("message/rfc822", nil, name, encoding),
		body:        bytesSegment(raw),
	}
}

// withoutBcc removes the Bcc fields from a message's header.
func withoutBcc(raw []byte) []byte {
	sep := bytes.Index(raw, []byte("\r\n\r\n"))
	if sep < 0 {
		return raw
	}
	head := raw[:sep+2]
	if !bytes.Contains(bytes.ToLower(head), []byte("bcc")) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for _, field := range headerFields(head) {
		if !strings.EqualFold(field.name, "bcc") {
			out = append(out, field.raw...)
		}
	}
	return append(out, raw[sep+2:]...)
}

// emlFileName makes a file name of a subject: no path separators, no control
// characters, a bounded length.
func emlFileName(subject string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(subject) {
		switch {
		case r < 0x20 || r == 0x7f:
			// dropped
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
		if b.Len() >= 120 {
			break
		}
	}
	name := strings.TrimSpace(b.String())
	if name == "" {
		name = "forwarded message"
	}
	return name + ".eml"
}

// --- Drafts ---

// draftTools are the tools that store a draft; none of them sends.
func (im *IMAP) draftTools() []ToolDef {
	return []ToolDef{
		{
			Tool: mcp.NewTool("create_draft",
				mcp.WithDescription("Create a draft of a new message — one that answers no other —, optionally with attachments. Saved to Drafts, does NOT send. Returns draft_id (the draft's Message-ID)."),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("subject", mcp.Required(), mcp.Description("Subject")),
				mcp.WithString("body", mcp.Required(), mcp.Description("Message text (plain text)")),
				mcp.WithString("cc", mcp.Description("Cc recipient(s), comma-separated")),
				mcp.WithString("bcc", mcp.Description("Bcc recipient(s), comma-separated — kept in the draft, never shown to the other recipients")),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithDestructiveHintAnnotation(false),
			),
			Handler: im.handleCreateDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_reply_draft",
				mcp.WithDescription("Create a reply draft to a message of an IMAP conversation (default: the latest), optionally with attachments. Saved to Drafts, does NOT send. The reply goes to the message's Reply-To (its sender when it has none). Returns draft_id (the draft's Message-ID)."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("body", mcp.Required(), mcp.Description("Reply text (plain text)")),
				mcp.WithBoolean("reply_all", mcp.Description("Also address everyone else on the message's To and Cc, except this account (default: false)")),
				mcp.WithNumber("uid", mcp.Description(uidDescription+" (default: the latest message of the conversation)")),
				mcp.WithString("folder", mcp.Description(folderArgDescription)),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithDestructiveHintAnnotation(false),
			),
			Handler: im.handleCreateReplyDraft,
			Access:  AccessWrite,
		},
		{
			Tool: mcp.NewTool("create_forward_draft",
				mcp.WithDescription("Create a forward draft of a message of an IMAP conversation (default: the latest). Saved to Drafts, does NOT send. "+forwardDescription+" Returns draft_id (the draft's Message-ID)."),
				mcp.WithString("conversation_id", mcp.Required(), mcp.Description("Conversation ID")),
				mcp.WithString("to", mcp.Required(), mcp.Description("Recipient email address(es), comma-separated for multiple")),
				mcp.WithString("body", mcp.Description("Optional comment to include above the forwarded message")),
				mcp.WithNumber("uid", mcp.Description(uidDescription+" (default: the latest message of the conversation)")),
				mcp.WithString("cc", mcp.Description("Cc recipient(s), comma-separated")),
				mcp.WithString("bcc", mcp.Description("Bcc recipient(s), comma-separated")),
				mcp.WithBoolean("include_attachments", mcp.Description("Attach the forwarded message's attachments (default: true)")),
				mcp.WithBoolean("as_attachment", mcp.Description("Attach the forwarded message itself as an .eml file instead of quoting it (default: false)")),
				mcp.WithString("folder", mcp.Description(folderArgDescription)),
				attachmentsOption(imapAttachmentsDescription),
				mcp.WithDestructiveHintAnnotation(false),
			),
			Handler: im.handleCreateForwardDraft,
			Access:  AccessWrite,
		},
	}
}

// forwardDescription says, on both forward tools, what of the original
// travels.
const forwardDescription = "The message's text is quoted and its attachments are attached again (include_attachments=false leaves them out); what is quoted is plain text, so an HTML layout or the place of inline pictures is not reproduced. With as_attachment the original goes along whole instead, as an attached .eml file with its headers (Bcc removed), formatting and attachments. A message whose text or attachments cannot be read is not forwarded in part: the call fails and says which way remains."

func (im *IMAP) handleCreateDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	m, err := prepareNew(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		out, err := im.storeDraft(ctx, c, m)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		out["to"] = m.To
		return imapJSONResult(out)
	})
}

func (im *IMAP) handleCreateReplyDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	body, _ := req.RequireString("body")
	if convID == "" || body == "" {
		return mcp.NewToolResultError("conversation_id and body are required"), nil
	}
	replyAll := req.GetBool("reply_all", false)
	uid, err := uidArg(req, false)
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
		out, err := im.storeDraft(ctx, c, m)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		out["reply_to"] = strings.Join(m.To, ", ")
		out["to"] = m.To
		out["cc"] = m.Cc // always present, as before attachments existed
		return imapJSONResult(out)
	})
}

func (im *IMAP) handleCreateForwardDraft(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	f, err := forwardRequestArgs(req, false)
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
		out, err := im.storeDraft(ctx, c, m)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// The recipients as the caller wrote them: the result has carried
		// this string since the tool exists.
		out["to"] = req.GetString("to", "")
		return imapJSONResult(out)
	})
}

// storeDraft encodes m, stores it in the Drafts folder and returns the
// fields every draft tool reports. The blobs of its files are used up. ctx
// is the tool call's, for the records of what was stored.
func (im *IMAP) storeDraft(ctx context.Context, c *imapclient.Client, m outgoingMail) (map[string]any, error) {
	enc := im.compose(m)
	// Before the transfer, so the line is there however it ends.
	im.logAttachedFiles(ctx, m)
	folder, err := appendDraft(c, enc)
	if err != nil {
		return nil, err
	}
	im.logger().InfoContext(ctx, "draft stored", "message_id", enc.id, "folder", folder, "attachments", len(m.Attachments))
	m.consumeBlobs()

	out := map[string]any{
		"status":   "draft_created",
		"draft_id": enc.id,
		"folder":   folder,
		"subject":  m.Subject,
	}
	if len(m.Cc) > 0 {
		out["cc"] = m.Cc
	}
	if len(m.Bcc) > 0 {
		out["bcc"] = m.Bcc
	}
	if len(m.Attachments) > 0 {
		out["attachments"] = m.attachmentSummaries()
	}
	return out, nil
}

// appendDraft stores the message in the Drafts folder, flagged \Draft and \Seen.
func appendDraft(c *imapclient.Client, enc *encodedMail) (string, error) {
	boxes, err := listAllMailboxes(c)
	if err != nil {
		return "", err
	}
	folder := boxes.drafts()
	if folder == "" {
		return "", fmt.Errorf("%s", noRoleFolder("Drafts", specialUseDrafts, draftsFolderNames))
	}
	if err := appendMail(c, folder, []string{imaplib.DraftFlag, imaplib.SeenFlag}, enc, enc.head); err != nil {
		return "", err
	}
	return folder, nil
}

// appendMail stores the message, under the header given, in a mailbox.
//
// The APPEND is awaited: when the connection ends before the server has
// asked for the message, the call comes back and the message is let go of,
// so the goroutine left behind holds nothing.
//
// A message that cannot be read to its end — a file attachment changed
// underneath — leaves the connection in the middle of a literal the server
// still waits for; no further command can travel on it, so it is closed.
func appendMail(c *imapclient.Client, folder string, flags []string, msg *encodedMail, head []byte) error {
	lit := msg.literal(head)
	_, err := awaited(c, func() (struct{}, error) {
		err := c.Append(folder, flags, time.Now(), lit)
		// Decided here, in the goroutine that read the literal.
		if failed := lit.failure(); failed != nil {
			err = &literalError{failed}
		}
		lit.release()
		return struct{}{}, err
	})
	var broken *literalError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errConnectionGone):
		lit.release()
		return fmt.Errorf("APPEND to %s: %w — whether the message was stored is open", folder, err)
	case errors.As(err, &broken):
		_ = c.Terminate()
		return fmt.Errorf("APPEND to %s broke off: %w", folder, broken.err)
	case strings.Contains(err.Error(), "no continuation request"):
		// go-imap drops the server's reason when it answers NO before
		// taking the literal.
		return fmt.Errorf("APPEND to %s: the server refused the message before taking it (%w) — too large for the mailbox, or over quota?", folder, err)
	default:
		return fmt.Errorf("APPEND to %s: %w", folder, err)
	}
}

// literalError marks an APPEND whose message could not be read to its end.
type literalError struct{ err error }

func (e *literalError) Error() string { return e.err.Error() }

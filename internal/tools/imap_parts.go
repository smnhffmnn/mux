package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/text/encoding/htmlindex"

	"github.com/smnhffmnn/mux/internal/blob"
)

// The parts of a message. The server describes a message's MIME structure
// (BODYSTRUCTURE) without sending its content, and delivers any single part
// on request. So the text of a message is read without its attachments, the
// attachments are listed without being downloaded, and one attachment is
// fetched without the rest of the message.

// imapInlineAttachmentMax is the most a stdio instance without a blob store
// returns inline as base64 — the bytes pass through the response and the
// model's context.
const imapInlineAttachmentMax = 6 << 20

// imapAttachmentInfo is an attachment as get_conversation and
// list_attachments report it.
type imapAttachmentInfo struct {
	// ID is the part's number in the message ("2", "1.2"), the
	// attachment_id get_attachment takes.
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	// Size is the part as transferred: for base64, the usual encoding of a
	// file, about a third more than the file.
	Size     int64 `json:"size"`
	IsInline bool  `json:"isInline"`
}

// messagePart is a leaf of a message's MIME structure.
type messagePart struct {
	path []int // its number in the message; [1] for a message that is not multipart
	bs   *imaplib.BodyStructure
}

// partID renders a part's number: [1 2] is "1.2".
func partID(path []int) string {
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

// parsePartID reads an attachment id back into a part number.
func parsePartID(id string) ([]int, error) {
	bad := fmt.Errorf("attachment_id %q is not a part number — use an id from get_conversation or list_attachments (\"2\", \"1.2\")", id)
	fields := strings.Split(strings.TrimSpace(id), ".")
	path := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 {
			return nil, bad
		}
		path = append(path, n)
	}
	if len(path) == 0 {
		return nil, bad
	}
	return path, nil
}

func (p messagePart) mediaType() string {
	return strings.ToLower(p.bs.MIMEType + "/" + p.bs.MIMESubType)
}

// filename is the part's file name: the one its headers give, decoded; for a
// part without one, a name made of its number and type, so that every
// attachment can be saved under some name.
func (p messagePart) filename() string {
	if name := strings.TrimSpace(p.declaredName()); name != "" {
		return name
	}
	if strings.EqualFold(p.bs.MIMEType, "message") && p.bs.Envelope != nil && strings.TrimSpace(p.bs.Envelope.Subject) != "" {
		return emlFileName(p.bs.Envelope.Subject)
	}
	return "attachment-" + partID(p.path) + extensionFor(p.mediaType())
}

// declaredName reads the name a part's headers give: the Content-Disposition
// filename, else the Content-Type name. Servers hand the parameters on in
// two forms — decoded, or as the message wrote them, which may be RFC 2231's
// extended form (filename*=utf-8”…, also split into filename*0*, *1*) or an
// RFC 2047 encoded-word in any charset. Both are read.
func (p messagePart) declaredName() string {
	for _, source := range []struct {
		params map[string]string
		key    string
	}{{p.bs.DispositionParams, "filename"}, {p.bs.Params, "name"}} {
		if name := paramValue(source.params, source.key); name != "" {
			return name
		}
	}
	return ""
}

// paramValue reads one parameter out of a set a server reported, undoing
// RFC 2231 and RFC 2047 encoding.
func paramValue(params map[string]string, key string) string {
	if value, ok := extendedParam(params, key); ok {
		return value
	}
	value := ""
	for k, v := range params {
		if strings.EqualFold(k, key) {
			value = v
		}
	}
	if decoded, err := headerWords.DecodeHeader(value); err == nil {
		return decoded
	}
	return value
}

// extendedParam reads a parameter written in RFC 2231's extended form:
// key*=charset'language'percent-encoded, or split into numbered pieces
// (key*0*, key*1*, key*2 — a piece with a trailing * is percent-encoded, the
// first of those names the charset). Go's mime package reads the form too,
// but only in UTF-8 and ASCII; mail names its files in other charsets as
// well.
func extendedParam(params map[string]string, key string) (string, bool) {
	type piece struct {
		index   int
		encoded bool
		value   string
	}
	var pieces []piece
	for k, v := range params {
		k = strings.ToLower(k)
		if !strings.HasPrefix(k, key+"*") {
			continue
		}
		rest := k[len(key)+1:] // "", "0", "0*", "12*"
		p := piece{value: v}
		if strings.HasSuffix(rest, "*") || rest == "" {
			p.encoded = true
			rest = strings.TrimSuffix(rest, "*")
		}
		if rest != "" {
			n, err := strconv.Atoi(rest)
			if err != nil || n < 0 {
				continue
			}
			p.index = n
		}
		pieces = append(pieces, p)
	}
	if len(pieces) == 0 {
		return "", false
	}
	sort.Slice(pieces, func(i, j int) bool { return pieces[i].index < pieces[j].index })

	charset := ""
	var raw []byte
	for i, p := range pieces {
		value := p.value
		if !p.encoded {
			raw = append(raw, value...)
			continue
		}
		if i == 0 {
			// charset'language'value
			if parts := strings.SplitN(value, "'", 3); len(parts) == 3 {
				charset, value = parts[0], parts[2]
			}
		}
		decoded, err := url.PathUnescape(value)
		if err != nil {
			decoded = value
		}
		raw = append(raw, decoded...)
	}
	return decodeCharset(raw, charset), true
}

// headerWords decodes RFC 2047 encoded-words in the charsets mail uses, not
// only the three Go's mime package knows by itself.
var headerWords = &mime.WordDecoder{CharsetReader: charsetReader}

// charsetReader converts text in a named charset to UTF-8.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(charset)
	if err != nil {
		return nil, fmt.Errorf("unknown charset %q", charset)
	}
	return enc.NewDecoder().Reader(input), nil
}

func init() {
	// go-imap decodes the subjects and names of envelopes and structures
	// through this hook; without it, a subject in windows-1252 or koi8-r
	// stays an encoded-word.
	imaplib.CharsetReader = charsetReader
}

// extensionFor is the file name extension for the types mail carries most,
// the same on every system — the operating system's own table differs from
// one machine to the next and names text/plain ".conf" on some.
func extensionFor(mediaType string) string {
	switch mediaType {
	case "text/plain":
		return ".txt"
	case "text/html":
		return ".html"
	case "text/calendar":
		return ".ics"
	case "text/csv":
		return ".csv"
	case "text/xml", "application/xml":
		return ".xml"
	case "application/json":
		return ".json"
	case "application/pdf":
		return ".pdf"
	case "application/zip":
		return ".zip"
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "message/rfc822":
		return ".eml"
	}
	return ""
}

func (p messagePart) info() imapAttachmentInfo {
	return imapAttachmentInfo{
		ID:          partID(p.path),
		Filename:    p.filename(),
		ContentType: p.mediaType(),
		Size:        int64(p.bs.Size),
		IsInline:    strings.EqualFold(p.bs.Disposition, "inline") || (p.bs.Disposition == "" && p.bs.Id != ""),
	}
}

// isFile reports a part its sender meant as a file: marked as an attachment,
// or carrying a file name.
func (p messagePart) isFile() bool {
	return strings.EqualFold(p.bs.Disposition, "attachment") || strings.TrimSpace(p.declaredName()) != ""
}

// isBodyText reports a text/plain or text/html part that is not a file.
func (p messagePart) isBodyText() bool {
	return !p.isFile() && (p.mediaType() == "text/plain" || p.mediaType() == "text/html")
}

// splitParts sorts the leaves of a message's structure into the parts that
// make up its text and the attachments.
//
// The text is every text/plain or text/html part that is not a file, in the
// order of the message — a message may carry text, a picture, and more text.
// Only where the message itself offers one text in several formats
// (multipart/alternative) is one of them taken: the plain one, else the HTML
// one. Every other leaf is an attachment: files, inline pictures, attached
// messages (one attachment each, whatever they contain).
func splitParts(bs *imaplib.BodyStructure) (texts, attachments []messagePart) {
	if bs == nil {
		return nil, nil
	}
	var walk func(part *imaplib.BodyStructure, path []int, wantText bool)
	walk = func(part *imaplib.BodyStructure, path []int, wantText bool) {
		if !strings.EqualFold(part.MIMEType, "multipart") {
			p := messagePart{path: path, bs: part}
			switch {
			case !p.isBodyText():
				attachments = append(attachments, p)
			case wantText:
				texts = append(texts, p)
			}
			return
		}
		chosen := -1 // not an alternative: every child may carry text
		if wantText && strings.EqualFold(part.MIMESubType, "alternative") {
			chosen = preferredAlternative(part)
		}
		for i, child := range part.Parts {
			childPath := append(append([]int(nil), path...), i+1)
			walk(child, childPath, wantText && (chosen < 0 || chosen == i))
		}
	}
	if strings.EqualFold(bs.MIMEType, "multipart") {
		walk(bs, nil, true)
	} else {
		walk(bs, []int{1}, true)
	}
	return texts, attachments
}

// preferredAlternative picks the child of a multipart/alternative whose text
// is shown: the first that holds plain text, else the first that holds HTML,
// else the first.
func preferredAlternative(alt *imaplib.BodyStructure) int {
	holds := func(bs *imaplib.BodyStructure, mediaType string) bool {
		found := false
		bs.Walk(func(_ []int, part *imaplib.BodyStructure) bool {
			p := messagePart{bs: part}
			if !strings.EqualFold(part.MIMEType, "multipart") && p.isBodyText() && p.mediaType() == mediaType {
				found = true
			}
			return !found
		})
		return found
	}
	for _, mediaType := range []string{"text/plain", "text/html"} {
		for i, child := range alt.Parts {
			if holds(child, mediaType) {
				return i
			}
		}
	}
	return 0
}

// findPart returns the leaf with the given number.
func findPart(bs *imaplib.BodyStructure, path []int) *messagePart {
	var found *messagePart
	if bs == nil {
		return nil
	}
	bs.Walk(func(p []int, part *imaplib.BodyStructure) bool {
		if found == nil && !strings.EqualFold(part.MIMEType, "multipart") && partID(p) == partID(path) {
			found = &messagePart{path: append([]int(nil), p...), bs: part}
		}
		return found == nil
	})
	return found
}

// --- Fetching ---

// fetchStructures reads the MIME structure of the given messages of the
// selected mailbox.
func fetchStructures(c *imapclient.Client, uids []uint32) (map[uint32]*imaplib.BodyStructure, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	seqSet := new(imaplib.SeqSet)
	seqSet.AddNum(uids...)
	messages := make(chan *imaplib.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seqSet, []imaplib.FetchItem{imaplib.FetchBodyStructure, imaplib.FetchUid}, messages)
	}()
	structures := make(map[uint32]*imaplib.BodyStructure, len(uids))
	for msg := range messages {
		if msg.BodyStructure != nil {
			structures[msg.Uid] = msg.BodyStructure
		}
	}
	if err := <-done; err != nil {
		return structures, fmt.Errorf("UID FETCH BODYSTRUCTURE: %w", err)
	}
	return structures, nil
}

// fetchSection reads one part of a message of the selected mailbox as the
// server holds it, still in its transfer encoding; a nil path is the whole
// message. The \Seen flag is left alone.
func fetchSection(c *imapclient.Client, uid uint32, path []int) ([]byte, error) {
	sections, err := fetchSectionSet(c, []uint32{uid}, [][]int{path}, 0)
	if err != nil {
		return nil, err
	}
	data, ok := sections[uid][partID(path)]
	if !ok {
		return nil, fmt.Errorf("the server returned no part %s for message %d", partID(path), uid)
	}
	return data, nil
}

// peekSection names a part of a message for a fetch that leaves the \Seen
// flag alone (BODY.PEEK); limit > 0 asks for the first limit bytes.
func peekSection(path []int, limit int) *imaplib.BodySectionName {
	section := &imaplib.BodySectionName{BodyPartName: imaplib.BodyPartName{Path: path}, Peek: true}
	if limit > 0 {
		section.Partial = []int{0, limit}
	}
	return section
}

// messageContent is what the reading tools show of a message.
type messageContent struct {
	text        string
	attachments []imapAttachmentInfo
	parts       []messagePart // the attachments' parts, in the same order
	// structured is false for a message the server gave no structure for:
	// its text was taken from the whole message, and what it has attached
	// is not known.
	structured bool
	// incomplete says what of the message's text is missing, where a part
	// of it could not be fetched: an empty or shortened text must not read
	// as what the message says.
	incomplete string
	// cut is true where the text is incomplete because mux stopped at one
	// of its limits (imapTextMaxSize, imapMaxTextParts), not because the
	// server failed to deliver.
	cut bool
}

// imapMaxTextParts bounds the text parts read of one message. A message is
// one or two as a rule; one built of hundreds would otherwise turn a single
// call into hundreds of megabytes fetched.
const imapMaxTextParts = 16

// fetchContents reads text and attachment list of the given messages of the
// selected mailbox. The text is fetched part by part, within one budget of
// imapBodyMaxSize per message, so an attachment costs nothing here. A message whose structure the
// server does not report is read whole, as before the structure was used. A
// message the server returns nothing for — gone in the meantime — has no
// entry. Partial results come back alongside an error.
func fetchContents(c *imapclient.Client, uids []uint32) (map[uint32]messageContent, error) {
	contents := make(map[uint32]messageContent, len(uids))
	structures, err := fetchStructures(c, uids)

	// Messages that keep their text in the same parts are read with one
	// FETCH: in most conversations that is every message ("1", or "1.1").
	type layout struct {
		paths [][]int
		uids  []uint32
	}
	layouts := map[string]*layout{}
	var order []string // first-seen, so the fetches are the same on every run
	texts := map[uint32][]messagePart{}
	skipped := map[uint32]int{}
	var whole []uint32
	for _, uid := range uids {
		bs := structures[uid]
		if bs == nil {
			whole = append(whole, uid)
			continue
		}
		parts, attachments := splitParts(bs)
		if len(parts) > imapMaxTextParts {
			skipped[uid] = len(parts) - imapMaxTextParts
			parts = parts[:imapMaxTextParts]
		}
		content := messageContent{parts: attachments, structured: true}
		for _, p := range attachments {
			content.attachments = append(content.attachments, p.info())
		}
		contents[uid] = content
		texts[uid] = parts
		if len(parts) == 0 {
			continue
		}
		ids := make([]string, len(parts))
		paths := make([][]int, len(parts))
		for i, p := range parts {
			ids[i], paths[i] = partID(p.path), p.path
		}
		key := strings.Join(ids, ",")
		if layouts[key] == nil {
			layouts[key] = &layout{paths: paths}
			order = append(order, key)
		}
		layouts[key].uids = append(layouts[key].uids, uid)
	}

	for _, key := range order {
		l := layouts[key]
		// One budget for a message's text, shared by its parts: what is
		// shown is bounded by imapTextMaxSize whatever the number of parts.
		// One byte more is asked for than is used: a part that fills the
		// limit exactly is then told from one that goes on.
		limit := imapBodyMaxSize / len(l.paths)
		sections, ferr := fetchSectionSet(c, l.uids, l.paths, limit+1)
		if ferr != nil && err == nil {
			err = ferr
		}
		for _, uid := range l.uids {
			content := contents[uid]
			pieces := make([]string, 0, len(l.paths))
			missing, cut := 0, false
			for i, path := range l.paths {
				raw, ok := sections[uid][partID(path)]
				if !ok {
					missing++
					continue
				}
				text, partCut := decodeTextPart(raw, texts[uid][i].bs, limit)
				pieces = append(pieces, text)
				cut = cut || partCut
			}
			var joinCut bool
			content.text, joinCut = joinTexts(pieces)
			cut = cut || joinCut
			switch {
			case cut && missing == 0 && skipped[uid] == 0:
				ids := make([]string, len(l.paths))
				for i, path := range l.paths {
					ids[i] = partID(path)
				}
				content.incomplete = fmt.Sprintf("the text is longer than what is shown (about %d KiB are) — get_attachment reads a text part in full by its number (the text is part %s)", imapTextMaxSize>>10, strings.Join(ids, ", "))
				content.cut = true
			case missing > 0 && ferr != nil:
				content.incomplete = fmt.Sprintf("%d of the message's %d text part(s) could not be read: %v", missing, len(l.paths), ferr)
			case missing > 0:
				content.incomplete = fmt.Sprintf("the server returned %d of the message's %d text part(s) only", len(l.paths)-missing, len(l.paths))
			case skipped[uid] > 0:
				content.incomplete = fmt.Sprintf("the message has %d more text parts than the %d shown — get_attachment reads any part by its number", skipped[uid], imapMaxTextParts)
				content.cut = true
			}
			contents[uid] = content
		}
	}

	if len(whole) > 0 {
		bodies, cut, ferr := fetchBodies(c, whole)
		if ferr != nil && err == nil {
			err = ferr
		}
		for uid, text := range bodies {
			content := messageContent{text: text}
			if cut[uid] {
				content.incomplete = fmt.Sprintf("the text is longer than what is shown (about %d KiB are), and the server reports no structure for this message, so its parts cannot be read one by one", imapTextMaxSize>>10)
				content.cut = true
			}
			contents[uid] = content
		}
	}
	return contents, err
}

// fetchSectionSet reads several parts of each of the given messages in one
// FETCH: by message and part number, the first limit bytes of each.
func fetchSectionSet(c *imapclient.Client, uids []uint32, paths [][]int, limit int) (map[uint32]map[string][]byte, error) {
	sections := make([]*imaplib.BodySectionName, len(paths))
	items := []imaplib.FetchItem{imaplib.FetchUid}
	for i, path := range paths {
		sections[i] = peekSection(path, limit)
		items = append(items, sections[i].FetchItem())
	}
	seqSet := new(imaplib.SeqSet)
	seqSet.AddNum(uids...)
	messages := make(chan *imaplib.Message, len(uids))
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seqSet, items, messages)
	}()
	out := make(map[uint32]map[string][]byte, len(uids))
	var readErr error
	for msg := range messages {
		for i, section := range sections {
			r := msg.GetBody(section)
			if r == nil {
				continue
			}
			data, err := io.ReadAll(r)
			if err != nil {
				readErr = err
				continue
			}
			if out[msg.Uid] == nil {
				out[msg.Uid] = map[string][]byte{}
			}
			out[msg.Uid][partID(paths[i])] = data
		}
	}
	if err := <-done; err != nil {
		return out, fmt.Errorf("UID FETCH BODY: %w", err)
	}
	return out, readErr
}

// joinTexts puts a message's text parts together in their order, a blank
// line between them, and cuts the whole at imapTextMaxSize; cut says so.
func joinTexts(parts []string) (text string, cut bool) {
	if len(parts) == 1 {
		text = parts[0] // one part: exactly as it is
	} else {
		var kept []string
		for _, p := range parts {
			if strings.TrimSpace(p) != "" {
				kept = append(kept, strings.TrimRight(p, "\r\n"))
			}
		}
		text = strings.Join(kept, "\r\n\r\n")
	}
	if len(text) > imapTextMaxSize {
		return strings.ToValidUTF8(text[:imapTextMaxSize], ""), true
	}
	return text, false
}

// decodeTextPart turns a text part as transferred into text: transfer
// encoding undone, charset converted to UTF-8, HTML reduced to its text,
// cut at imapTextMaxSize. limit is how many bytes of the part count (one
// more was asked for); cut reports that the text does not reach the part's
// end.
func decodeTextPart(raw []byte, bs *imaplib.BodyStructure, limit int) (text string, cut bool) {
	if limit > 0 && len(raw) > limit {
		raw, cut = raw[:limit], true
	}
	// A part cut off by the size limit ends in the middle of its encoding;
	// what decodes up to there is the text.
	data, _ := io.ReadAll(io.LimitReader(decodeTransferEncoding(bytes.NewReader(raw), bs.Encoding), imapTextMaxSize+1))
	if len(data) > imapTextMaxSize {
		data, cut = data[:imapTextMaxSize], true
	}
	if cut {
		// Only here: a text that was not cut ends where its author ended it.
		data = withoutCutRune(data)
	}
	text = decodeCharset(data, bs.Params["charset"])
	if strings.EqualFold(bs.MIMESubType, "html") {
		text = stripHTMLTags(text)
	}
	return text, cut
}

// decodeCharset converts text in the named charset to UTF-8, and does not
// take the name at its word where the bytes say otherwise — labels are wrong
// often enough:
//
//   - bytes that are valid UTF-8 are UTF-8, also under a Western single-byte
//     label (Latin-1, windows-1252, US-ASCII under any of their names), an
//     unknown one or none: text in those charsets does not form such
//     sequences by chance;
//   - a label mux knows is applied otherwise;
//   - bytes that fit no label — none given, one nobody knows, or "utf-8"
//     over bytes that are not — are read as windows-1252, the charset of the
//     old Western mail that gets its label wrong.
func decodeCharset(data []byte, charset string) string {
	charset = strings.TrimSpace(charset)
	enc, _ := htmlindex.Get(charset) // nil: no label, or one nobody knows
	name := ""
	if enc != nil {
		name, _ = htmlindex.Name(enc)
	}
	// htmlindex reads Latin-1 and US-ASCII in all their spellings as
	// windows-1252, as browsers do.
	western := enc == nil || name == "windows-1252" || name == "iso-8859-15"

	if utf8.Valid(data) && (western || name == "utf-8") {
		return string(data)
	}
	if enc != nil && name != "utf-8" {
		if out, err := enc.NewDecoder().Bytes(data); err == nil {
			return string(out)
		}
	}
	if w1252, err := htmlindex.Get("windows-1252"); err == nil {
		if out, err := w1252.NewDecoder().Bytes(data); err == nil {
			return string(out)
		}
	}
	return strings.ToValidUTF8(string(data), "")
}

// withoutCutRune drops the start of a UTF-8 character that the end of data
// cuts off: a lead byte among the last three bytes with fewer continuation
// bytes after it than it announces. It is for text a size limit has cut, and
// only for that: in text that ends where its author ended it, such a byte is
// a letter of an old single-byte charset ("José").
func withoutCutRune(data []byte) []byte {
	for back := 1; back <= 3 && back <= len(data); back++ {
		b := data[len(data)-back]
		if b&0xC0 == 0x80 {
			continue // a continuation byte: its lead lies further back
		}
		need := 0
		switch {
		case b&0xE0 == 0xC0:
			need = 2
		case b&0xF0 == 0xE0:
			need = 3
		case b&0xF8 == 0xF0:
			need = 4
		}
		if need > back {
			return data[:len(data)-back]
		}
		break
	}
	return data
}

// --- Handlers ---

func (im *IMAP) handleListAttachments(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	uid, err := uidArg(req, true)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		msg, _, err := im.messageStructure(c, folderArg, uid)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		_, parts := splitParts(msg.BodyStructure)
		infos := make([]imapAttachmentInfo, 0, len(parts))
		for _, p := range parts {
			infos = append(infos, p.info())
		}
		return imapJSONResult(infos)
	})
}

// messageStructure selects the folder (read-only) and reads the structure
// and the envelope of one message in it.
func (im *IMAP) messageStructure(c *imapclient.Client, folderArg string, uid uint32) (*imaplib.Message, string, error) {
	mailbox, err := sourceFolder(c, folderArg)
	if err != nil {
		return nil, "", err
	}
	if _, err := c.Select(mailbox, true); err != nil {
		return nil, "", fmt.Errorf("SELECT %s: %w", mailbox, err)
	}
	seqSet := new(imaplib.SeqSet)
	seqSet.AddNum(uid)
	messages := make(chan *imaplib.Message, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seqSet, []imaplib.FetchItem{imaplib.FetchBodyStructure, imaplib.FetchEnvelope, imaplib.FetchUid}, messages)
	}()
	var found *imaplib.Message
	for msg := range messages {
		if msg.Uid == uid {
			found = msg
		}
	}
	if err := <-done; err != nil {
		return nil, "", fmt.Errorf("UID FETCH BODYSTRUCTURE: %w", err)
	}
	switch {
	case found == nil:
		hint := ""
		if mailbox == inboxName {
			hint = " — a UID belongs to the folder it was read in; a message in another folder needs that folder named"
		}
		return nil, "", fmt.Errorf("no message with UID %d in %s%s", uid, mailbox, hint)
	case found.BodyStructure == nil:
		return nil, "", fmt.Errorf("the server reports no structure for message %d in %s, so its parts cannot be addressed", uid, mailbox)
	}
	return found, mailbox, nil
}

// attachmentOrigin names the message an attachment was taken from. A UID
// means something only together with its folder; the subject and the sender
// in the result let the caller see that it got the message it meant.
func attachmentOrigin(msg *imaplib.Message, mailbox string) map[string]any {
	origin := map[string]any{"folder": mailbox, "uid": msg.Uid}
	if env := msg.Envelope; env != nil {
		origin["subject"] = strings.TrimSpace(env.Subject)
		if len(env.From) > 0 {
			origin["sender"] = addrString(env.From[0])
		}
		if !env.Date.IsZero() {
			origin["date"] = env.Date.Format(time.RFC3339)
		}
	}
	return origin
}

func (im *IMAP) handleGetAttachment(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	uid, err := uidArg(req, true)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	attID := req.GetString("attachment_id", "")
	if strings.TrimSpace(attID) == "" {
		return mcp.NewToolResultError("uid and attachment_id are required"), nil
	}
	path, err := parsePartID(attID)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// Checked before the download: a destination that cannot be used (not
	// absolute, already there, "blob" without a store) fails without a round
	// trip. writeOutputFile's O_EXCL stays the authority.
	outputFile := strings.TrimSpace(req.GetString("output_file", ""))
	if outputFile != "" {
		if _, err := validateOutputFile(ctx, outputFile); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	toPath := outputFile != "" && !wantsBlobOutput(outputFile)
	inline := !toPath && blobStore == nil
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		msg, mailbox, err := im.messageStructure(c, folderArg, uid)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		part := findPart(msg.BodyStructure, path)
		if part == nil {
			return mcp.NewToolResultError(fmt.Sprintf("message %d in %s has no part %s — list_attachments shows its attachments", uid, mailbox, partID(path))), nil
		}
		info := part.info()
		origin := attachmentOrigin(msg, mailbox)
		isBase64 := strings.EqualFold(strings.TrimSpace(part.bs.Encoding), "base64")

		// The part arrives in memory as a whole (the IMAP library reads a
		// literal at once), so a size that cannot be delivered is refused
		// before the download. The server's size is the encoded one: base64
		// in lines of 76 carries 57 bytes in 78.
		estimate := int64(part.bs.Size)
		if isBase64 {
			estimate = estimate / 78 * 57
		}
		switch {
		case inline && estimate > imapInlineAttachmentMax:
			return mcp.NewToolResultError(imapInlineTooLarge(info)), nil
		case !toPath && !inline && estimate > blobStore.MaxBlob():
			return mcp.NewToolResultError(fmt.Sprintf("attachment %q is too large for a blob (about %s, the store takes %s per blob) — pass output_file with an absolute path on the machine running mux instead", info.Filename, blob.FormatSize(estimate), blob.FormatSize(blobStore.MaxBlob()))), nil
		}

		raw, err := fetchSection(c, uid, part.path)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		content, err := decodeTransfer(raw, strings.ToLower(strings.TrimSpace(part.bs.Encoding)))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("attachment %q (part %s) does not decode as %s: %v — the message is damaged at this part; as_attachment on a forward passes it on as it is", info.Filename, info.ID, part.bs.Encoding, err)), nil
		}

		switch {
		case toPath:
			written, n, err := writeOutputFile(ctx, outputFile, bytes.NewReader(content))
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return imapJSONResult(map[string]any{
				"id":           info.ID,
				"filename":     info.Filename,
				"contentType":  info.ContentType,
				"size":         n,
				"message":      origin,
				"path":         written,
				"bytesWritten": n,
				"note":         fmt.Sprintf("Saved to %s on the machine running mux (%d bytes).", written, n),
			})

		case inline:
			if int64(len(content)) > imapInlineAttachmentMax {
				return mcp.NewToolResultError(imapInlineTooLarge(info)), nil
			}
			// A struct, not a map: json sorts map keys, which would put a
			// megabyte of base64 ahead of the name and the note — and a
			// client that shortens a long result keeps only the start.
			return imapJSONResult(struct {
				ID           string         `json:"id"`
				Filename     string         `json:"filename"`
				ContentType  string         `json:"contentType"`
				Size         int            `json:"size"`
				Message      map[string]any `json:"message"`
				Note         string         `json:"note"`
				ContentBytes string         `json:"contentBytes"`
			}{info.ID, info.Filename, info.ContentType, len(content), origin,
				"No blob store (this mux serves stdio without its HTTP listener), so the bytes follow inline as base64. Pass output_file with an absolute path on the machine running mux to save the file there instead.",
				base64.StdEncoding.EncodeToString(content)})
		}

		stored, err := storeBytesAsBlob(content, blob.Meta{Name: info.Filename, ContentType: info.ContentType, Source: "imap"})
		if err != nil {
			if errors.Is(err, blob.ErrTooLarge) {
				return mcp.NewToolResultError(fmt.Sprintf("store attachment: %v — pass output_file with an absolute path on the machine running mux instead", err)), nil
			}
			return mcp.NewToolResultError(fmt.Sprintf("store attachment: %v", err)), nil
		}
		data, err := json.MarshalIndent(map[string]any{
			"id":          info.ID,
			"filename":    info.Filename,
			"contentType": info.ContentType,
			"size":        len(content),
			"message":     origin,
			"blob":        stored.ID,
			"blobUrl":     blobStore.URL(stored.ID),
			"blobRef":     blob.Ref(stored.ID),
			"blobExpires": stored.Expires.UTC().Format(time.RFC3339),
			"note":        blobReference(stored),
		}, "", "  ")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// An image small enough to look at goes into the result as image
		// content as well; an empty one gets no image part — a client may
		// refuse it.
		isImage := strings.HasPrefix(info.ContentType, "image/") && !strings.Contains(info.ContentType, "svg")
		if isImage && len(content) > 0 && int64(len(content)) <= blobInlineImageMax {
			return imageBlobResult(string(data), content, info.ContentType, nil), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	})
}

func imapInlineTooLarge(info imapAttachmentInfo) string {
	return fmt.Sprintf("attachment %q is too large to return inline (the limit is %s, and this mux serves stdio without a blob store) — pass output_file with an absolute path on the machine running mux", info.Filename, blob.FormatSize(imapInlineAttachmentMax))
}

package tools

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	imaplib "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// Folders of an IMAP account: finding the ones with a role (Drafts, Sent,
// Trash, Archive), moving conversations between folders, creating and
// deleting folders.

// Special-use mailbox attributes (RFC 6154) and the names tried when a server
// marks none of its mailboxes.
const (
	specialUseDrafts  = `\Drafts`
	specialUseSent    = `\Sent`
	specialUseTrash   = `\Trash`
	specialUseArchive = `\Archive`
	specialUseAll     = `\All`
)

var (
	draftsFolderNames  = []string{"Drafts", "INBOX.Drafts", "Draft", "Entwürfe"}
	sentFolderNames    = []string{"Sent", "INBOX.Sent", "Sent Items", "Sent Messages", "Gesendet", "Gesendete Objekte", "Gesendete Elemente"}
	trashFolderNames   = []string{"Trash", "INBOX.Trash", "Deleted Messages", "Deleted Items", "Papierkorb", "Gelöschte Objekte", "Gelöschte Elemente"}
	archiveFolderNames = []string{"Archive", "INBOX.Archive", "Archives", "Archiv"}

	// protectedSpecialUse are the attributes of folders delete_folder leaves
	// alone: mail clients and the server itself rely on them.
	protectedSpecialUse = []string{specialUseDrafts, specialUseSent, specialUseTrash, specialUseArchive, specialUseAll, `\Junk`, `\Flagged`, `\Important`}
)

const inboxName = "INBOX"

// logger is mux's log for this mailbox: every record written through it
// carries the account it concerns. Everything a tool changes in the mailbox —
// a move, a folder created or deleted, a draft stored, a message sent —
// leaves a record, so the owner of the machine can see afterwards what an
// agent did there. Free-form values (folder names, addresses, IDs) are
// attributes, never part of the message: they come from outside and must not
// be able to forge a further record.
func (im *IMAP) logger() *slog.Logger {
	return imapLog.With("account", im.user)
}

// --- The mailbox list ---

// mailboxList is the account's mailboxes as one LIST reports them.
type mailboxList struct {
	boxes []*imaplib.MailboxInfo
}

// listAllMailboxes reads every mailbox of the account.
func listAllMailboxes(c *imapclient.Client) (*mailboxList, error) {
	mailboxes := make(chan *imaplib.MailboxInfo, 50)
	done := make(chan error, 1)
	go func() {
		done <- c.List("", "*", mailboxes)
	}()
	l := &mailboxList{}
	for mbox := range mailboxes {
		l.boxes = append(l.boxes, mbox)
	}
	if err := <-done; err != nil {
		return nil, fmt.Errorf("LIST: %w", err)
	}
	return l, nil
}

// find returns the mailbox called name: the one spelled exactly so, else the
// only one that matches without regard to case (INBOX is case-insensitive by
// RFC 3501, and "archive" for "Archive" should not be a dead end). nil when
// there is none, or when case alone cannot decide between two.
func (l *mailboxList) find(name string) *imaplib.MailboxInfo {
	box, _ := l.lookup(name)
	return box
}

// lookup is find with the reason: nil and nil for a name no mailbox has, nil
// and an error naming the candidates when only their case tells them apart.
func (l *mailboxList) lookup(name string) (*imaplib.MailboxInfo, error) {
	var folded []*imaplib.MailboxInfo
	for _, b := range l.boxes {
		if b.Name == name {
			return b, nil
		}
		if strings.EqualFold(b.Name, name) {
			folded = append(folded, b)
		}
	}
	switch len(folded) {
	case 0:
		return nil, nil
	case 1:
		return folded[0], nil
	}
	names := make([]string, len(folded))
	for i, b := range folded {
		names[i] = strconv.Quote(b.Name)
	}
	return nil, fmt.Errorf("folder %q matches %s, which differ only in case — write the name exactly", name, strings.Join(names, " and "))
}

// special returns the mailbox the server marks with the special-use
// attribute attr, else the first existing one of the fallback names. Only
// mailboxes that can hold messages count.
func (l *mailboxList) special(attr string, fallback ...string) string {
	for _, b := range l.boxes {
		if hasFlag(b.Attributes, attr) && !hasFlag(b.Attributes, imaplib.NoSelectAttr) {
			return b.Name
		}
	}
	for _, name := range fallback {
		for _, b := range l.boxes {
			if b.Name == name && !hasFlag(b.Attributes, imaplib.NoSelectAttr) {
				return b.Name
			}
		}
	}
	return ""
}

func (l *mailboxList) drafts() string { return l.special(specialUseDrafts, draftsFolderNames...) }
func (l *mailboxList) sent() string   { return l.special(specialUseSent, sentFolderNames...) }
func (l *mailboxList) trash() string  { return l.special(specialUseTrash, trashFolderNames...) }
func (l *mailboxList) archive() string {
	return l.special(specialUseArchive, archiveFolderNames...)
}

// selectable resolves a folder argument to a mailbox that can hold messages.
func (l *mailboxList) selectable(name string) (string, error) {
	box, err := l.lookup(name)
	if err != nil {
		return "", err
	}
	if box == nil {
		return "", fmt.Errorf("folder %q not found — list_mailboxes shows the folders", name)
	}
	if hasFlag(box.Attributes, imaplib.NoSelectAttr) {
		return "", fmt.Errorf("folder %q only groups other folders (\\Noselect) and holds no messages", box.Name)
	}
	return box.Name, nil
}

// hasChildren reports whether another mailbox lies below name.
func (l *mailboxList) hasChildren(box *imaplib.MailboxInfo) bool {
	if box.Delimiter == "" {
		return false
	}
	prefix := box.Name + box.Delimiter
	for _, b := range l.boxes {
		if strings.HasPrefix(b.Name, prefix) {
			return true
		}
	}
	return false
}

// inboxPrefix is "INBOX" plus the delimiter on accounts whose folders all
// live below the inbox (Courier, Dovecot with that namespace), where a
// folder cannot be created at the top level; "" otherwise.
func (l *mailboxList) inboxPrefix() string {
	prefix := ""
	others := 0
	for _, b := range l.boxes {
		if strings.EqualFold(b.Name, inboxName) {
			if b.Delimiter != "" {
				prefix = b.Name + b.Delimiter
			}
			continue
		}
		others++
	}
	if prefix == "" || others == 0 {
		return ""
	}
	for _, b := range l.boxes {
		if !strings.EqualFold(b.Name, inboxName) && !strings.HasPrefix(b.Name, prefix) {
			return ""
		}
	}
	return prefix
}

// folderArgDescription documents the folder argument of the tools that act
// on a conversation.
const folderArgDescription = "Folder the conversation lies in, as list_mailboxes names it (default: the inbox)"

// sourceFolder resolves the folder a tool reads from or acts in: the inbox
// without the argument — no LIST needed —, otherwise a mailbox of the
// account.
func sourceFolder(c *imapclient.Client, arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.EqualFold(arg, inboxName) {
		return inboxName, nil
	}
	boxes, err := listAllMailboxes(c)
	if err != nil {
		return "", err
	}
	return boxes.selectable(arg)
}

// --- Moving messages ---

// moveConversation moves every message of a conversation from one mailbox to
// another and returns how many there were.
func (im *IMAP) moveConversation(ctx context.Context, c *imapclient.Client, convID, from, to string) (int, error) {
	thread, err := im.findConversation(c, from, convID)
	if err != nil {
		return 0, err
	}
	return len(thread), im.moveThread(ctx, c, thread, from, to)
}

// moveThread moves the given messages of the mailbox from to the mailbox to.
// ctx is the tool call's, for the record of the move.
func (im *IMAP) moveThread(ctx context.Context, c *imapclient.Client, thread []imapMsg, from, to string) error {
	status, err := c.Select(from, false)
	if err != nil {
		return fmt.Errorf("SELECT %s (read-write): %w", from, err)
	}
	if status.ReadOnly {
		// Without this, a server that lets COPY through and refuses the
		// STORE would leave a second set of copies behind on every try.
		return fmt.Errorf("%s is read-only on this server — nothing can be moved out of it", from)
	}
	if err := im.moveUIDs(c, uidSeqSet(thread), to); err != nil {
		im.logger().WarnContext(ctx, "moving messages failed", "count", len(thread), "from", from, "to", to, logging.Err(err))
		return err
	}
	im.logger().InfoContext(ctx, "messages moved", "count", len(thread), "from", from, "to", to)
	return nil
}

// moveUIDs moves messages of the selected mailbox to dest: with MOVE (RFC
// 6851) where the server has it — one step, nothing left behind when it
// fails —, otherwise by COPY, \Deleted and an expunge of the copied messages
// (removeUIDs).
func (im *IMAP) moveUIDs(c *imapclient.Client, seqSet *imaplib.SeqSet, dest string) error {
	if ok, err := c.Support("MOVE"); err == nil && ok && !im.withoutMove {
		if err := c.UidMove(seqSet, dest); err != nil {
			return fmt.Errorf("MOVE to %s: %w", dest, err)
		}
		return nil
	}
	if err := c.UidCopy(seqSet, dest); err != nil {
		return fmt.Errorf("COPY to %s: %w", dest, err)
	}
	if err := im.removeUIDs(c, seqSet); err != nil {
		// Said plainly, because a retry would copy them a second time.
		return fmt.Errorf("the messages were copied to %s, but removing them from their folder failed: %w — they are in both places now; do not move them again, remove the leftovers instead", dest, err)
	}
	return nil
}

// removeUIDs flags the given messages of the selected mailbox \Deleted and
// expunges them, and only them (expungeUIDs).
func (im *IMAP) removeUIDs(c *imapclient.Client, seqSet *imaplib.SeqSet) error {
	// Before the flag is set: whatever is flagged \Deleted now is someone
	// else's.
	others, err := otherDeleted(c)
	if err != nil {
		return err
	}
	if err := flagDeleted(c, seqSet); err != nil {
		return err
	}
	return im.expungeUIDs(c, seqSet, others)
}

// flagDeleted flags the given messages of the selected mailbox \Deleted.
func flagDeleted(c *imapclient.Client, seqSet *imaplib.SeqSet) error {
	item := imaplib.FormatFlagsOp(imaplib.AddFlags, true)
	if err := c.UidStore(seqSet, item, []interface{}{imaplib.DeletedFlag}, nil); err != nil {
		return fmt.Errorf("STORE \\Deleted: %w", err)
	}
	return nil
}

// hasUIDPlus reports whether the server can expunge messages by UID.
func hasUIDPlus(c *imapclient.Client) bool {
	ok, err := c.Support("UIDPLUS")
	return err == nil && ok
}

// otherDeleted returns the messages of the selected mailbox that are flagged
// \Deleted already — by another client that flags and expunges later. Only a
// server without UIDPLUS needs the answer (expungeUIDs); with it, nil.
func otherDeleted(c *imapclient.Client) ([]uint32, error) {
	if hasUIDPlus(c) {
		return nil, nil
	}
	criteria := imaplib.NewSearchCriteria()
	criteria.WithFlags = []string{imaplib.DeletedFlag}
	uids, err := awaited(c, func() ([]uint32, error) { return c.UidSearch(criteria) })
	if err != nil {
		return nil, fmt.Errorf("SEARCH DELETED: %w", err)
	}
	return uids, nil
}

// expungeUIDs removes the given \Deleted messages of the selected mailbox,
// and no others. With UID EXPUNGE (UIDPLUS, RFC 4315) that is one command.
// Plain EXPUNGE removes every message flagged \Deleted, so on a server
// without UIDPLUS the flag is taken off the others — the messages another
// client had marked — for the moment of the expunge and set again after it:
// nothing mux did not mean to remove is removed, and should the connection
// break in between, those messages are merely unmarked.
func (im *IMAP) expungeUIDs(c *imapclient.Client, seqSet *imaplib.SeqSet, others []uint32) error {
	if hasUIDPlus(c) {
		status, err := c.Execute(&commands.Uid{Cmd: uidExpunge{seqSet}}, nil)
		if err == nil {
			err = status.Err()
		}
		if err != nil {
			return fmt.Errorf("UID EXPUNGE: %w", err)
		}
		return nil
	}

	spared := new(imaplib.SeqSet)
	for _, uid := range others {
		if !seqSet.Contains(uid) {
			spared.AddNum(uid)
		}
	}
	if !spared.Empty() {
		item := imaplib.FormatFlagsOp(imaplib.RemoveFlags, true)
		if err := c.UidStore(spared, item, []interface{}{imaplib.DeletedFlag}, nil); err != nil {
			return fmt.Errorf("the folder holds other messages marked for deletion, and they could not be set aside (%w) — nothing was expunged", err)
		}
	}
	expungeErr := c.Expunge(nil)
	if !spared.Empty() {
		item := imaplib.FormatFlagsOp(imaplib.AddFlags, true)
		if err := c.UidStore(spared, item, []interface{}{imaplib.DeletedFlag}, nil); err != nil {
			im.logger().Warn("messages another client had marked for deletion in this folder lost that mark, none of them was removed", logging.Err(err))
		}
	}
	if expungeErr != nil {
		return fmt.Errorf("EXPUNGE: %w", expungeErr)
	}
	return nil
}

// uidExpunge is the EXPUNGE of UID EXPUNGE (RFC 4315), wrapped in a UID
// command: go-imap v1 has no command for it.
type uidExpunge struct{ seqSet *imaplib.SeqSet }

func (cmd uidExpunge) Command() *imaplib.Command {
	return &imaplib.Command{Name: "EXPUNGE", Arguments: []interface{}{cmd.seqSet}}
}

// uidSeqSet creates a UID sequence set from a message slice.
func uidSeqSet(msgs []imapMsg) *imaplib.SeqSet {
	seqSet := new(imaplib.SeqSet)
	for _, m := range msgs {
		seqSet.AddNum(m.UID)
	}
	return seqSet
}

// --- Handlers: archive, delete, move ---

func (im *IMAP) handleArchiveConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		from, err := boxes.sourceOrInbox(folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		to := imapArchiveFolder(c, boxes)
		if to == "" {
			return mcp.NewToolResultError(noRoleFolder("Archive", specialUseArchive, archiveFolderNames)), nil
		}
		if to == from {
			return mcp.NewToolResultError(fmt.Sprintf("the conversation already lies in %s, the folder archive_conversation moves to", to)), nil
		}

		n, err := im.moveConversation(ctx, c, convID, from, to)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return imapJSONResult(map[string]any{
			"archived": n,
			"from":     from,
			"folder":   to,
		})
	})
}

// imapArchiveFolder is where archive_conversation moves to: the account's
// Archive folder; on Gmail, which has none, All Mail — moving a message
// there takes it out of the inbox and keeps it, which is what Gmail's own
// archive does. Never Trash: providers empty it after some weeks, and an
// archive that deletes is none. (Until the folders were found by their
// special-use attribute, a missing Archive folder fell back to Trash by
// name; with \Trash recognised everywhere, that fallback would have reached
// every such account.)
func imapArchiveFolder(c *imapclient.Client, boxes *mailboxList) string {
	gmail, err := c.Support("X-GM-EXT-1")
	return archiveTarget(boxes, err == nil && gmail)
}

// archiveTarget picks the archive folder from the list. Elsewhere than on
// Gmail a folder marked \All is not taken: it may be a view over the other
// folders that accepts no mail.
func archiveTarget(boxes *mailboxList, gmail bool) string {
	if folder := boxes.archive(); folder != "" {
		return folder
	}
	if gmail {
		return boxes.special(specialUseAll)
	}
	return ""
}

// handleDeleteConversation moves messages to Trash instead of permanent deletion (C9).
func (im *IMAP) handleDeleteConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	if convID == "" {
		return mcp.NewToolResultError("conversation_id is required"), nil
	}
	folderArg := req.GetString("folder", "")

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		from, err := boxes.sourceOrInbox(folderArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		to := boxes.trash()
		if to == "" {
			return mcp.NewToolResultError(noRoleFolder("Trash", `\Trash`, trashFolderNames)), nil
		}
		if to == from {
			return mcp.NewToolResultError(fmt.Sprintf("the conversation already lies in %s, the Trash folder — mux does not delete mail for good", to)), nil
		}

		n, err := im.moveConversation(ctx, c, convID, from, to)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return imapJSONResult(map[string]any{
			"deleted": n,
			"from":    from,
			"folder":  to,
		})
	})
}

// sourceOrInbox resolves a folder argument against the list: the inbox
// without the argument.
func (l *mailboxList) sourceOrInbox(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		arg = inboxName
	}
	return l.selectable(arg)
}

// noRoleFolder is the error for an account without the folder a tool moves
// to. It names both ways mux looks for it, and the way out.
func noRoleFolder(role, attrs string, names []string) string {
	return fmt.Sprintf("no %s folder found: the server marks none as %s, and none of the usual names exists (%s) — create one with create_folder (list_mailboxes shows where this account keeps its folders)",
		role, attrs, strings.Join(names, ", "))
}

func (im *IMAP) handleMoveConversation(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	convID, _ := req.RequireString("conversation_id")
	target := strings.TrimSpace(req.GetString("folder", ""))
	if convID == "" || target == "" {
		return mcp.NewToolResultError("conversation_id and folder are required"), nil
	}
	sourceArg := req.GetString("source_folder", "")
	create := req.GetBool("create", false)

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		from, err := boxes.sourceOrInbox(sourceArg)
		if err != nil {
			return mcp.NewToolResultError("source_folder: " + err.Error()), nil
		}

		to := ""
		box, err := boxes.lookup(target)
		switch {
		case err != nil:
			return mcp.NewToolResultError(err.Error()), nil
		case box != nil:
			if to, err = boxes.selectable(box.Name); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if to == from {
				return mcp.NewToolResultError(fmt.Sprintf("source and target are both %s", to)), nil
			}
		case !create:
			return mcp.NewToolResultError(fmt.Sprintf("folder %q not found — pass create=true to create it, or see list_mailboxes", target)), nil
		default:
			if err := validNewFolderName(target); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}

		thread, err := im.findConversation(c, from, convID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// Drafts is the folder send_draft sends from. Only what is a draft
		// goes there: a received message filed under Drafts would sit one
		// step away from being sent in this account's name, as its sender
		// wrote it.
		// A folder this call creates under one of the usual names becomes
		// the Drafts folder with it.
		becomesDrafts := to == "" && boxes.drafts() == "" && slices.Contains(draftsFolderNames, target)
		if (to != "" && to == boxes.drafts()) || becomesDrafts {
			if to == "" {
				to = target // for the message; nothing is created
			}
			for _, m := range thread {
				if !hasFlag(m.Flags, imaplib.DraftFlag) {
					return telemetry.Refuse(ctx, telemetry.RefusedPolicy, fmt.Sprintf("%s is the Drafts folder, and message %d of the conversation is not a draft (it lacks the \\Draft flag) — mux moves only drafts there. To send what a message says, forward it or write a new one", to, m.UID)), nil
				}
			}
			if becomesDrafts {
				to = "" // drafts only: create it below
			}
		}

		out := map[string]any{"moved": len(thread), "from": from}
		if to == "" {
			// Created only now that there is something to move into it.
			warning, err := im.createFolder(ctx, c, boxes, target)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			to = target
			out["created"] = true
			if warning != "" {
				out["warnings"] = []string{warning}
			}
		}
		if err := im.moveThread(ctx, c, thread, from, to); err != nil {
			if out["created"] == true {
				return mcp.NewToolResultError(fmt.Sprintf("%v (the folder %s was created and is empty)", err, to)), nil
			}
			return mcp.NewToolResultError(err.Error()), nil
		}
		out["to"] = to
		return imapJSONResult(out)
	})
}

// --- Handlers: folders ---

// validNewFolderName refuses names that cannot become a folder of their own:
// empty, the inbox, control characters, and the LIST wildcards, which would
// make the folder unaddressable in patterns.
func validNewFolderName(name string) error {
	if name == "" {
		return fmt.Errorf("the folder name must not be empty")
	}
	if strings.EqualFold(name, inboxName) {
		return fmt.Errorf("%s is the inbox and always exists", inboxName)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("folder name %q contains a control character", name)
		}
		if r == '*' || r == '%' {
			return fmt.Errorf("folder name %q contains %q, the wildcard of IMAP's LIST", name, string(r))
		}
	}
	return nil
}

// createHint is what a failed CREATE adds on an account whose folders all
// live below the inbox, for a name that is not: where the folder can go.
func createHint(boxes *mailboxList, name string) string {
	prefix := boxes.inboxPrefix()
	if prefix == "" || strings.HasPrefix(name, prefix) {
		return ""
	}
	return fmt.Sprintf(" — this account keeps its folders below the inbox, try %q", prefix+name)
}

// createFolder creates the mailbox name and subscribes to it, as mail
// clients do — an unsubscribed folder stays hidden in many of them. It
// returns a warning when only the subscription failed. ctx is the tool call's,
// for the record of the folder.
func (im *IMAP) createFolder(ctx context.Context, c *imapclient.Client, boxes *mailboxList, name string) (warning string, err error) {
	if err := c.Create(name); err != nil {
		return "", fmt.Errorf("CREATE %s: %w%s", name, err, createHint(boxes, name))
	}
	im.logger().InfoContext(ctx, "folder created", "folder", name)
	if err := c.Subscribe(name); err != nil {
		return fmt.Sprintf("created, but subscribing to %s failed: %v — some mail clients show only subscribed folders", name, err), nil
	}
	return "", nil
}

func (im *IMAP) handleCreateFolder(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name := strings.TrimSpace(req.GetString("name", ""))
	if err := validNewFolderName(name); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		box, err := boxes.lookup(name)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if box != nil {
			// Asking for a folder that is there is not an error: the caller
			// wanted it to exist.
			return imapJSONResult(map[string]any{"folder": box.Name, "created": false, "note": "the folder already exists"})
		}
		warning, err := im.createFolder(ctx, c, boxes, name)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		out := map[string]any{"folder": name, "created": true}
		if warning != "" {
			out["warnings"] = []string{warning}
		}
		return imapJSONResult(out)
	})
}

// handleDeleteFolder deletes a folder that holds nothing. IMAP's DELETE
// removes a mailbox with every message in it, past the Trash folder; every
// other tool of this type moves mail to Trash instead of destroying it, and
// this one keeps to that: a folder with messages or subfolders, the inbox
// and the folders with a role are refused.
func (im *IMAP) handleDeleteFolder(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name := strings.TrimSpace(req.GetString("name", ""))
	if name == "" {
		return mcp.NewToolResultError("name is required"), nil
	}

	return im.withClient(ctx, func(c *imapclient.Client) (*mcp.CallToolResult, error) {
		boxes, err := listAllMailboxes(c)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		box, err := boxes.lookup(name)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if box == nil {
			return mcp.NewToolResultError(fmt.Sprintf("folder %q not found — list_mailboxes shows the folders", name)), nil
		}
		if strings.EqualFold(box.Name, inboxName) {
			return telemetry.Refuse(ctx, telemetry.RefusedProtected, "the inbox cannot be deleted"), nil
		}
		for _, attr := range protectedSpecialUse {
			if hasFlag(box.Attributes, attr) {
				return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("%s is marked %s by the server — mux does not delete a folder with a role", box.Name, attr)), nil
			}
		}
		for _, role := range []struct{ name, folder string }{
			{"Drafts", boxes.drafts()}, {"Sent", boxes.sent()}, {"Trash", boxes.trash()}, {"Archive", boxes.archive()},
		} {
			if role.folder == box.Name {
				return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("%s is the account's %s folder — mux does not delete a folder with a role", box.Name, role.name)), nil
			}
		}
		if boxes.hasChildren(box) {
			return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("%s has subfolders — delete those first", box.Name)), nil
		}
		if !hasFlag(box.Attributes, imaplib.NoSelectAttr) {
			// The count and the DELETE are two commands: a message delivered
			// in between would go with the folder. IMAP offers no way to
			// delete a mailbox only if it is empty.
			st, err := c.Status(box.Name, []imaplib.StatusItem{imaplib.StatusMessages})
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("STATUS %s: %v", box.Name, err)), nil
			}
			if st.Messages > 0 {
				return telemetry.Refuse(ctx, telemetry.RefusedProtected, fmt.Sprintf("%s holds %d message(s) — deleting the folder would destroy them for good. Move them first (move_conversation with source_folder, or delete_conversation with folder to put them in Trash), then delete the empty folder", box.Name, st.Messages)), nil
			}
		}

		if err := c.Delete(box.Name); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("DELETE %s: %v", box.Name, err)), nil
		}
		im.logger().InfoContext(ctx, "folder deleted", "folder", box.Name)
		// The subscription outlives the mailbox on many servers and would
		// show clients a folder that is gone. Not worth a warning when the
		// server has already dropped it.
		_ = c.Unsubscribe(box.Name)
		return imapJSONResult(map[string]any{"deleted": box.Name})
	})
}

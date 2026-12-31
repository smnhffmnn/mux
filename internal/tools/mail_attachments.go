package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/blob"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// The attachments argument of the tools that write mail (the draft tools of
// microsoft-graph, the draft and send tools of imap): files the agent
// uploaded to mux as blobs (blob:<id>), or paths where agent and mux share a
// disk. This file reads and validates the argument. What a type does with
// the files, and which sizes it takes, is the type's own.

// inputAttachment is one validated entry of an attachments argument.
type inputAttachment struct {
	path        string
	name        string
	contentType string
	size        int64
	modTime     time.Time  // when the file was last written, as seen at validation
	blob        *blob.Info // set for a blob:<id> entry; deleted once the file has been used
	given       string     // the entry as the agent wrote it, for the result
}

// attachmentsOption is the schema of the attachments argument: strings, or
// objects with file and an optional name.
func attachmentsOption(description string) mcp.ToolOption {
	return mcp.WithArray("attachments",
		mcp.Description(description),
		mcp.Items(map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string", "description": "blob:<id> or an absolute path"},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"file": map[string]any{"type": "string", "description": "blob:<id> or an absolute path"},
						"name": map[string]any{"type": "string", "description": "the attachment's file name (default: the blob's name, or the path's file name)"},
					},
					"required":             []string{"file"},
					"additionalProperties": false,
				},
			},
		}),
	)
}

// parseInputAttachments reads and validates the attachments argument, all of
// it, before anything is written or sent: every file exists, is regular,
// readable and has a name; names are unique within the call. check adds the
// limits of the type (nil: none). The result is nil without the argument.
func parseInputAttachments(req mcp.CallToolRequest, check func(inputAttachment) error) ([]inputAttachment, error) {
	raw, ok := req.GetArguments()["attachments"]
	if !ok || raw == nil {
		return nil, nil
	}
	entries, err := attachmentEntries(raw)
	if err != nil {
		return nil, err
	}
	files := make([]inputAttachment, 0, len(entries))
	seenName := map[string]bool{}
	seenFile := map[string]bool{}
	for _, e := range entries {
		f, err := openInputAttachment(e.file, e.name)
		if err != nil {
			return nil, err
		}
		if check != nil {
			if err := check(f); err != nil {
				return nil, err
			}
		}
		if seenName[strings.ToLower(f.name)] {
			return nil, fmt.Errorf("attachments: two files are named %q — give one of them another name", f.name)
		}
		seenName[strings.ToLower(f.name)] = true
		// The same blob under two names would pass the name check and then
		// fail on the second entry: the first use consumes (deletes) the
		// blob. The same path twice is the same file twice.
		if seenFile[f.path] {
			return nil, fmt.Errorf("attachments: %s is listed twice — one entry per file", f.given)
		}
		seenFile[f.path] = true
		files = append(files, f)
	}
	return files, nil
}

// attachmentEntry is one entry of the argument before validation.
type attachmentEntry struct {
	file string
	name string
}

// attachmentEntries accepts the array of strings and objects the schema
// describes, and — as every list argument of mux does — the same list as a
// JSON string, or a single entry on its own.
func attachmentEntries(raw any) ([]attachmentEntry, error) {
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, nil
		}
		if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "{") {
			var parsed any
			if err := json.Unmarshal([]byte(s), &parsed); err != nil {
				return nil, fmt.Errorf("attachments: not a JSON list: %w", err)
			}
			return attachmentEntries(parsed)
		}
		return []attachmentEntry{{file: s}}, nil
	case []string:
		out := make([]attachmentEntry, 0, len(v))
		for _, s := range v {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, attachmentEntry{file: s})
			}
		}
		return out, nil
	case map[string]any:
		e, err := attachmentObject(v, 0)
		if err != nil {
			return nil, err
		}
		return []attachmentEntry{e}, nil
	case []any:
		out := make([]attachmentEntry, 0, len(v))
		for i, item := range v {
			switch it := item.(type) {
			case string:
				if s := strings.TrimSpace(it); s != "" {
					out = append(out, attachmentEntry{file: s})
				}
			case map[string]any:
				e, err := attachmentObject(it, i)
				if err != nil {
					return nil, err
				}
				out = append(out, e)
			default:
				return nil, fmt.Errorf("attachments[%d] must be a string (blob:<id> or path) or an object {file, name}, got %T", i, item)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("attachments must be a list of blob:<id> references or paths, got %T", raw)
	}
}

func attachmentObject(obj map[string]any, i int) (attachmentEntry, error) {
	var e attachmentEntry
	for k, v := range obj {
		switch k {
		case "file", "name":
			s, ok := v.(string)
			if !ok {
				return e, fmt.Errorf("attachments[%d].%s must be a string, got %T", i, k, v)
			}
			if k == "file" {
				e.file = strings.TrimSpace(s)
			} else {
				e.name = strings.TrimSpace(s)
			}
		default:
			return e, fmt.Errorf("attachments[%d]: unknown key %q — an entry is {\"file\": …, \"name\": …}", i, k)
		}
	}
	if e.file == "" {
		return e, fmt.Errorf("attachments[%d]: file is required (blob:<id> or an absolute path)", i)
	}
	return e, nil
}

// openInputAttachment validates one entry the way the other upload paths do
// (YouTrack attach, multipart uploads): blob or absolute path, existing,
// regular, readable, with a usable file name.
func openInputAttachment(given, nameOverride string) (inputAttachment, error) {
	var f inputAttachment
	clean, blobInfo, err := blobInputFile(given, "attachments")
	if err != nil {
		return f, err
	}
	if blobInfo == nil {
		clean = filepath.Clean(config.ExpandHome(given))
		if !filepath.IsAbs(clean) {
			return f, fmt.Errorf("attachments: %q must be blob:<id> or an absolute path", given)
		}
	}
	fi, err := os.Stat(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return f, fmt.Errorf("attachments: %s not found (resolved on the machine running mux)", clean)
		}
		return f, fmt.Errorf("attachments: %s is not usable: %w", clean, err)
	}
	if blobInfo == nil && insideOwnConfig(clean) {
		return f, &attachmentRefusal{fmt.Sprintf("attachments: %s lies in mux's own configuration directory, which holds its credentials — mux attaches no file from there", clean)}
	}
	if blobInfo == nil && insideOwnState(clean) {
		return f, &attachmentRefusal{errOwnFiles("attachments", clean).Error()}
	}
	if !fi.Mode().IsRegular() {
		return f, fmt.Errorf("attachments: %s is not a regular file", clean)
	}
	name := nameOverride
	if name == "" {
		if blobInfo != nil {
			name = blobInfo.Name
			if name == "" {
				return f, fmt.Errorf("attachments: blob %s has no name — upload it with a name (X-Blob-Name or ?name=), or give one in the entry: {\"file\": \"blob:%s\", \"name\": \"…\"}", blobInfo.ID, blobInfo.ID)
			}
		} else {
			name = filepath.Base(clean)
		}
	}
	if err := validAttachmentName(name); err != nil {
		return f, fmt.Errorf("attachments: %w", err)
	}
	fh, err := os.Open(clean)
	if err != nil {
		return f, fmt.Errorf("attachments: %s is not readable: %w", clean, err)
	}
	ct := detectFileContentType(name, fh)
	fh.Close()
	if blobInfo != nil && blobInfo.ContentType != "" && blobInfo.ContentType != "application/octet-stream" {
		ct = blobInfo.ContentType
	}
	display := given
	if blobInfo != nil {
		display = blobDisplay(blobInfo)
	}
	return inputAttachment{path: clean, name: name, contentType: ct, size: fi.Size(), modTime: fi.ModTime(), blob: blobInfo, given: display}, nil
}

// attachmentRefusal is the error for a file mux does not attach because of
// where it lies: in its own configuration directory or its own state
// directory. It is a rule, not a fault of the arguments, and the call that
// meets it is recorded as refused (markAttachmentRefusal).
type attachmentRefusal struct{ message string }

func (e *attachmentRefusal) Error() string { return e.message }

// markAttachmentRefusal records the call as refused when err — what
// parseInputAttachments returned — says that a file lies where mux reads
// none from. The tools that take the attachments argument call it with the
// error before they report it; any other error is left as it is.
func markAttachmentRefusal(ctx context.Context, err error) {
	var refused *attachmentRefusal
	if errors.As(err, &refused) {
		telemetry.MarkRefused(ctx, telemetry.RefusedPath, refused.message)
	}
}

// insideOwnConfig reports whether path lies in mux's configuration directory
// — the connection list, and on machines without a keyring the secrets of
// every connection. A path argument reads whatever mux can read, and that is
// documented; these files are the one place where the reach of a single
// mailbox or drive would become the reach of everything mux is connected
// to. The output directory inside it is exempt: a stdio instance without a
// blob store writes its results there, and attaching them is the point.
//
// The question is put to the file system, not to the spelling of the path:
// the directories above the file are compared with the configuration
// directory by identity. A link, another case on a file system that ignores
// case, a second mount point of the same volume — all of them name the same
// directory, and all of them are refused.
func insideOwnConfig(path string) bool {
	// A hard link is the same file under another name — elsewhere, or in the
	// output directory: the files that lie directly in the configuration
	// directory (the configuration, the secrets, their backups) are
	// recognised by what they are, wherever the name is.
	if sameAsFileIn(path, config.Dir()) {
		return true
	}
	// The configuration that was loaded, wherever it lies: --config may
	// name a file outside the directory.
	if loaded := config.LoadedPath(); loaded != "" {
		if resolveExisting(path) == resolveExisting(loaded) || strings.EqualFold(filepath.Clean(path), loaded) {
			return true
		}
		if a, err := os.Stat(path); err == nil {
			if b, err := os.Stat(loaded); err == nil && os.SameFile(a, b) {
				return true
			}
		}
	}
	return liesIn(path, config.Dir()) && !liesWithin(path, defaultOutputDir()) && !below(path, defaultOutputDir())
}

// below reports whether path lies under dir by its name alone. It answers
// for a directory that does not exist yet — the default output directory
// before the first result is written to it.
func below(path, dir string) bool {
	rel, err := filepath.Rel(resolveExisting(dir), resolveExisting(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// liesWithin reports whether dir is one of the directories above path, as
// the file system sees it. path need not exist: what does exist of it is
// resolved, so a file that is yet to be created below a link into dir is
// found to lie there.
func liesWithin(path, dir string) bool {
	target, err := os.Stat(dir)
	if err != nil {
		return false // no such directory, nothing lies in it
	}
	path = resolveExisting(path)
	for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
		if fi, err := os.Stat(parent); err == nil && os.SameFile(fi, target) {
			return true
		}
		if parent == filepath.Dir(parent) {
			return false
		}
	}
}

// resolveExisting resolves the links in the part of path that exists and
// appends the rest as it stands.
func resolveExisting(path string) string {
	rest := ""
	for p := path; ; {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// validAttachmentName keeps an attachment's file name a file name: no path
// separators, no control characters, not empty.
func validAttachmentName(name string) error {
	if name == "" {
		return errors.New("an attachment's name must not be empty")
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("attachment name %q must not contain / or \\", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("attachment name %q contains a control character", name)
		}
	}
	return nil
}

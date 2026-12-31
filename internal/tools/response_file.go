package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// outputLog reports files that tools write on the machine running mux.
var outputLog = logging.For("output")

// validateOutputFile expands and checks an output_file argument, returning the
// path to write to. Callers use it *before* firing a request whose result is
// expensive to reproduce — a paid generation must not be thrown away because
// the destination was unusable all along.
//
// The same checks run again in writeOutputFile (through saveResponseToFile,
// or called directly with bytes a tool already holds), which is the
// authority: O_EXCL there decides the race, this is only the early exit.
//
// One of its errors is a refusal rather than an unusable argument — a path
// in mux's own state directory — and marks the call as refused.
func validateOutputFile(ctx context.Context, outputFile string) (string, error) {
	if wantsBlobOutput(outputFile) {
		if blobStore == nil {
			return "", errors.New("output_file \"blob\": no blob store — this mux serves stdio without its HTTP listener; pass an absolute path instead")
		}
		return blobOutputSentinel, nil
	}
	clean := filepath.Clean(config.ExpandHome(outputFile))
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("output_file must be an absolute path: %s", outputFile)
	}
	if insideOwnFiles(clean) {
		err := errOwnFiles("output_file", clean)
		telemetry.MarkRefused(ctx, telemetry.RefusedPath, err.Error())
		return "", err
	}
	if _, err := os.Stat(clean); err == nil {
		return "", fmt.Errorf("output_file already exists (refusing to overwrite): %s", clean)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("output_file is not usable: %w", err)
	}
	return clean, nil
}

// saveResponseToFile streams an HTTP response body to a file and returns metadata.
// Used by connectors when output_file is set on a successful (2xx) response.
// contentType is what the response actually carries — pass the sniffed type when
// the server declared none.
//
// Safety: absolute path required, O_EXCL refuses to overwrite. This blocks
// open-then-clobber on a known path but is not a sandbox — a confused caller
// can still write into anywhere they have permission for, and a hostile
// directory symlink on the parent path could redirect the write.
func saveResponseToFile(resp *http.Response, contentType, outputFile string) (*mcp.CallToolResult, error) {
	return saveResponseToFileWithNote(resp, contentType, outputFile, "")
}

// saveResponseToFileWithNote is saveResponseToFile with an extra line in the
// result — used to report what was uploaded when the response of an upload is
// itself written to disk.
func saveResponseToFileWithNote(resp *http.Response, contentType, outputFile, note string) (*mcp.CallToolResult, error) {
	return saveResponseToFileNamed(resp, contentType, outputFile, note, "")
}

// saveResponseToFileNamed is saveResponseToFileWithNote for a caller that
// knows what the file is called (an attachment's name): with output_file
// "blob" the blob carries that name, so the agent sees it and a later
// attach has one.
func saveResponseToFileNamed(resp *http.Response, contentType, outputFile, note, name string) (*mcp.CallToolResult, error) {
	// "blob": the caller wants the bytes from mux, not on mux's disk.
	if wantsBlobOutput(outputFile) {
		return storeResponseAsBlob(resp, contentType, name, "output_file", note, false)
	}
	clean, n, err := writeOutputFile(responseContext(resp), outputFile, resp.Body)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(responseFileResult(resp, contentType, clean, n, note)), nil
}

// writeOutputFile writes src to a new file at outputFile — an absolute path
// (~ expanded) that must not exist yet; missing directories are created. It
// returns the cleaned path and the bytes written. The errors are the
// messages tool results carry.
//
// Safety as for saveResponseToFile: O_EXCL refuses to overwrite and decides
// the race with validateOutputFile's early check; it is not a sandbox. A
// half-written file is removed, so a retry is not blocked by O_EXCL.
func writeOutputFile(ctx context.Context, outputFile string, src io.Reader) (string, int64, error) {
	expanded := config.ExpandHome(outputFile)
	clean := filepath.Clean(expanded)
	if !filepath.IsAbs(clean) {
		return "", 0, fmt.Errorf("output_file must be an absolute path: %s", expanded)
	}
	if insideOwnFiles(clean) {
		telemetry.MarkRefused(ctx, telemetry.RefusedPath, errOwnFiles("output_file", clean).Error())
		return "", 0, errOwnFiles("output_file", clean)
	}

	if err := os.MkdirAll(filepath.Dir(clean), 0o755); err != nil {
		return "", 0, fmt.Errorf("create directory: %w", err)
	}

	f, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", 0, fmt.Errorf("output_file already exists (refusing to overwrite): %s", clean)
		}
		return "", 0, fmt.Errorf("create file: %w", err)
	}

	n, err := writeAndClose(f, src)
	if err != nil {
		os.Remove(clean)
		return "", 0, fmt.Errorf("write file: %w", err)
	}
	recordFileWritten(ctx, clean, n)
	return clean, n, nil
}

// recordFileWritten records that a tool left a file on the disk of the
// machine running mux — at a path a tool argument named, or in the output
// directory of a stdio instance. An agent decides these paths, and what it
// writes may come from outside (a mail attachment, a download); the record is
// what lets the owner of the machine see afterwards what landed where. It
// goes to the activity of the call and, as one line, to the log.
//
// Every place that writes a file for a tool calls this once the file is
// complete.
func recordFileWritten(ctx context.Context, path string, n int64) {
	telemetry.FileWritten(ctx, path, n)
	// Logged under the call, not under the request that fetched the
	// content: the records of a call are found by the ID of the call.
	outputLog.InfoContext(telemetry.CallContext(ctx), "file written", "path", path, "bytes", n)
}

// responseContext returns the context of the request a response answers: the
// context of the tool call the request was made for. A response built by hand
// has none.
func responseContext(resp *http.Response) context.Context {
	if resp != nil && resp.Request != nil {
		return resp.Request.Context()
	}
	return context.Background()
}

// insideOwnFiles reports whether path lies in one of mux's own directories:
// the configuration directory, which holds its credentials, or the state
// directory, which holds its log, its activity journal and the blob store.
//
// A path argument reads and writes whatever mux can — that is documented.
// These directories are the exception. A tool that could read there could
// send the credentials of every connection, or the activity of every
// session, somewhere else; one that could write there could plant records
// in the journal or a configuration for the next start.
func insideOwnFiles(path string) bool {
	return insideOwnState(path) || insideOwnConfig(path)
}

// insideOwnState reports whether path lies in mux's state directory.
func insideOwnState(path string) bool {
	// A hard link is the same file under another name, wherever the name
	// is — the output directory included.
	for _, dir := range []string{config.StateDir(), config.LogDir()} {
		if sameAsFileIn(path, dir) {
			return true
		}
	}
	// Where state and configuration share a directory, the directory mux
	// writes results to lies in it. It stays usable.
	if out := defaultOutputDir(); liesWithin(path, out) || below(path, out) {
		return false
	}
	for _, dir := range []string{config.StateDir(), config.LogDir()} {
		if liesIn(path, dir) {
			return true
		}
	}
	return false
}

// liesIn reports whether path lies in dir — as the file system sees it when
// dir exists, by its name when it does not: a directory mux has not created
// yet is its own all the same, and the first file in it must not be one a
// tool put there.
func liesIn(path, dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return belowByName(path, dir)
	}
	return liesWithin(path, dir)
}

// belowByName reports whether path is dir or lies below it, by the names
// alone and whatever their case: nothing is there yet to ask the file
// system about, and on a file system that ignores case "MUX" would become
// the directory. Erring on this side refuses a path next door that differs
// in case only.
func belowByName(path, dir string) bool {
	rel, err := filepath.Rel(strings.ToLower(resolveExisting(dir)), strings.ToLower(resolveExisting(path)))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// sameAsFileIn reports whether path is one of the files that lie directly in
// dir, under another name: a hard link is the same file wherever its name is.
func sameAsFileIn(path, dir string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if own, err := e.Info(); err == nil && os.SameFile(fi, own) {
			return true
		}
	}
	return false
}

func errOwnFiles(argument, path string) error {
	return fmt.Errorf("%s: %s lies in one of mux's own directories — its configuration and credentials, its log and activity journal — where tools neither read nor write", argument, path)
}

// saveResponseToGeneratedFile streams an HTTP response body to a fresh file in
// dir, naming it after pattern (an os.CreateTemp pattern). This is what a
// stdio instance does with binary payload when it has no blob store: the
// agent that spawned it shares the disk, and the path in the result is one
// it can open. requireBody makes an empty body an error.
//
// mux does not delete these files — the caller needs them after the tool
// returns.
func saveResponseToGeneratedFile(resp *http.Response, contentType, dir, pattern string, requireBody bool) (*mcp.CallToolResult, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("create output directory: %v", err)), nil
	}

	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("create output file: %v", err)), nil
	}
	name := f.Name()

	n, err := writeAndClose(f, resp.Body)
	if err != nil {
		os.Remove(name)
		return mcp.NewToolResultError(fmt.Sprintf("write output file: %v", err)), nil
	}
	if n == 0 {
		os.Remove(name)
		if requireBody {
			// A silent 0-byte "success" would only surface much later, e.g.
			// as a mute narration track.
			return mcp.NewToolResultError(fmt.Sprintf("HTTP %d %s: empty response body, nothing written",
				resp.StatusCode, resp.Status)), nil
		}
		return mcp.NewToolResultText(fmt.Sprintf("HTTP %d %s\n\nEmpty response body, nothing written", resp.StatusCode, resp.Status)), nil
	}
	recordFileWritten(responseContext(resp), name, n)

	return mcp.NewToolResultText(responseFileResult(resp, contentType, name, n,
		"No output_file given and no blob store (stdio instance) — written to the mux output directory. Pass output_file to choose the destination.")), nil
}

// writeAndClose copies src into f and closes f either way. Errors from Close
// count as write errors: buffered data and ENOSPC surface only there.
func writeAndClose(f *os.File, src io.Reader) (int64, error) {
	n, err := io.Copy(f, src)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return n, err
}

func responseFileResult(resp *http.Response, contentType, path string, n int64, note string) string {
	result := fmt.Sprintf("HTTP %d %s\n\nSaved to: %s\nContent-Type: %s\nSize: %d bytes",
		resp.StatusCode, resp.Status, path, contentType, n)
	if note != "" {
		result += "\n\n" + note
	}
	return result
}

// sniffContentType returns the response's declared Content-Type, or — when the
// server sent none — one detected from the first bytes of the body. Without it
// a header-less audio response would count as text and get inlined.
//
// The peeked bytes are put back, so resp.Body still reads from the start.
func sniffContentType(resp *http.Response) string {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		return ct
	}

	br := bufio.NewReaderSize(resp.Body, 512)
	head, _ := br.Peek(512)
	// Rewire unconditionally: whatever Peek buffered has to stay readable, and a
	// read error surfaces again on the caller's own read.
	resp.Body = struct {
		io.Reader
		io.Closer
	}{br, resp.Body}

	if len(head) == 0 {
		return ""
	}
	return http.DetectContentType(head)
}

// audioFileExts maps audio media types to file extensions. Covers what the
// audio APIs actually emit; other audio types fall back to their subtype.
var audioFileExts = map[string]string{
	"audio/mpeg":  ".mp3",
	"audio/mp3":   ".mp3",
	"audio/mp4":   ".m4a",
	"audio/aac":   ".aac",
	"audio/ogg":   ".ogg",
	"audio/opus":  ".opus",
	"audio/wav":   ".wav",
	"audio/x-wav": ".wav",
	"audio/wave":  ".wav",
	"audio/flac":  ".flac",
	"audio/basic": ".pcm",
	"audio/l16":   ".pcm",
	"audio/pcm":   ".pcm",
}

// binaryResponseExt reports whether a Content-Type carries payload that must
// not be inlined into a tool result, plus the file extension to store it under.
// Textual types (JSON, XML, text/*, and the application/* text formats below)
// and a missing Content-Type are inlined as before; everything else counts as
// binary.
//
// Only audio types get a meaningful extension — images and other binary
// payloads land as ".bin", because no caller needs better yet. Extend
// audioFileExts (or add a sibling table) when one does.
//
// The extension is derived from the media type, so it comes from a remote
// server: only [a-z0-9.-] survives, the rest degrades to ".bin" — it ends up
// in a blob or file name, and stays boring.
func binaryResponseExt(contentType string) (string, bool) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if mediaType == "" {
		// Parsing failed outright (e.g. two types in one header) — fall back to
		// the raw value. A broken *parameter* still yields a usable media type,
		// which is why the parse result wins whenever it is non-empty.
		mediaType, _, _ = strings.Cut(contentType, ";")
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	}

	if mediaType == "" || isTextualMediaType(mediaType) {
		return "", false
	}
	if ext, ok := audioFileExts[mediaType]; ok {
		return ext, true
	}

	// Only audio subtypes double as a usable extension (audio/webm → .webm).
	// Everything else — octet-stream and friends — stays ".bin".
	subtype, ok := strings.CutPrefix(mediaType, "audio/")
	if !ok {
		return ".bin", true
	}
	subtype = strings.TrimPrefix(subtype, "x-")
	if subtype == "" {
		return ".bin", true
	}
	for _, r := range subtype {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
		default:
			return ".bin", true
		}
	}
	return "." + subtype, true
}

func isTextualMediaType(mediaType string) bool {
	switch mediaType {
	case "application/json", "application/xml", "application/javascript",
		"application/csv", "application/yaml", "application/x-yaml",
		"application/x-ndjson", "application/ndjson",
		"application/x-www-form-urlencoded":
		return true
	}
	return strings.HasPrefix(mediaType, "text/") ||
		strings.HasSuffix(mediaType, "+json") ||
		strings.HasSuffix(mediaType, "+xml")
}

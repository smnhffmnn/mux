// Package journal stores records as JSON Lines in a file that several mux
// processes may append to at once, keeps the file bounded, and reads it back.
//
// Two files are built on it: the diagnostic log (internal/logging) and the
// activity journal (internal/activity). Both have the same three needs, and
// both had to be solved once rather than twice:
//
//   - Several writers. A desktop app and standalone stdio instances share the
//     state directory. Every record is one write(2) on a descriptor opened
//     with O_APPEND, so lines from different processes never interleave.
//   - Bounded size. A file that has outgrown its limit is copied to
//     "<name>.1" and truncated in place; older generations shift up to
//     "<name>.<n>". Copy and truncate rather than rename, because another
//     process may hold the file open: a rename would drag that descriptor
//     along to the old generation (and fails outright on Windows), while after
//     a truncate an O_APPEND writer simply continues at the new end of file.
//     So that no line falls between the copy and the truncate, every write
//     holds a shared lock on "<name>.lock" and a rotation an exclusive one.
//     The lock is the operating system's (flock, LockFileEx): it ends with the
//     process that holds it, so a crash leaves nothing to clean up.
//   - Readers that cope with that rotation: newest-first across generations,
//     under the same lock for as long as they read the live file, and a
//     follower that picks up after a rotation where it had stopped.
//
// What the lock cannot give: on a file system without locks — some network
// mounts — the processes of one machine write and rotate unprotected, and a
// rotation may lose the lines another process writes while it copies. A
// process that dies in the middle of a rotation leaves a generation missing,
// which the next rotation fills; one that dies between the last two steps
// leaves the content of the live file in generation 1 as well: those lines
// are in the files twice until both copies are rotated out, and a reader
// that can tell its lines apart — the activity journal, by the ID of the
// call — drops the second. A rotation does not wait for the lock: it takes
// it in a moment when nobody reads or writes, and tries again a tenth of a
// second later when there was none. Writers and readers that work without a
// pause between them can hold a rotation off: the file then grows past its
// limit until they let go.
package journal

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxSize is the size at which a file is rotated.
	DefaultMaxSize = 10 * 1024 * 1024
	// DefaultMaxFiles is how many rotated generations are kept next to the
	// live file.
	DefaultMaxFiles = 4

	// lockWait is how long a writer waits for a rotation in another process
	// to finish before it writes without the lock. A rotation copies at
	// most MaxSize bytes on local disk; a writer that waited this long is
	// looking at a process that was stopped mid-rotation, and a line that
	// may be lost is better than a tool call that hangs.
	lockWait = time.Second

	// impatience is how long a writer that has waited lockWait in vain goes
	// on without waiting again. Whatever holds the lock that long will hold
	// it for the next record too, and a second per record is a standstill.
	impatience = 30 * time.Second

	// MaxLine bounds a single record: a journal line is a summary, not a
	// payload. Whoever builds records keeps them below it by capping their
	// fields; WriteLine refuses a longer line, and readers skip one.
	MaxLine = 256 * 1024
)

// Options configures a Writer.
type Options struct {
	// MaxSize is the size in bytes at which the file is rotated.
	// Zero means DefaultMaxSize; negative disables rotation.
	MaxSize int64
	// MaxFiles is the number of rotated generations to keep.
	// Zero means DefaultMaxFiles.
	MaxFiles int
	// Provisional says that the limits are not the final ones: the file is
	// opened before the configuration is read. Nothing is rotated until
	// SetOptions has said what the limits are — a file the configuration
	// allows to be larger must not be rotated by the default.
	Provisional bool
}

func (o Options) maxSize() int64 {
	if o.MaxSize == 0 {
		return DefaultMaxSize
	}
	return o.MaxSize
}

func (o Options) maxFiles() int {
	if o.MaxFiles <= 0 {
		return DefaultMaxFiles
	}
	return o.MaxFiles
}

// Writer appends lines to one file and rotates it when it grows too large.
// It is safe for concurrent use, and several processes may write to the same
// path through Writers of their own.
type Writer struct {
	path string

	mu   sync.Mutex // guards the fields below
	f    *os.File
	lock *os.File // "<path>.lock"; nil when it cannot be used
	// noLock is set once the file system has refused to lock: asking again
	// changes nothing.
	noLock bool
	opts   Options
	// impatientUntil is set after a write waited lockWait for a rotation
	// in another process and it did not end.
	impatientUntil time.Time
	// rotateAfter holds off the next attempt to rotate after one that
	// found the lock taken — by readers, or by another process rotating.
	rotateAfter time.Time
	// broken is set when a write stopped in the middle of a line. The next
	// one that succeeds starts on a line of its own.
	broken bool
}

// Open creates the directory and the file if needed and returns a Writer.
// It does not rotate: the first write looks at the size.
func Open(path string, opts Options) (*Writer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create directory: %w", err)
	}
	f, err := openLive(path)
	if err != nil {
		return nil, err
	}
	w := &Writer{path: path, opts: opts, f: f}
	// Without the lock file the Writer still works; it then writes
	// unlocked, as on a platform without file locks.
	w.lock = openLock(path)
	// Generations written by an earlier version, or copied here by hand,
	// keep the mode they had; make them the owner's alone like the file.
	for _, g := range generations(path) {
		_ = os.Chmod(g.path, 0o600)
	}
	return w, nil
}

func lockPath(path string) string { return path + ".lock" }

func openLive(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	// A file that existed keeps the mode it had; make it the owner's alone.
	_ = f.Chmod(0o600)
	return f, nil
}

func openLock(path string) *os.File {
	lock, err := os.OpenFile(lockPath(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	_ = lock.Chmod(0o600)
	return lock
}

// SetOptions changes the limits. The configuration is read after the first
// records have been written.
func (w *Writer) SetOptions(opts Options) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.opts = opts
}

// Path returns the path of the live file.
func (w *Writer) Path() string { return w.path }

// WriteLine appends line as one record. A trailing newline is added when
// missing; a line longer than MaxLine is refused, because a cut record would
// no longer parse and a reader skips what it cannot parse.
func (w *Writer) WriteLine(line []byte) error {
	if len(line) == 0 {
		return nil
	}
	if line[len(line)-1] != '\n' {
		line = append(line[:len(line):len(line)], '\n')
	}
	if len(line) > MaxLine {
		return fmt.Errorf("record of %d bytes exceeds the journal line limit of %d", len(line), MaxLine)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return errors.New("journal is closed")
	}
	if err := w.check(); err != nil {
		return err
	}
	if w.broken {
		// An earlier write left part of a line behind — a full disk. This
		// record would be glued to it and lost with it.
		line = append([]byte{'\n'}, line...)
	}
	locked := w.acquireShared()
	n, err := w.f.Write(line)
	if locked {
		unlock(w.lock)
	}
	switch {
	case err == nil:
		w.broken = false
	case n > 0:
		w.broken = true
	}
	return err
}

// acquireShared takes the lock for a write, waiting up to lockWait for a
// rotation in another process to end. It reports whether the lock is held.
// A wait that ran out is not repeated for a while: whatever holds the lock
// that long — a process stopped in the middle of a rotation — will hold it
// for the next record too, and a second per record is a standstill.
func (w *Writer) acquireShared() bool {
	if w.lock == nil {
		return false
	}
	patient := time.Now().After(w.impatientUntil)
	deadline := time.Now().Add(lockWait)
	for wait := time.Millisecond; ; wait *= 2 {
		ok, err := tryLock(w.lock, false)
		if ok {
			return true
		}
		if err != nil {
			w.unlockable()
			return false
		}
		if !patient {
			return false
		}
		if time.Now().After(deadline) {
			w.impatientUntil = time.Now().Add(impatience)
			return false
		}
		time.Sleep(min(wait, 50*time.Millisecond))
	}
}

// unlockable notes that the lock is not to be had at all — a file system
// without locks.
func (w *Writer) unlockable() {
	_ = w.lock.Close()
	w.lock, w.noLock = nil, true
}

// Write implements io.Writer for callers that produce exactly one record per
// call, such as an encoder writing a line.
func (w *Writer) Write(p []byte) (int, error) {
	if err := w.WriteLine(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the file. Later writes fail.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	if w.lock != nil {
		_ = w.lock.Close()
		w.lock = nil
	}
	return err
}

// check looks at the file before every write: whether it is still the file
// at the path — and the lock still the lock —, and whether it has reached
// the limit. A stat or two per record; a record is a tool call or a line of
// the log, not a packet.
//
// It returns an error only when there is no file to write to any more and
// none can be made. A rotation is best effort: when a step fails the file
// keeps growing until a later attempt succeeds.
func (w *Writer) check() error {
	fi, err := os.Stat(w.path)
	if own, ownErr := w.f.Stat(); err != nil || ownErr != nil || !os.SameFile(fi, own) {
		// Removed or replaced under the open descriptor — by someone who
		// cleared the journal, with the directory or without it. What is
		// written from here on would go to a file nobody can find.
		if mkErr := os.MkdirAll(filepath.Dir(w.path), 0o700); mkErr != nil {
			return fmt.Errorf("journal directory is gone: %w", mkErr)
		}
		f, openErr := openLive(w.path)
		if openErr != nil {
			return openErr
		}
		_ = w.f.Close()
		w.f = f
		if fi, err = f.Stat(); err != nil {
			return nil
		}
	}
	// The lock is a file too, and goes the same way when someone deletes
	// "everything that begins with the name". Two processes that lock two
	// different files do not keep each other out.
	if !w.noLock {
		held, lockErr := os.Stat(lockPath(w.path))
		var own os.FileInfo
		var ownErr error
		if w.lock != nil {
			own, ownErr = w.lock.Stat()
		}
		if w.lock == nil || lockErr != nil || ownErr != nil || !os.SameFile(held, own) {
			if w.lock != nil {
				_ = w.lock.Close()
			}
			w.lock = openLock(w.path)
		}
	}

	limit := w.opts.maxSize()
	if limit < 0 || w.opts.Provisional || fi.Size() < limit || time.Now().Before(w.rotateAfter) {
		return nil
	}
	if w.lock != nil {
		// Not waited for: a reader has the lock for as long as it reads,
		// another process for as long as it rotates. Either way the next
		// write, a moment later, is as good a time.
		ok, lockErr := tryLock(w.lock, true)
		switch {
		case lockErr != nil:
			w.unlockable()
		case !ok:
			w.rotateAfter = time.Now().Add(rotateRetry)
			return nil
		default:
			defer unlock(w.lock)
		}
	}
	// Under the lock the size is read again: the process that held the lock
	// before us may have rotated already.
	if fi, err := os.Stat(w.path); err != nil || fi.Size() < limit {
		return nil
	}
	if err := rotate(w.path, w.opts.maxFiles(), w.f); err != nil {
		w.rotateAfter = time.Now().Add(rotateRetry)
	}
	return nil
}

// rotateRetry is how long a Writer leaves a rotation alone after an attempt
// that could not be made or did not succeed.
const rotateRetry = 100 * time.Millisecond

// rotate moves the content of path aside as generation 1 and empties path.
//
// The order of the steps is what keeps a failure harmless. The copy goes to
// a temporary name first: a disk that is full fails here, before anything
// else has moved. Then the closed generations shift up to make room — a
// rename each, from the first free number down. With every number taken that
// is the last one, and the oldest generation is replaced; a rotation that
// stopped half way has left a free number, and the next one shifts only up
// to it, so that a rename that keeps failing (on Windows: a reader has the
// file open) costs no generation beyond that first. Only then does the copy
// take the name of generation 1, and only after that is the live file
// truncated.
func rotate(path string, maxFiles int, live *os.File) error {
	tmp := Generation(path, 1) + ".tmp"
	if err := copyFile(path, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	free := maxFiles
	for i := 1; i < maxFiles; i++ {
		if _, err := os.Lstat(Generation(path, i)); errors.Is(err, os.ErrNotExist) {
			free = i
			break
		}
	}
	for i := free - 1; i >= 1; i-- {
		if err := os.Rename(Generation(path, i), Generation(path, i+1)); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, Generation(path, 1)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Emptied through the descriptor that writes to it where that works —
	// it does as long as writing does, whatever has become of the path —
	// and by the path where it does not: on Windows a file opened for
	// appending may not be truncated through its handle.
	err := errors.New("no descriptor")
	if live != nil {
		err = live.Truncate(0)
	}
	if err != nil {
		err = os.Truncate(path, 0)
	}
	if err != nil {
		// The live file keeps its lines, so the copy is taken back: the
		// next attempt would otherwise push another copy in and an old
		// generation out, attempt after attempt.
		_ = os.Remove(Generation(path, 1))
		return err
	}
	// Generations beyond the limit are left from a time when it was higher.
	for _, g := range generations(path) {
		if g.n > maxFiles {
			_ = os.Remove(g.path)
		}
	}
	return err
}

// Generation returns the path of the n-th rotated generation of path;
// generation 0 is the live file itself.
func Generation(path string, n int) string {
	if n == 0 {
		return path
	}
	return path + "." + strconv.Itoa(n)
}

type generation struct {
	n    int
	path string
}

// generations lists the rotated generations of path that exist, newest
// (lowest number) first. A number that is missing — a rotation that stopped
// half way — does not hide the ones after it.
func generations(path string) []generation {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil
	}
	prefix := filepath.Base(path) + "."
	var out []generation
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		n, err := strconv.Atoi(name[len(prefix):])
		if err != nil || n < 1 || strconv.Itoa(n) != name[len(prefix):] {
			continue
		}
		out = append(out, generation{n: n, path: filepath.Join(filepath.Dir(path), name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	return out
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	// The destination has a name anyone could guess. Whatever lies there —
	// what a rotation that died left behind, or a link someone put in its
	// place — is removed, and the file made new: never opened and written
	// through.
	_ = os.Remove(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// MoveAside moves the content of path to dst and empties path, if when still
// says so once no other process can be doing the same: the check and the move
// happen under the exclusive lock of the journal. The content is copied and
// the file truncated, so a process that has it open keeps writing to it. An
// existing dst is never replaced. It reports whether the content was moved.
func MoveAside(path, dst string, when func(path string) bool) (bool, error) {
	lock, err := os.OpenFile(lockPath(path), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		defer lock.Close()
		deadline := time.Now().Add(lockWait)
		for {
			ok, lockErr := tryLock(lock, true)
			if ok {
				defer unlock(lock)
				break
			}
			if lockErr != nil || time.Now().After(deadline) {
				if lockErr == nil {
					// Somebody else is at it. Leave it to them.
					return false, nil
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !when(path) {
		return false, nil
	}
	if _, err := os.Lstat(dst); err == nil {
		return false, nil
	}
	tmp := dst + ".tmp"
	if err := copyFile(path, tmp); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, os.Truncate(path, 0)
}

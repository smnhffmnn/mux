package journal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// Reverse calls fn for every line of the journal at path, newest first: the
// live file from its end to its start, then each rotated generation. It stops
// when fn returns false. Lines are passed without their newline and must not
// be kept after fn returns. A missing file is not an error — a journal nobody
// has written to yet is empty.
func Reverse(path string, fn func(line []byte) bool) error {
	_, err := ReverseFrom(path, fn)
	return err
}

// ReverseFrom is Reverse, and returns where the last whole line of the live
// file ended when it was read: FollowFrom continues there without a line
// lost or seen twice.
//
// The live file is read under the shared lock of the journal, so no rotation
// empties it meanwhile, and the generations are opened under it, so none
// changes its name between being found and being opened. An open generation
// stays what it is whatever is rotated afterwards. fn therefore runs with the
// lock held while lines of the live file are passed: it should collect, and
// leave printing and waiting for later.
func ReverseFrom(path string, fn func(line []byte) bool) (end int64, err error) {
	release := lockShared(path)
	defer release()

	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	live, liveErr := os.Open(path)
	if liveErr != nil && !errors.Is(liveErr, os.ErrNotExist) {
		return 0, liveErr
	}
	if liveErr == nil {
		files = append(files, live)
	}
	for _, g := range generations(path) {
		if f, err := os.Open(g.path); err == nil {
			files = append(files, f)
		}
	}

	for i, f := range files {
		fi, err := f.Stat()
		if err != nil {
			return end, err
		}
		size := fi.Size()
		if f == live {
			// A line is one once its newline is written. A writer in the
			// middle of a line — on Linux a reader can see the first part
			// of a write — has not written it yet: the file is read up to
			// its last newline, and a follower goes on from there.
			size, err = lastNewline(f, size)
			if err != nil {
				return end, err
			}
			end = size
		}
		more, err := reverseFile(f, size, fn)
		if i == 0 {
			// Past the live file — or the first generation, without one —
			// nothing read from here on can change.
			release()
		}
		if err != nil || !more {
			return end, err
		}
	}
	return end, nil
}

// lockShared takes the shared lock of the journal at path, waiting for a
// rotation to finish, and returns the function that gives it back; it may be
// called more than once. Without the lock — a directory the reader may not
// write to, a file system without locks, a rotation that does not end — the
// read goes ahead unprotected.
func lockShared(path string) func() {
	// Opened, not created: where there is no lock file there is no writer
	// to be kept out — a copy of the files from another machine — and a
	// reader leaves nothing behind in the directory it reads.
	lock, err := os.OpenFile(lockPath(path), os.O_RDWR, 0)
	if err != nil {
		return func() {}
	}
	deadline := time.Now().Add(lockWait)
	for wait := time.Millisecond; ; wait *= 2 {
		ok, err := tryLock(lock, false)
		if ok {
			released := false
			return func() {
				if !released {
					released = true
					unlock(lock)
					lock.Close()
				}
			}
		}
		if err != nil || time.Now().After(deadline) {
			lock.Close()
			return func() {}
		}
		time.Sleep(min(wait, 50*time.Millisecond))
	}
}

// lastNewline returns the position behind the last newline in the first
// size bytes of a file: where its last whole line ends.
func lastNewline(f *os.File, size int64) (int64, error) {
	buf := make([]byte, 4096)
	for pos := size; pos > 0; {
		n := min(pos, int64(len(buf)))
		pos -= n
		got, err := f.ReadAt(buf[:n], pos)
		if i := bytes.LastIndexByte(buf[:got], '\n'); i >= 0 {
			return pos + int64(i) + 1, nil
		}
		if int64(got) < n {
			// Shorter than it was: emptied meanwhile.
			if err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
			return 0, nil
		}
	}
	return 0, nil
}

// reverseBlock is how much of a file is read per step when walking backwards.
const reverseBlock = 64 * 1024

// reverseFile walks the first size bytes of a file from their end. It
// reports false once fn asked to stop.
func reverseFile(f *os.File, size int64, fn func([]byte) bool) (more bool, err error) {
	// tail holds the end of a line whose start lies in a block not read yet.
	// It is appended to that block once it arrives.
	var tail []byte
	// skip is set while the walk is inside a line that is too long to be
	// one: its end was dropped, and its start must not pass for a line.
	skip := false
	buf := make([]byte, reverseBlock)
	pos := size
	for pos > 0 {
		n := int64(reverseBlock)
		if pos < n {
			n = pos
		}
		pos -= n
		got, err := f.ReadAt(buf[:n], pos)
		if int64(got) < n {
			// The file is shorter than it was: emptied by a rotation that
			// the lock did not keep out. What it held is in a generation
			// now; nothing here is a line any more.
			if err != nil && !errors.Is(err, io.EOF) {
				return true, err
			}
			return true, nil
		}
		block := append(append([]byte(nil), buf[:n]...), tail...)
		tail = nil
		// Everything before the first newline belongs to a line that started
		// in an earlier block — unless this is the start of the file.
		if pos > 0 {
			first := bytes.IndexByte(block, '\n')
			if first < 0 {
				if skip || len(block) > MaxLine {
					// A line no reader will accept: drop it rather than
					// buffer the file.
					skip = true
					continue
				}
				tail = block
				continue
			}
			tail = append([]byte(nil), block[:first]...)
			block = block[first+1:]
			if skip && len(block) == 0 {
				// The dropped line began right behind this newline, at the
				// start of the block read before: its start is the nothing
				// that is left here.
				skip = false
			}
		}
		for len(block) > 0 {
			i := bytes.LastIndexByte(block, '\n')
			line := block[i+1:]
			if i < 0 {
				block = nil
			} else {
				block = block[:i]
			}
			if skip {
				// The last line of the block is the start of the line that
				// was dropped.
				skip = false
				continue
			}
			if len(line) == 0 || len(line) > MaxLine {
				continue
			}
			if !fn(line) {
				return false, nil
			}
		}
		if len(tail) > MaxLine {
			tail, skip = nil, true
		}
	}
	return true, nil
}

// followPoll is how often Follow looks for new lines.
const followPoll = 250 * time.Millisecond

// Follow calls fn for every line appended to path after the call, until ctx
// is cancelled. Lines are passed without their newline and must not be kept
// after fn returns.
func Follow(ctx context.Context, path string, fn func(line []byte)) error {
	return FollowFrom(ctx, path, -1, fn)
}

// FollowFrom is Follow from a position in the live file: every line that
// begins at or after offset, then every line appended. A negative offset
// means the end of the file as it is now. The file need not exist yet.
//
// A rotation empties the file between two looks. The lines written since the
// last look are then at the end of generation 1, and are read from there
// before the file is read from its start again. What this cannot see is a
// file that is rotated and grows past the old position before the next look
// — a small limit and a writer in a hurry, or a follower that is held up
// for long in fn: lines are lost then, and one may be passed torn.
func FollowFrom(ctx context.Context, path string, offset int64, fn func(line []byte)) error {
	if offset < 0 {
		offset = 0
		if fi, err := os.Stat(path); err == nil {
			offset = fi.Size()
		}
	}
	var (
		// partial holds a line whose newline has not arrived yet.
		partial []byte
		// skip is set inside a line that is too long to be one.
		skip bool
		buf  = make([]byte, 64*1024)
	)
	deliver := func(chunk []byte) {
		for len(chunk) > 0 {
			i := bytes.IndexByte(chunk, '\n')
			if i < 0 {
				if !skip && len(partial)+len(chunk) > MaxLine {
					partial, skip = nil, true
				}
				if !skip {
					partial = append(partial, chunk...)
				}
				return
			}
			line := chunk[:i]
			chunk = chunk[i+1:]
			if skip {
				skip = false
				continue
			}
			if len(partial) > 0 {
				line = append(partial, line...)
				partial = nil
			}
			if len(line) > 0 && len(line) <= MaxLine {
				fn(line)
			}
		}
	}
	// read passes what the file at name holds from the position on, and
	// returns the position it reached.
	read := func(name string, from int64) int64 {
		f, err := os.Open(name)
		if err != nil {
			return from
		}
		defer f.Close()
		for {
			n, err := f.ReadAt(buf, from)
			from += int64(n)
			deliver(buf[:n])
			if err != nil || n == 0 {
				return from
			}
		}
	}

	ticker := time.NewTicker(followPoll)
	defer ticker.Stop()
	// last is the file the position belongs to. A rotation empties the
	// file and keeps it; a file that was deleted and made anew is another
	// file, and what generation 1 holds then is not what was being read.
	//
	// held keeps that file open for as long as the position belongs to it.
	// Two files are told apart by their number, and Linux gives the number
	// of a deleted file to the next one made: only a file that is still
	// open keeps its number to itself.
	var (
		last os.FileInfo
		held *os.File
	)
	drop := func() {
		if held != nil {
			held.Close()
			held = nil
		}
	}
	defer drop()
	for {
		fi, err := os.Stat(path)
		switch {
		case err != nil:
			// Not there, or not there any more: whatever appears is new.
			offset, partial, skip = 0, nil, false
			drop()
		case last != nil && !os.SameFile(last, fi):
			offset, partial, skip = 0, nil, false
			drop()
		case fi.Size() < offset:
			if old, err := os.Stat(Generation(path, 1)); err == nil && old.Size() >= offset {
				read(Generation(path, 1), offset)
			}
			offset, partial, skip = 0, nil, false
		}
		if err == nil {
			last = fi
			if held == nil {
				if f, openErr := os.Open(path); openErr == nil {
					if hi, statErr := f.Stat(); statErr == nil {
						held, last = f, hi
					} else {
						f.Close()
					}
				}
			}
			offset = read(path, offset)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

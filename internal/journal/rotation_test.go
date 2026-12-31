package journal

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readBack(t *testing.T, path string) []string {
	t.Helper()
	var lines []string
	if err := Reverse(path, func(line []byte) bool {
		lines = append(lines, string(line))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	return lines
}

// The file is opened before the configuration is read. Until the limits are
// known nothing is rotated: a file the configuration allows to be larger must
// not be cut by the default.
func TestNothingIsRotatedBeforeTheLimitsAreKnown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mux.log")
	writeFile(t, path, strings.Repeat("x", 4000)+"\n")
	w, err := Open(path, Options{MaxSize: 1000, Provisional: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.WriteLine([]byte("starting")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(Generation(path, 1)); err == nil {
		t.Fatal("rotated by a limit that was not final")
	}
	w.SetOptions(Options{MaxSize: 100000})
	w.WriteLine([]byte("configured"))
	if _, err := os.Stat(Generation(path, 1)); err == nil {
		t.Fatal("rotated below the configured limit")
	}
	w.SetOptions(Options{MaxSize: 1000})
	w.WriteLine([]byte("now"))
	if _, err := os.Stat(Generation(path, 1)); err != nil {
		t.Fatal("not rotated at the configured limit")
	}
}

// A rotation that stopped half way has left a number free. The next one
// shifts up to it and no further, so nothing more is lost, and a reader sees
// past the gap.
func TestRotationFillsAGapAndReadersSeePastIt(t *testing.T) {
	for _, gap := range []int{1, 2, 3} {
		path := filepath.Join(t.TempDir(), "j.jsonl")
		writeFile(t, path, "live\n")
		for n := 1; n <= 4; n++ {
			if n != gap {
				writeFile(t, Generation(path, n), fmt.Sprintf("gen%d\n", n))
			}
		}
		want := []string{"live"}
		for n := 1; n <= 4; n++ {
			if n != gap {
				want = append(want, fmt.Sprintf("gen%d", n))
			}
		}
		if got := readBack(t, path); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("gap at %d: read %v, want %v", gap, got, want)
		}

		if err := rotate(path, 4, nil); err != nil {
			t.Fatal(err)
		}
		// Everything that was there is still there, one place up at most.
		if got := readBack(t, path); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("gap at %d, after the rotation: read %v, want %v", gap, got, want)
		}
		for n := 1; n <= 4; n++ {
			if _, err := os.Stat(Generation(path, n)); err != nil {
				t.Errorf("gap at %d: generation %d is missing after the rotation", gap, n)
			}
		}
	}
}

func TestRotationRemovesGenerationsBeyondTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, "live\n")
	for n := 1; n <= 6; n++ {
		writeFile(t, Generation(path, n), "old\n")
	}
	if err := rotate(path, 2, nil); err != nil {
		t.Fatal(err)
	}
	if got := generations(path); len(got) != 2 {
		t.Errorf("%d generations left, want 2: %v", len(got), got)
	}
}

func TestOpenMakesEveryFileTheOwnersAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	for _, f := range []string{path, Generation(path, 1), Generation(path, 2), lockPath(path)} {
		writeFile(t, f, "x\n")
	}
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, f := range []string{path, Generation(path, 1), Generation(path, 2), lockPath(path)} {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode&0o077 != 0 && os.PathSeparator == '/' {
			t.Errorf("%s has mode %o", filepath.Base(f), mode)
		}
	}
}

// Readers take the lock that keeps a rotation out while they read the live
// file: whatever is rotated meanwhile, no line comes twice, none is torn.
func TestReadingDuringRotationsReturnsEveryLineOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{MaxSize: 64 * 1024, MaxFiles: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				w.WriteLine([]byte(fmt.Sprintf(`{"writer":%d,"n":%d,"pad":"%s"}`, g, i, strings.Repeat("p", 200))))
				// Writers that never pause hold the lock between them
				// without a gap; no instance writes like that.
				time.Sleep(50 * time.Microsecond)
			}
		}(g)
	}

	// For a second and a half, and then until a rotation has happened: it
	// needs a moment in which nobody holds the lock, and on a machine under
	// load that moment can be a while in coming.
	deadline := time.Now().Add(1500 * time.Millisecond)
	patience := time.Now().Add(20 * time.Second)
	rotated := func() bool {
		_, err := os.Stat(Generation(path, 1))
		return err == nil
	}
	reads := 0
	for time.Now().Before(deadline) || !rotated() && time.Now().Before(patience) {
		seen := make(map[string]bool)
		err := Reverse(path, func(line []byte) bool {
			if !bytes.HasPrefix(line, []byte(`{"writer":`)) || !bytes.HasSuffix(line, []byte(`"}`)) {
				t.Errorf("torn line: %.60q", line)
				return false
			}
			key := string(line[:bytes.IndexByte(line, 'p')])
			if seen[key] {
				t.Errorf("line returned twice: %s", key)
				return false
			}
			seen[key] = true
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		reads++
		if t.Failed() {
			break
		}
		// Readers pause, as the ones in use do. One that reads again the
		// moment it has finished holds every rotation off — that is the
		// starvation the package comment names, not what is tested here.
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if _, err := os.Stat(Generation(path, 1)); err != nil {
		t.Fatal("the test rotated nothing")
	}
	t.Logf("%d reads during rotations", reads)
}

// What was written between the last look of a follower and a rotation is at
// the end of generation 1 afterwards. It is read from there.
func TestFollowLosesNothingAtARotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{MaxSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.WriteLine([]byte("before the follower"))

	var mu sync.Mutex
	var got []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Follow(ctx, path, func(line []byte) {
			mu.Lock()
			got = append(got, string(line))
			mu.Unlock()
		})
	}()
	time.Sleep(2 * followPoll)

	w.WriteLine([]byte("just before the rotation"))
	if err := rotate(path, 4, nil); err != nil {
		t.Fatal(err)
	}
	// Shorter than what the follower had read before: that is how it tells
	// that the file was emptied. (A file that is rotated and grows past the
	// old position within one look is the limit FollowFrom names.)
	w.WriteLine([]byte("after it"))
	time.Sleep(3 * followPoll)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, "|") != "just before the rotation|after it" {
		t.Errorf("followed %q", got)
	}
}

// A list and a follow that continues it: no line between the two is lost,
// none comes twice.
func TestFollowFromContinuesWhereAReadEnded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{MaxSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := 0; i < 5; i++ {
		w.WriteLine([]byte(fmt.Sprintf("line %d", i)))
	}
	var listed []string
	end, err := ReverseFrom(path, func(line []byte) bool {
		listed = append(listed, string(line))
		return true
	})
	if err != nil || len(listed) != 5 {
		t.Fatalf("listed %v, %v", listed, err)
	}
	// Written after the list and before the follow begins.
	w.WriteLine([]byte("line 5"))

	var mu sync.Mutex
	var followed []string
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		FollowFrom(ctx, path, end, func(line []byte) {
			mu.Lock()
			followed = append(followed, string(line))
			mu.Unlock()
		})
	}()
	time.Sleep(2 * followPoll)
	w.WriteLine([]byte("line 6"))
	time.Sleep(3 * followPoll)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(followed, "|") != "line 5|line 6" {
		t.Errorf("followed %q", followed)
	}
}

// A lock that cannot be had at all — a file system without locks — must not
// cost a second per record.
func TestAFileSystemWithoutLocksDoesNotSlowWritesDown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// A pipe refuses flock the way such a file system does.
	r, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if ok, lockErr := tryLock(pw, false); ok || lockErr == nil {
		pw.Close()
		t.Skip("a pipe can be locked on this platform")
	}
	w.mu.Lock()
	w.lock.Close()
	w.lock = pw
	w.mu.Unlock()

	start := time.Now()
	for i := 0; i < 5; i++ {
		if err := w.WriteLine([]byte("record")); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("5 writes took %s", took)
	}
	if got := readBack(t, path); len(got) != 5 {
		t.Errorf("%d records written", len(got))
	}
}

// A process that holds the lock and does not move is waited for once.
func TestAStuckLockHolderIsWaitedForOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	other, err := os.OpenFile(lockPath(path), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if ok, _ := tryLock(other, true); !ok {
		t.Skip("no file locks on this platform")
	}
	defer unlock(other)

	start := time.Now()
	w.WriteLine([]byte("waits"))
	first := time.Since(start)
	start = time.Now()
	for i := 0; i < 5; i++ {
		w.WriteLine([]byte("does not wait again"))
	}
	rest := time.Since(start)
	if first < lockWait/2 {
		t.Errorf("the first write waited only %s", first)
	}
	if rest > lockWait/2 {
		t.Errorf("five more writes waited %s", rest)
	}
}

// A record that follows half a line starts on a line of its own.
func TestAWriteAfterABrokenOneIsNotGluedToIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, `{"half":`)
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.mu.Lock()
	w.broken = true
	w.mu.Unlock()
	w.WriteLine([]byte(`{"whole":1}`))
	w.WriteLine([]byte(`{"whole":2}`))
	got := readBack(t, path)
	if len(got) != 3 || got[0] != `{"whole":2}` || got[1] != `{"whole":1}` {
		t.Errorf("lines = %q", got)
	}
}

// A file that was removed under the writer is found missing at the next
// check, and writing goes on in a new one.
func TestARemovedFileIsCreatedAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.WriteLine([]byte("first"))
	if err := os.Remove(path); err != nil {
		t.Skipf("an open file cannot be removed here: %v", err)
	}
	w.WriteLine([]byte("second"))
	if got := readBack(t, path); len(got) != 1 || got[0] != "second" {
		t.Errorf("lines = %q", got)
	}
}

// A line that is too long to be a record is skipped whole, not passed in
// pieces.
func TestAnOverlongLineIsSkippedNotSplit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, "first\n"+strings.Repeat("L", MaxLine+300000)+"\nlast\n")
	if got := readBack(t, path); strings.Join(got, "|") != "last|first" {
		for i := range got {
			if len(got[i]) > 40 {
				got[i] = fmt.Sprintf("%.20s… (%d bytes)", got[i], len(got[i]))
			}
		}
		t.Errorf("lines = %q", got)
	}
}

// Several processes that start at once each find the old file; one of them
// moves it, and what it moved is never replaced.
func TestMoveAsideHappensOnce(t *testing.T) {
	dir := t.TempDir()
	path, dst := filepath.Join(dir, "mux.log"), filepath.Join(dir, "mux.log.legacy")
	writeFile(t, path, "2026/01/01 old text\n")
	old := func(p string) bool {
		b, _ := os.ReadFile(p)
		return bytes.HasPrefix(b, []byte("2026/"))
	}
	var wg sync.WaitGroup
	moved := make(chan bool, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := MoveAside(path, dst, old)
			if err != nil {
				t.Error(err)
			}
			if ok {
				// What a process writes next is the new format.
				f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				f.WriteString(`{"new":true}` + "\n")
				f.Close()
			}
			moved <- ok
		}()
	}
	wg.Wait()
	close(moved)
	n := 0
	for ok := range moved {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Errorf("moved %d times", n)
	}
	if b, _ := os.ReadFile(dst); string(b) != "2026/01/01 old text\n" {
		t.Errorf("legacy file holds %q", b)
	}
	if b, _ := os.ReadFile(path); string(b) != `{"new":true}`+"\n" {
		t.Errorf("live file holds %q", b)
	}
}

// Deleting everything that begins with the name of the journal is how one
// clears it — the lock file goes with it. Writers find both gone at their
// next record and make them anew, so that they go on locking the same file.
func TestClearingTheJournalUnderARunningWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.WriteLine([]byte("before"))
	matches, _ := filepath.Glob(path + "*")
	for _, m := range matches {
		if err := os.Remove(m); err != nil {
			t.Skipf("an open file cannot be removed here: %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := w.WriteLine([]byte(fmt.Sprintf("after %d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if got := readBack(t, path); len(got) != 3 || got[2] != "after 0" {
		t.Errorf("lines after clearing = %q", got)
	}
	// A second writer, opened afterwards, locks the file this one locks.
	other, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	a, _ := w.lock.Stat()
	b, _ := other.lock.Stat()
	if !os.SameFile(a, b) {
		t.Error("the two writers hold different lock files")
	}
}

// A directory that went away is made again; nothing is lost in silence.
func TestTheDirectoryIsMadeAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.WriteLine([]byte("before"))
	if err := os.RemoveAll(dir); err != nil {
		t.Skipf("a directory with an open file cannot be removed here: %v", err)
	}
	if err := w.WriteLine([]byte("after")); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, path); len(got) != 1 || got[0] != "after" {
		t.Errorf("lines = %q", got)
	}
}

// A rotation that finds the lock taken does not make the writer deaf to the
// lock: its next write still waits for a rotation in another process.
func TestAFailedRotationDoesNotSwitchTheWriteLockOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, strings.Repeat("x", 2000)+"\n")
	w, err := Open(path, Options{MaxSize: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	other, err := os.OpenFile(lockPath(path), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	// A reader: the rotation cannot have the lock, the write can.
	if ok, _ := tryLock(other, false); !ok {
		t.Skip("no file locks on this platform")
	}
	if err := w.WriteLine([]byte("while a reader reads")); err != nil {
		t.Fatal(err)
	}
	unlock(other)
	// Now another process rotates. The write has to wait for it.
	if ok, _ := tryLock(other, true); !ok {
		t.Fatal("the lock is still taken")
	}
	done := make(chan struct{})
	go func() {
		w.WriteLine([]byte("waits for the rotation"))
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("a write went through while another process held the rotation lock")
	case <-time.After(150 * time.Millisecond):
	}
	unlock(other)
	<-done
}

// A write that fails with nothing written does not clear the mark a torn
// line left: the next record that gets through starts on a line of its own.
func TestTheMarkOfATornLineOutlastsFailedWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// Half a line is in the file, as after a write a full disk cut short.
	if _, err := w.f.WriteString(`{"torn":`); err != nil {
		t.Fatal(err)
	}
	w.broken = true
	// The next writes fail whole: the same file, opened for reading only.
	good := w.f
	bad, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	w.f = bad
	for i := 0; i < 2; i++ {
		if err := w.WriteLine([]byte("lost")); err == nil {
			t.Fatal("the write did not fail")
		}
	}
	w.f = good
	if err := w.WriteLine([]byte("kept")); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, path); len(got) != 2 || got[0] != "kept" {
		t.Errorf("lines = %q, want the record on a line of its own", got)
	}
}

// The temporary copy of a rotation has a name anyone could guess. A link
// lying there is removed, not written through.
func TestRotationDoesNotWriteThroughALink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "j.jsonl")
	victim := filepath.Join(t.TempDir(), "victim")
	writeFile(t, path, "journal line\n")
	writeFile(t, victim, "untouched\n")
	if err := os.Symlink(victim, Generation(path, 1)+".tmp"); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if err := rotate(path, 4, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched\n" {
		t.Errorf("the file behind the link holds %q", b)
	}
	if b, _ := os.ReadFile(Generation(path, 1)); string(b) != "journal line\n" {
		t.Errorf("generation 1 holds %q", b)
	}
}

// Reading a copy of the files leaves nothing behind in its directory.
func TestReadersCreateNoLockFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "j.jsonl")
	writeFile(t, path, "one\ntwo\n")
	if got := readBack(t, path); len(got) != 2 {
		t.Fatalf("lines = %q", got)
	}
	if _, err := os.Stat(lockPath(path)); err == nil {
		t.Error("a reader created a lock file")
	}
}

// A truncate that fails must not cost history: the copy is taken back, and
// the generations are what they were however often the rotation is tried.
func TestAFailedTruncateKeepsTheGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, "live\n")
	for i := 1; i <= 3; i++ {
		writeFile(t, Generation(path, i), fmt.Sprintf("generation %d\n", i))
	}
	// Neither way works: a descriptor opened for reading, and a file that
	// may not be written.
	ro, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 0); err == nil {
		t.Skip("a file without write permission can be truncated here (running as root?)")
	}
	for attempt := 0; attempt < 4; attempt++ {
		if err := rotate(path, 4, ro); err == nil {
			t.Fatal("the truncate did not fail")
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "live\n" {
		t.Errorf("live file = %q", b)
	}
	// One shift happened — the first attempt made room at .1 — and no more.
	var got []string
	for _, g := range generations(path) {
		b, _ := os.ReadFile(g.path)
		got = append(got, fmt.Sprintf("%d:%s", g.n, strings.TrimSpace(string(b))))
	}
	if want := "2:generation 1 3:generation 2 4:generation 3"; strings.Join(got, " ") != want {
		t.Errorf("generations = %q, want %q", strings.Join(got, " "), want)
	}
}

// Where the descriptor of the writer may not truncate — on Windows a file
// opened for appending — the file is emptied by its path.
func TestRotationTruncatesByPathWhereTheDescriptorMayNot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	writeFile(t, path, "live\n")
	ro, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.Truncate(0); err == nil {
		t.Skip("a descriptor opened for reading can truncate here")
	}
	if err := rotate(path, 4, ro); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Size() != 0 {
		t.Errorf("the live file holds %d bytes after the rotation", fi.Size())
	}
	if b, _ := os.ReadFile(Generation(path, 1)); string(b) != "live\n" {
		t.Errorf("generation 1 = %q", b)
	}
}

// A line that fills a block of the reader exactly, in front of a line that
// is too long to be one, is still a line. The reader walks the file from its
// end in blocks, so the sizes are counted from there.
func TestTheLineBeforeAnOverlongOneAtABlockBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	last := "last\n"
	blocks := MaxLine/reverseBlock + 2
	long := strings.Repeat("x", blocks*reverseBlock-len(last)-1) + "\n" // begins at a block boundary
	full := strings.Repeat("a", reverseBlock-1) + "\n"                  // is the block before it
	writeFile(t, path, "first\n"+full+long+last)
	got := readBack(t, path)
	// Newest first.
	if len(got) != 3 || got[0] != "last" || len(got[1]) != len(full)-1 || got[2] != "first" {
		lens := make([]int, len(got))
		for i, l := range got {
			lens[i] = len(l)
		}
		t.Errorf("lines of %v bytes, want last, the full one and first", lens)
	}
}

// A follower is told a deleted file from a rotated one: what generation 1
// holds is the past of a file that was emptied, not of one that is new.
func TestFollowingAFileThatWasDeletedDoesNotReplayTheGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	old := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		old = append(old, fmt.Sprintf("old-%02d", i))
	}
	writeFile(t, Generation(path, 1), strings.Join(old, "\n")+"\n")
	writeFile(t, path, "seen-1\nseen-2\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var got []string
	go Follow(ctx, path, func(line []byte) {
		mu.Lock()
		got = append(got, string(line))
		mu.Unlock()
	})
	time.Sleep(2 * followPoll)
	// Cleared by hand — the live file only — and written anew.
	if err := os.Remove(path); err != nil {
		t.Skipf("an open file cannot be removed here: %v", err)
	}
	writeFile(t, path, "new\n")
	time.Sleep(3 * followPoll)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "new" {
		t.Errorf("followed %q, want the one new line", got)
	}
}

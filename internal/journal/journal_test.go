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

func readAll(t *testing.T, path string) []string {
	t.Helper()
	var lines []string
	if err := Reverse(path, func(line []byte) bool {
		lines = append(lines, string(line))
		return true
	}); err != nil {
		t.Fatalf("Reverse: %v", err)
	}
	return lines
}

// sizeStep is a size to build limits from.
const sizeStep = 64 * 1024

func TestWriteLineAppendsOneRecordPerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer w.Close()

	for _, l := range []string{`{"n":1}`, "{\"n\":2}\n", `{"n":3}`} {
		if err := w.WriteLine([]byte(l)); err != nil {
			t.Fatalf("WriteLine: %v", err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\"n\":1}\n{\"n\":2}\n{\"n\":3}\n"; string(data) != want {
		t.Fatalf("file = %q, want %q", data, want)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestWriteLineRefusesOversizedRecord(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "j.jsonl"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.WriteLine(bytes.Repeat([]byte("x"), MaxLine+1)); err == nil {
		t.Fatal("an oversized record was accepted")
	}
	if got := readAll(t, w.Path()); len(got) != 0 {
		t.Fatalf("file holds %d lines after a refused write", len(got))
	}
}

func TestWriteAfterCloseFails(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "j.jsonl"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := w.WriteLine([]byte("x")); err == nil {
		t.Fatal("write after Close succeeded")
	}
}

func TestRotationKeepsGenerationsAndDropsTheOldest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	// Each round starts with a file over the limit; the first write of a
	// fresh Writer rotates it.
	for gen := 1; gen <= 4; gen++ {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("generation-%d\n", gen)), 0o600); err != nil {
			t.Fatal(err)
		}
		w, err := Open(path, Options{MaxSize: 5, MaxFiles: 2})
		if err != nil {
			t.Fatal(err)
		}
		if gen == 4 {
			if err := w.WriteLine([]byte("live")); err != nil {
				t.Fatal(err)
			}
		} else {
			w.mu.Lock()
			w.check()
			w.mu.Unlock()
		}
		w.Close()
	}

	if data, _ := os.ReadFile(path); string(data) != "live\n" {
		t.Fatalf("live file = %q, want the one line written after the rotation", data)
	}
	for n, want := range map[int]string{1: "generation-4\n", 2: "generation-3\n"} {
		data, err := os.ReadFile(Generation(path, n))
		if err != nil || string(data) != want {
			t.Fatalf("generation %d = %q (%v), want %q", n, data, err, want)
		}
	}
	if _, err := os.Stat(Generation(path, 3)); !os.IsNotExist(err) {
		t.Fatalf("generation 3 exists although MaxFiles is 2 (%v)", err)
	}
	if _, err := os.Stat(Generation(path, 1) + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("rotation left its temporary copy behind (%v)", err)
	}
}

func TestOpenDoesNotRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x\n"), 100), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, Options{MaxSize: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := os.Stat(Generation(path, 1)); !os.IsNotExist(err) {
		t.Fatalf("Open rotated before the limits could be set (%v)", err)
	}
	// The limits may still change; with a larger one nothing rotates.
	w.SetOptions(Options{MaxSize: 1 << 20})
	if err := w.WriteLine([]byte("more")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(Generation(path, 1)); !os.IsNotExist(err) {
		t.Fatalf("rotated under the larger limit (%v)", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode of an existing file = %v, want it tightened to 0600", fi.Mode().Perm())
	}
}

func TestFailedRotationKeepsEveryGeneration(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "j.jsonl")
	for name, content := range map[string]string{
		path:                "live\n",
		Generation(path, 1): "one\n",
		Generation(path, 2): "two\n",
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory that takes no new entries: the temporary copy cannot be
	// created, which is how a full disk or a read-only mount looks.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if err := rotate(path, 4, nil); err == nil {
		t.Fatal("rotate reported success in a directory it cannot write to")
	}
	for name, want := range map[string]string{
		path:                "live\n",
		Generation(path, 1): "one\n",
		Generation(path, 2): "two\n",
	} {
		if data, err := os.ReadFile(name); err != nil || string(data) != want {
			t.Fatalf("%s = %q (%v) after a failed rotation, want %q", filepath.Base(name), data, err, want)
		}
	}
}

func TestRotationHappensWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{MaxSize: 2 * sizeStep, MaxFiles: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	line := []byte(strings.Repeat("a", 1023))
	const total = 5 * sizeStep / 1024
	for i := 0; i < total; i++ {
		if err := w.WriteLine(line); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() >= 3*sizeStep {
		t.Fatalf("live file grew to %d bytes, limit is %d", fi.Size(), 2*sizeStep)
	}
	if _, err := os.Stat(Generation(path, 1)); err != nil {
		t.Fatalf("no rotated generation: %v", err)
	}
	// Nothing was written while a rotation copied, so no line may be lost.
	if got := len(readAll(t, path)); got != total {
		t.Fatalf("read back %d lines, wrote %d", got, total)
	}
}

func TestRotationDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x\n"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, Options{MaxSize: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.WriteLine([]byte("more")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(Generation(path, 1)); !os.IsNotExist(err) {
		t.Fatalf("rotated although rotation is off (%v)", err)
	}
}

func TestWritersWaitForARotationInAnotherProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// A second handle on the lock file stands in for another process that
	// is rotating.
	other, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if ok, _ := tryLock(other, true); !ok {
		t.Skip("no file locks on this platform")
	}

	done := make(chan error, 1)
	go func() { done <- w.WriteLine([]byte("held back")) }()
	select {
	case <-done:
		t.Fatal("a write went through while another process held the rotation lock")
	case <-time.After(100 * time.Millisecond):
	}
	unlock(other)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write did not resume after the lock was released")
	}
	if got := readAll(t, path); len(got) != 1 || got[0] != "held back" {
		t.Fatalf("journal holds %v", got)
	}
}

func TestConcurrentWritersKeepLinesWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	const writers, each = 8, 200
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		// One Writer per goroutine, as separate processes would have.
		w, err := Open(path, Options{})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			defer w.Close()
			line := []byte(fmt.Sprintf("writer-%d-%s", id, strings.Repeat("z", 300)))
			for j := 0; j < each; j++ {
				if err := w.WriteLine(line); err != nil {
					t.Error(err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	lines := readAll(t, path)
	if len(lines) != writers*each {
		t.Fatalf("read %d lines, want %d", len(lines), writers*each)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "writer-") || len(l) != len("writer-0-")+300 {
			t.Fatalf("mangled line %q", l)
		}
	}
}

func TestReverseIsNewestFirstAcrossGenerationsAndBlocks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	// Lines long enough that a generation spans several read blocks, with
	// lengths that put the block boundaries inside lines.
	var want []string
	write := func(file string, from, to int) {
		var b bytes.Buffer
		for i := from; i < to; i++ {
			l := fmt.Sprintf("%06d-%s", i, strings.Repeat("p", 700+i%91))
			b.WriteString(l + "\n")
		}
		if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(Generation(path, 2), 0, 300)
	write(Generation(path, 1), 300, 600)
	write(path, 600, 900)
	for i := 899; i >= 0; i-- {
		want = append(want, fmt.Sprintf("%06d-%s", i, strings.Repeat("p", 700+i%91)))
	}

	got := readAll(t, path)
	if len(got) != len(want) {
		t.Fatalf("read %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %.20q…, want %.20q…", i, got[i], want[i])
		}
	}
}

func TestReverseStopsWhenAsked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := Reverse(path, func(line []byte) bool {
		got = append(got, string(line))
		return len(got) < 2
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "c,b" {
		t.Fatalf("got %v, want [c b]", got)
	}
}

func TestReverseOfMissingJournalIsEmpty(t *testing.T) {
	if got := readAll(t, filepath.Join(t.TempDir(), "absent.jsonl")); len(got) != 0 {
		t.Fatalf("got %v from a journal that does not exist", got)
	}
}

func TestReverseReadsGenerationsWithoutALiveFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(Generation(path, 1), []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, path); len(got) != 1 || got[0] != "old" {
		t.Fatalf("got %v, want [old]", got)
	}
}

func TestFollowSeesNewLinesAndSurvivesTruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(chan string, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Follow(ctx, path, func(line []byte) { lines <- string(line) })
	}()

	expect := func(want string) {
		t.Helper()
		select {
		case got := <-lines:
			if got != want {
				t.Fatalf("followed %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %q", want)
		}
	}
	appendTo := func(s string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}

	// Give the follower its first look at the file, so "before" is behind it.
	time.Sleep(2 * followPoll)

	appendTo("one\n")
	expect("one")

	// A record that arrives in two writes is delivered once, whole.
	appendTo("tw")
	time.Sleep(2 * followPoll)
	appendTo("o\n")
	expect("two")

	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * followPoll)
	appendTo("after\n")
	expect("after")

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Follow did not return after cancel")
	}
	select {
	case extra := <-lines:
		t.Fatalf("unexpected line %q", extra)
	default:
	}
}

func TestFollowPicksUpAFileCreatedLater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "later.jsonl")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(chan string, 4)
	go func() { _ = Follow(ctx, path, func(line []byte) { lines <- string(line) }) }()

	time.Sleep(2 * followPoll)
	if err := os.WriteFile(path, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-lines:
		if got != "first" {
			t.Fatalf("followed %q, want first", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

// A line is one once its newline is written: what stands behind the last
// newline of the live file is a write in progress. A reader leaves it, and
// the position it returns is where a follower finds the whole line later.
func TestALineWithoutItsNewlineIsNotReadYet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "j.jsonl")
	if err := os.WriteFile(path, []byte("one\ntwo\nthr"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	end, err := ReverseFrom(path, func(line []byte) bool {
		got = append(got, string(line))
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "two" || got[1] != "one" {
		t.Errorf("read %q, want the two whole lines", got)
	}
	if end != int64(len("one\ntwo\n")) {
		t.Errorf("end = %d, want the position behind the last newline", end)
	}
	// A long line in progress: its start lies many blocks back.
	if err := os.WriteFile(path, []byte("one\ntwo\n"+strings.Repeat("x", 100_000)), 0o600); err != nil {
		t.Fatal(err)
	}
	got = nil
	end, err = ReverseFrom(path, func(line []byte) bool {
		got = append(got, string(line))
		return true
	})
	if err != nil || len(got) != 2 || end != int64(len("one\ntwo\n")) {
		t.Errorf("read %d lines up to %d (%v), want the two whole lines", len(got), end, err)
	}
	// No newline at all: nothing is a line yet.
	if err := os.WriteFile(path, []byte("thr"), 0o600); err != nil {
		t.Fatal(err)
	}
	end, err = ReverseFrom(path, func([]byte) bool {
		t.Error("a line was read from a file without a newline")
		return true
	})
	if err != nil || end != 0 {
		t.Errorf("end = %d, err = %v", end, err)
	}
}

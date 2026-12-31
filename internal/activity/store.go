package activity

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/smnhffmnn/mux/internal/journal"
)

// ringSize is how many ended calls the process remembers. The ring answers
// queries when the file cannot be written; with a file it is not consulted.
const ringSize = 500

// MaxQuery is the most records one query returns.
const MaxQuery = 1000

// Store is the journal of one process: it writes the calls it serves to the
// file and knows which of them are still running.
type Store struct {
	path string
	run  string
	pid  int
	// w is nil when the file could not be opened; the store then works from
	// memory alone.
	w *journal.Writer

	mu      sync.Mutex // guards the fields below
	running map[string]Record
	ring    []Record
	next    int
	full    bool
	// unwritten holds the ended calls whose record could not be written to
	// the file — a full disk —, newest last. They are answered from here.
	unwritten []Record
	subs      map[int]chan struct{}
	subSeq    int
}

// Open returns the store for the journal in dir. A journal that cannot be
// opened — a read-only state directory — is not fatal: the returned store
// keeps the last calls in memory, and the error says why there is no file.
func Open(dir string, opts journal.Options) (*Store, error) {
	s := &Store{
		path:    filepath.Join(dir, FileName),
		run:     newRunID(),
		pid:     os.Getpid(),
		running: make(map[string]Record),
		ring:    make([]Record, ringSize),
		subs:    make(map[int]chan struct{}),
	}
	w, err := journal.Open(s.path, opts)
	if err != nil {
		return s, fmt.Errorf("open activity journal: %w", err)
	}
	s.w = w
	return s, nil
}

func newRunID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(b[:])
}

// Path returns the path of the journal file, or "" when the store works from
// memory alone.
func (s *Store) Path() string {
	if s.w == nil {
		return ""
	}
	return s.path
}

// SetOptions changes the limits of the journal file.
func (s *Store) SetOptions(opts journal.Options) {
	if s.w != nil {
		s.w.SetOptions(opts)
	}
}

// Close closes the file.
func (s *Store) Close() error {
	if s.w == nil {
		return nil
	}
	return s.w.Close()
}

// Begin notes that a call has started and writes its start line. The line is
// what remains of a call that never ends — because it hangs, or because the
// process dies under it.
func (s *Store) Begin(r Record) error {
	r.V, r.PID, r.Run = SchemaVersion, s.pid, s.run
	r.Event, r.Running = "", false

	s.mu.Lock()
	s.running[r.SpanID] = r
	s.mu.Unlock()

	r.Event = EventStart
	err := s.write(r)
	// After the write: a subscriber that reads the file on the signal finds
	// the line there.
	s.notify()
	return err
}

// End records a call that has ended. It returns an error when the record
// could not be written to the file; the record is in memory either way.
func (s *Store) End(r Record) error {
	r.V, r.PID, r.Run = SchemaVersion, s.pid, s.run
	r.Event, r.Running = "", false

	s.mu.Lock()
	delete(s.running, r.SpanID)
	s.ring[s.next] = r
	s.next = (s.next + 1) % len(s.ring)
	if s.next == 0 {
		s.full = true
	}
	s.mu.Unlock()

	err := s.write(r)
	if err != nil {
		s.mu.Lock()
		if len(s.unwritten) >= ringSize {
			s.unwritten = s.unwritten[1:]
		}
		s.unwritten = append(s.unwritten, r)
		s.mu.Unlock()
	}
	s.notify()
	return err
}

// Interrupt records every call that is still running as interrupted, with
// what its start line said. The process calls it when it shuts down, after
// whoever knows more about those calls has recorded them with End: whatever
// they were doing, they will not report it any more.
func (s *Store) Interrupt() {
	now := time.Now()
	s.mu.Lock()
	open := make([]Record, 0, len(s.running))
	for _, r := range s.running {
		open = append(open, r)
	}
	s.mu.Unlock()
	for _, r := range open {
		r.Outcome = OutcomeInterrupted
		r.DurationMS = now.Sub(r.Time).Milliseconds()
		_ = s.End(r)
	}
}

// write appends a record to the file. A record is never dropped for its
// size: one that does not fit a line is shortened by fit, and what that
// removed is counted in OperationsDropped.
func (s *Store) write(r Record) error {
	if s.w == nil {
		return nil
	}
	line, err := fit(r)
	if err != nil {
		return fmt.Errorf("encode activity record: %w", err)
	}
	return s.w.WriteLine(line)
}

// shortDetail is what is left of the detail of an operation in a record that
// has to be shortened.
const shortDetail = 160

// fit encodes a record as a line that the journal accepts. A record that is
// too long gives up, in this order and only as far as needed: the requests,
// upstream calls and notes; the length of the details and error texts of
// what is left; the newest of the remaining operations; the arguments.
func fit(r Record) ([]byte, error) {
	line, err := encode(r)
	if err != nil || len(line) < journal.MaxLine {
		return line, err
	}

	kept := make([]Operation, 0, len(r.Operations))
	for _, op := range r.Operations {
		if !op.Limited() {
			kept = append(kept, op)
		}
	}
	r.OperationsDropped += len(r.Operations) - len(kept)
	r.Operations = kept
	if line, err = encode(r); err != nil || len(line) < journal.MaxLine {
		return line, err
	}

	for i := range r.Operations {
		r.Operations[i].Detail = CutText(r.Operations[i].Detail, shortDetail)
		r.Operations[i].Error = CutText(r.Operations[i].Error, shortDetail)
	}
	if line, err = encode(r); err != nil || len(line) < journal.MaxLine {
		return line, err
	}

	// Halve until it fits: the first operations of a call say more about it
	// than the last. The refusal stays whatever goes — it is why the call
	// ended as it did.
	var refusals []Operation
	rest := r.Operations[:0:0]
	for _, op := range r.Operations {
		if op.Kind == KindRefusal {
			refusals = append(refusals, op)
		} else {
			rest = append(rest, op)
		}
	}
	for len(rest) > 0 {
		keep := len(rest) / 2
		r.OperationsDropped += len(rest) - keep
		rest = rest[:keep]
		r.Operations = append(append([]Operation(nil), rest...), refusals...)
		if line, err = encode(r); err != nil || len(line) < journal.MaxLine {
			return line, err
		}
	}

	r.Arguments = nil
	return encode(r)
}

// Encode renders a record as one line of the journal, with its newline:
// times in UTC with milliseconds, and text as it is — encoding/json would
// otherwise write "&" as "\u0026", which is for HTML and in the way of
// everyone reading the file.
func Encode(r Record) ([]byte, error) { return encode(r) }

func encode(r Record) ([]byte, error) {
	r.Time = r.Time.UTC().Truncate(time.Millisecond)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Running returns the calls in progress in this process, oldest first, with
// the time they have been running so far.
func (s *Store) Running() []Record {
	now := time.Now()
	s.mu.Lock()
	out := make([]Record, 0, len(s.running))
	for _, r := range s.running {
		r.Running = true
		r.DurationMS = now.Sub(r.Time).Milliseconds()
		out = append(out, r)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}

// Query returns up to limit calls that pass the filter, newest first. It
// reads the journal file — which holds the calls of every mux process on the
// machine — and adds what this process knows and the file does not: the
// calls whose record could not be written, and the end of a call that ended
// while the file was being read. Without a file it answers from the memory
// of this process alone. Calls this process knows to be running are marked
// as such.
func (s *Store) Query(f Filter, limit int) ([]Record, error) {
	limit = min(limit, MaxQuery)
	if s.w != nil {
		out, err := QueryFile(s.path, f, limit)
		now := time.Now()
		s.mu.Lock()
		defer s.mu.Unlock()
		seen := make(map[string]bool, len(out))
		drop, added := false, false
		for i := range out {
			seen[out[i].SpanID] = true
			if out[i].Outcome != OutcomeUnfinished {
				continue
			}
			if _, ok := s.running[out[i].SpanID]; ok {
				out[i].Running = true
				out[i].DurationMS = now.Sub(out[i].Time).Milliseconds()
			} else if ended, ok := s.remembered(out[i].SpanID); ok {
				// Its start was read from the file, and it has ended
				// since: it is not unfinished, it is what it ended as.
				out[i] = ended
				if !f.Match(ended) {
					drop = true
					out[i].SpanID = ""
				}
			}
		}
		if drop {
			kept := out[:0]
			for _, r := range out {
				if r.SpanID != "" {
					kept = append(kept, r)
				}
			}
			out = kept
		}
		// A call of this process whose start line could not be written is
		// running all the same.
		for id, r := range s.running {
			if !seen[id] {
				r.Outcome, r.Running = OutcomeUnfinished, true
				r.DurationMS = now.Sub(r.Time).Milliseconds()
				if f.Match(r) {
					out = append(out, r)
					added = true
				}
			}
		}
		for i := len(s.unwritten) - 1; i >= 0; i-- {
			if r := s.unwritten[i]; !seen[r.SpanID] && f.Match(r) {
				out = append(out, r)
				added = true
			}
		}
		if added {
			sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
			if len(out) > limit {
				out = out[:limit]
			}
		}
		return out, err
	}

	out := []Record{}
	for _, r := range s.Running() {
		r.Outcome = OutcomeUnfinished
		if f.Match(r) && len(out) < limit {
			out = append(out, r)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.next
	if s.full {
		n = len(s.ring)
	}
	for i := 1; i <= n && len(out) < limit; i++ {
		r := s.ring[(s.next-i+len(s.ring))%len(s.ring)]
		if f.Match(r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// remembered returns the record of a call of this process that has ended,
// if it is among the last ones. The caller holds s.mu.
func (s *Store) remembered(spanID string) (Record, bool) {
	n := s.next
	if s.full {
		n = len(s.ring)
	}
	for i := 1; i <= n; i++ {
		if r := s.ring[(s.next-i+len(s.ring))%len(s.ring)]; r.SpanID == spanID {
			return r, true
		}
	}
	return Record{}, false
}

// Subscribe returns a channel that receives a signal whenever a call of this
// process starts or ends, and a function that ends the subscription. Signals
// are coalesced: a subscriber that is busy misses none of the changes, only
// their number.
func (s *Store) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	id := s.subSeq
	s.subSeq++
	s.subs[id] = ch
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, id)
		s.mu.Unlock()
	}
}

func (s *Store) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ch := range s.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// QueryFile returns up to limit calls of the journal at path that pass the
// filter, newest first. A call whose start is in the journal and whose end is
// not comes back with the outcome OutcomeUnfinished. Lines that are not
// records are skipped.
func QueryFile(path string, f Filter, limit int) ([]Record, error) {
	out, _, err := QueryFileFrom(path, f, limit)
	return out, err
}

// orderSlack is how far the end times of neighbouring records may be out of
// order: several processes write to the file, and each waits for its turn
// after its call has ended.
const orderSlack = 10 * time.Second

// QueryFileFrom is QueryFile, and returns the position in the file that the
// answer was read up to: FollowFileFrom continues there.
func QueryFileFrom(path string, f Filter, limit int) ([]Record, int64, error) {
	out := []Record{}
	// Reading backwards, the record of a call comes before its start line.
	// ended remembers the calls whose record has been seen, started those
	// whose start line has. A line seen before is skipped: a rotation that
	// was interrupted between its last two steps leaves the same lines in
	// the live file and in the first generation.
	ended := make(map[string]struct{})
	started := make(map[string]struct{})
	end, err := journal.ReverseFrom(path, func(line []byte) bool {
		if len(out) >= limit {
			return false
		}
		r, ok := ParseRecord(line)
		if !ok {
			return true
		}
		if r.Event == EventStart {
			if _, twice := started[r.SpanID]; twice {
				return true
			}
			started[r.SpanID] = struct{}{}
			if _, done := ended[r.SpanID]; done {
				return true
			}
			r.Event = ""
			r.Outcome = OutcomeUnfinished
		} else {
			if _, twice := ended[r.SpanID]; twice {
				return true
			}
			ended[r.SpanID] = struct{}{}
			// The file is in the order calls ended, give or take. Once a
			// record ended well before the lower bound, every line before
			// it is older.
			if !f.Since.IsZero() && r.Time.Add(time.Duration(r.DurationMS)*time.Millisecond).Before(f.Since.Add(-orderSlack)) {
				return false
			}
		}
		if f.Match(r) {
			out = append(out, r)
		}
		return len(out) < limit
	})
	return out, end, err
}

// FollowFile calls fn for every line appended to the journal at path that
// passes the filter, until ctx is cancelled: start lines (Event is
// EventStart) and the records of ended calls.
func FollowFile(ctx context.Context, path string, f Filter, fn func(Record)) error {
	return FollowFileFrom(ctx, path, -1, f, fn)
}

// FollowFileFrom is FollowFile from a position QueryFileFrom returned: no
// call between the list and what follows is lost, none comes twice.
func FollowFileFrom(ctx context.Context, path string, offset int64, f Filter, fn func(Record)) error {
	return journal.FollowFrom(ctx, path, offset, func(line []byte) {
		if r, ok := ParseRecord(line); ok && f.Match(r) {
			fn(r)
		}
	})
}

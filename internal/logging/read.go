package logging

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/smnhffmnn/mux/internal/journal"
)

// Filter selects records of the log file. The zero value selects everything.
type Filter struct {
	// MinLevel is the lowest level kept.
	MinLevel slog.Level
	// HasLevel says that MinLevel is set; the zero level is "info".
	HasLevel bool
	// Component is the exact name of a component.
	Component string
	// Trace is a trace ID or a prefix of one.
	Trace string
	// Span is a span ID or a prefix of one: the records of one tool call.
	Span string
	// PID keeps the records of one process.
	PID int
	// Since and Until bound the time; zero means unbounded.
	Since time.Time
	Until time.Time
}

// selective reports whether the filter asks for anything beyond a time
// range. A line that is not a record has no fields to compare, so it passes
// only a filter that is not selective.
func (f Filter) selective() bool {
	return f.HasLevel || f.Component != "" || f.Trace != "" || f.Span != "" || f.PID != 0
}

// Match reports whether e passes the filter.
func (f Filter) Match(e Entry) bool {
	if e.Foreign != "" {
		if f.selective() {
			return false
		}
		// With a time given to it by its neighbour (see Query), the line
		// is held to the upper bound; without one it passes.
		return f.Until.IsZero() || e.Time.IsZero() || !e.Time.After(f.Until)
	}
	if f.HasLevel && e.Level < f.MinLevel {
		return false
	}
	if f.Component != "" && e.Component != f.Component {
		return false
	}
	if f.Trace != "" && !strings.HasPrefix(e.TraceID, strings.ToLower(f.Trace)) {
		return false
	}
	if f.Span != "" && !strings.HasPrefix(e.SpanID, strings.ToLower(f.Span)) {
		return false
	}
	if f.PID != 0 && e.PID != f.PID {
		return false
	}
	if !f.Since.IsZero() && e.Time.Before(f.Since) {
		return false
	}
	if !f.Until.IsZero() && e.Time.After(f.Until) {
		return false
	}
	return true
}

// parseLine reads a line of the log file. A line that is not a record — text
// written by a process of a version before the structured log, which may
// still be running and sharing the file — comes back as an entry that holds
// the line in Foreign, so a reader can show it instead of hiding it.
func parseLine(line []byte) Entry {
	if e, ok := ParseEntry(line); ok {
		return e
	}
	return Entry{Foreign: string(line)}
}

// Query returns up to limit records of the log file at path that pass the
// filter, newest first.
func Query(path string, f Filter, limit int) ([]Entry, error) {
	out, _, err := QueryFrom(path, f, limit)
	return out, err
}

// orderSlack is how far the times of neighbouring records may be out of
// order: several processes write to the file, each stamps its record before
// it waits for its turn, and a clock may be set back a little.
const orderSlack = 10 * time.Second

// QueryFrom is Query, and returns the position in the file that the answer
// was read up to: FollowFrom continues there.
func QueryFrom(path string, f Filter, limit int) ([]Entry, int64, error) {
	out := []Entry{}
	// A line that is not a record has no time of its own. It is judged by
	// the time of the record after it in the file — the last one seen,
	// walking backwards.
	var newer time.Time
	end, err := journal.ReverseFrom(path, func(line []byte) bool {
		if len(out) >= limit {
			return false
		}
		e := parseLine(line)
		if e.Foreign == "" {
			// Records are in the order they were written, give or take.
			// Well past the lower bound nothing older can match.
			if !f.Since.IsZero() && e.Time.Before(f.Since.Add(-orderSlack)) {
				return false
			}
			newer = e.Time
			if f.Match(e) {
				out = append(out, e)
			}
		} else if placed := (Entry{Foreign: e.Foreign, Time: newer}); f.Match(placed) {
			out = append(out, e)
		}
		return len(out) < limit
	})
	return out, end, err
}

// Follow calls fn for every record appended to the log file at path that
// passes the filter, until ctx is cancelled.
func Follow(ctx context.Context, path string, f Filter, fn func(Entry)) error {
	return FollowFrom(ctx, path, -1, f, fn)
}

// FollowFrom is Follow from a position QueryFrom returned: no record between
// the list and what follows is lost, none comes twice.
func FollowFrom(ctx context.Context, path string, offset int64, f Filter, fn func(Entry)) error {
	return journal.FollowFrom(ctx, path, offset, func(line []byte) {
		if e := parseLine(line); f.Match(e) {
			fn(e)
		}
	})
}

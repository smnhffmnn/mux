package logging

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Entry is one diagnostic record: what a sink writes and what a reader of the
// log file gets back.
type Entry struct {
	Time      time.Time
	Level     slog.Level
	Component string
	Message   string
	// PID is the process that wrote the record. Several instances — a
	// desktop app, standalone stdio instances — may share one log file.
	PID int
	// TraceID and SpanID tie the record to the tool call it was written
	// during, when there was one. Both are lowercase hex, or empty.
	TraceID string
	SpanID  string
	// Unsampled is set on a record written under a call that its client
	// asked to be left out of the trace. It is not written to the file:
	// the file is local, and the flag decides only what is exported.
	Unsampled bool
	// Attrs are the structured fields of the record, in the order they were
	// given.
	Attrs []Attr

	// Foreign is set by a reader of the log file for a line that is not a
	// record: the line as it stands. Every other field is then empty.
	Foreign string
}

// Attr is one structured field of an Entry. Value is a string, bool, int64,
// uint64, float64 or — after parsing a file — whatever encoding/json produced.
type Attr struct {
	Key   string
	Value any
}

// Field names of a record in the log file. Attributes share the object with
// them; an attribute that would collide is written as "attr.<key>".
const (
	keyTime      = "time"
	keyLevel     = "level"
	keyComponent = "component"
	keyMessage   = "msg"
	keyPID       = "pid"
	keyTraceID   = "trace_id"
	keySpanID    = "span_id"

	collisionPrefix = "attr."
)

func reservedKey(k string) bool {
	switch k {
	case keyTime, keyLevel, keyComponent, keyMessage, keyPID, keyTraceID, keySpanID:
		return true
	}
	return false
}

// FileTime is how a time is written in the files: UTC, milliseconds, fixed
// width — so lines sort as text and mean the same on every machine.
const FileTime = "2006-01-02T15:04:05.000Z"

// AppendJSON appends the entry as one JSON object followed by a newline.
// encoding/json escapes control characters, so no value can start a record of
// its own.
func (e Entry) AppendJSON(b []byte) []byte {
	b = append(b, '{')
	b = appendField(b, keyTime, e.Time.UTC().Format(FileTime), true)
	b = appendField(b, keyLevel, e.Level.String(), false)
	if e.Component != "" {
		b = appendField(b, keyComponent, e.Component, false)
	}
	b = appendField(b, keyMessage, e.Message, false)
	b = appendField(b, keyPID, int64(e.PID), false)
	if e.TraceID != "" {
		b = appendField(b, keyTraceID, e.TraceID, false)
		b = appendField(b, keySpanID, e.SpanID, false)
	}
	for _, a := range e.Attrs {
		k := a.Key
		if reservedKey(k) {
			k = collisionPrefix + k
		}
		b = appendField(b, k, a.Value, false)
	}
	return append(b, '}', '\n')
}

func appendField(b []byte, key string, value any, first bool) []byte {
	if !first {
		b = append(b, ',')
	}
	b = append(b, marshal(key)...)
	b = append(b, ':')
	return append(b, marshal(value)...)
}

// marshal encodes a value as JSON without the escaping encoding/json adds
// for HTML ("&" as "\u0026"): a log is not a web page, and a URL in it
// should read as one.
func marshal(value any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		// A value encoding/json cannot represent (a channel, a NaN) is
		// written as its text rather than dropping the record.
		buf.Reset()
		_ = enc.Encode(fmt.Sprint(value))
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// ParseEntry reads one line of the log file. It reports false for anything
// that is not a record — a line cut by a rotation, or text left in the file
// by an earlier version.
func ParseEntry(line []byte) (Entry, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return Entry{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return Entry{}, false
	}
	var e Entry
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return Entry{}, false
		}
		key, ok := tok.(string)
		if !ok {
			return Entry{}, false
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return Entry{}, false
		}
		switch key {
		case keyTime:
			s, _ := value.(string)
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return Entry{}, false
			}
			e.Time = t
		case keyLevel:
			s, _ := value.(string)
			if err := e.Level.UnmarshalText([]byte(s)); err != nil {
				return Entry{}, false
			}
		case keyComponent:
			e.Component, _ = value.(string)
		case keyMessage:
			e.Message, _ = value.(string)
		case keyPID:
			if n, ok := value.(json.Number); ok {
				pid, _ := n.Int64()
				e.PID = int(pid)
			}
		case keyTraceID:
			e.TraceID, _ = value.(string)
		case keySpanID:
			e.SpanID, _ = value.(string)
		default:
			e.Attrs = append(e.Attrs, Attr{Key: strings.TrimPrefix(key, collisionPrefix), Value: value})
		}
	}
	// The line is one record and nothing behind it: of two records run
	// together the second would otherwise vanish without a trace.
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return Entry{}, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return Entry{}, false
	}
	if e.Time.IsZero() {
		return Entry{}, false
	}
	return e, true
}

// TextOptions controls how Text renders an entry.
type TextOptions struct {
	// Color wraps the level in ANSI colors. Only for a terminal.
	Color bool
	// UTC prints the time in UTC instead of the local zone.
	UTC bool
	// NoTime leaves the time out, for a destination that stamps lines.
	NoTime bool
}

// Text renders the entry as one line for a person:
//
//	2026-01-02T15:04:05.000+01:00 INFO  [component] message key=value key="two words" call=051581bf
//
// Values that contain spaces, quotes, an equals sign or control characters are
// quoted, so a value taken from a foreign system — a path, a command, a
// subject line — cannot be mistaken for a field of its own or start a second
// line.
func (e Entry) Text(opts TextOptions) string {
	if e.Foreign != "" {
		// Not a record: shown as it stands, without anything it could
		// use to pass for one — control characters flattened.
		return "? " + flatten(e.Foreign)
	}
	var b strings.Builder
	if !opts.NoTime {
		t := e.Time.Local()
		if opts.UTC {
			t = e.Time.UTC()
		}
		// With the offset: a line copied out of a terminal still says
		// when it was.
		b.WriteString(t.Format("2006-01-02T15:04:05.000Z07:00"))
		b.WriteByte(' ')
	}
	level := fmt.Sprintf("%-5s", levelLabel(e.Level))
	if opts.Color {
		level = levelColor(e.Level) + level + "\x1b[0m"
	}
	b.WriteString(level)
	b.WriteByte(' ')
	if e.Component != "" {
		b.WriteByte('[')
		b.WriteString(flatten(e.Component))
		b.WriteString("] ")
	}
	b.WriteString(flatten(e.Message))
	for _, a := range e.Attrs {
		b.WriteByte(' ')
		b.WriteString(flatten(a.Key))
		b.WriteByte('=')
		b.WriteString(textValue(a.Value))
	}
	if e.SpanID != "" {
		// The tool call the record belongs to, as "mux activity" names it.
		b.WriteString(" call=")
		b.WriteString(flatten(ShortID(e.SpanID)))
	}
	return b.String()
}

// ShortID abbreviates an ID to the eight characters a person compares. The
// full ID stays in the file; every reader that takes an ID accepts the start
// of one.
func ShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func levelLabel(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "DEBUG"
	case l < slog.LevelWarn:
		return "INFO"
	case l < slog.LevelError:
		return "WARN"
	default:
		return "ERROR"
	}
}

func levelColor(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "\x1b[2m" // dim
	case l < slog.LevelWarn:
		return "\x1b[32m" // green
	case l < slog.LevelError:
		return "\x1b[33m" // yellow
	default:
		return "\x1b[31m" // red
	}
}

func textValue(v any) string {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		return x.String()
	case nil:
		return "null"
	case bool, int, int64, uint64, float64:
		return fmt.Sprint(x)
	default:
		// Lists and objects read back from the file.
		raw, err := json.Marshal(x)
		if err != nil {
			s = fmt.Sprint(x)
		} else {
			s = string(raw)
		}
	}
	if needsQuote(s) {
		return strconv.Quote(s)
	}
	return s
}

func needsQuote(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		// Bytes that are no text are written as escapes, like everything
		// a terminal might act on.
		return true
	}
	for _, r := range s {
		if r == ' ' || r == '"' || r == '=' || r == '\\' || !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}

// flatten replaces everything that is not a printable character by a space —
// control characters, escape sequences, the invisible characters that
// reorder text — so a message cannot break out of its line or repaint it.
func flatten(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
}

// ParseLevel reads a level name as it appears in the configuration:
// debug, info, warn (or warning) and error, in any case.
func ParseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, fmt.Errorf("unknown log level %q (debug, info, warn or error)", s)
}

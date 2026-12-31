package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/redact"
)

// The commands in this file read the files in the state directory directly.
// They start nothing — no log setup, no migration, no instance — so they work
// whether or not mux is running, which is when a log is needed, and from any
// terminal on the machine.
//
// Exit codes: 0 when the command did what it was asked (an empty answer
// included), 1 when what was asked for is not there to be shown — no such
// call, more than one, a file that cannot be read —, 2 for a wrong
// invocation.

const (
	exitOK       = 0
	exitNotFound = 1
	exitUsage    = 2
)

// reader carries what both commands share: where the files are and how to
// print.
type reader struct {
	dir     string
	json    bool
	utc     bool
	color   bool
	out     io.Writer
	errOut  io.Writer
	follow  bool
	limit   int
	noColor bool
}

func (r *reader) register(fs *flag.FlagSet, defaultLimit int) {
	fs.StringVar(&r.dir, "dir", "", "read the files in this directory instead of the state directory (a copy from another machine)")
	fs.BoolVar(&r.json, "json", false, "print the records as JSON, one object per line")
	fs.BoolVar(&r.utc, "utc", false, "print times in UTC instead of the local zone")
	fs.BoolVar(&r.noColor, "no-color", false, "no colors, also on a terminal (the NO_COLOR variable does the same)")
	fs.BoolVar(&r.follow, "f", false, "keep running and print new records as they are written")
	fs.IntVar(&r.limit, "n", defaultLimit, "how many records to print; 0 for all")
}

// finish settles what depends on the parsed flags.
func (r *reader) finish() {
	if r.dir == "" {
		r.dir = config.LogDir()
	}
	r.color = !r.noColor && os.Getenv("NO_COLOR") == "" && isTerminal(r.out)
	if r.limit <= 0 {
		r.limit = 1 << 30
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// interruptible returns a context that ends with Ctrl-C or SIGTERM.
func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// reorder moves positional arguments behind the flags, so that
// "show <id> --json" parses: the flag package stops at the first argument
// that is not a flag. valued names the flags that take a value.
func reorder(args []string, valued map[string]bool) (flags, positional []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}
		flags = append(flags, a)
		name := strings.TrimLeft(a, "-")
		if !strings.Contains(name, "=") && valued[name] && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positional
}

// printable makes a value safe to print on a terminal: whatever is not a
// printable character — control characters, escape sequences, the invisible
// characters that reorder text — is shown as its code. What the journal
// holds came, in part, from an agent or from a remote system.
func printable(s string) string {
	clean := true
	for _, r := range s {
		if !unicode.IsPrint(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r > 0xffff:
			// Eight digits, so that what follows cannot be read as part
			// of the code.
			fmt.Fprintf(&b, "\\U%08x", r)
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	return b.String()
}

// jsonLine renders a value as one line of JSON for a terminal or a pipe:
// text as it is — no HTML escaping, which is in the way of everyone reading
// it — except for the characters a terminal acts on or that reorder what is
// shown. JSON escapes the control characters below U+0020 itself; the rest
// of them, and the invisible ones, are written as \uXXXX here. They occur
// inside strings only, where the escape means the same character.
func jsonLine(v any, indent bool) string {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return "{}"
	}
	return escapeUnprintable(strings.TrimRight(buf.String(), "\n"))
}

func escapeUnprintable(doc string) string {
	if strings.IndexFunc(doc, unprintableInJSON) < 0 {
		return doc
	}
	var b strings.Builder
	for _, r := range doc {
		if unprintableInJSON(r) {
			fmt.Fprintf(&b, "\\u%04x", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// unprintableInJSON reports the characters jsonLine escapes. Line breaks and
// tabs between the values of an indented document stay.
func unprintableInJSON(r rune) bool {
	return r >= 0x7f && redact.Unprintable(r)
}

// ---- mux activity ---------------------------------------------------------

const activityUsage = `mux activity — what agents did through mux

  mux activity [options]          the last tool calls, oldest first
  mux activity show <id>          one call in full: arguments, operations, log records

Options:
  -n <count>            how many calls (default 50; 0 for all)
  -f                    keep running and print calls as they end
  --errors              only calls that failed, were refused or interrupted,
                        or met an error on the far side
  --writes              only calls that may have changed something
  --connection <name>   only calls of one connection
  --tool <pattern>      only tools whose name matches: * and ? as in a shell,
                        [a-z] for a range, \ before a character meant as itself
  --outcome <outcome>   ok, error, refused, interrupted or unfinished
  --client <name>       only calls of one client, by the name it gives itself
                        (as "mux activity show" prints it)
  --since <when>        only calls since then: 2h, 3d, or 2026-01-02 15:04
  --until <when>        only calls until then; a date alone is its first moment
  --trace <id>          only calls of one trace (an ID or the start of one)
  --all                 also what mux did outside a tool call: a connection
                        test, a token refreshed between two calls
  --json                the records as JSON, one object per line
  --utc                 times in UTC
  --no-color            no colors
  --dir <path>          read the journal in this directory
  --path                print the path of the journal and exit
`

func runActivityCommand(args []string, stdout, stderr io.Writer) int {
	r := &reader{out: stdout, errOut: stderr}
	fs := flag.NewFlagSet("activity", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	r.register(fs, defaultActivityLimit)
	var (
		errorsOnly, writes, all, path bool
		connection, tool, outcome     string
		client, since, until, trace   string
	)
	fs.BoolVar(&errorsOnly, "errors", false, "")
	fs.BoolVar(&writes, "writes", false, "")
	fs.BoolVar(&all, "all", false, "")
	fs.BoolVar(&path, "path", false, "")
	fs.StringVar(&connection, "connection", "", "")
	fs.StringVar(&tool, "tool", "", "")
	fs.StringVar(&outcome, "outcome", "", "")
	fs.StringVar(&client, "client", "", "")
	fs.StringVar(&since, "since", "", "")
	fs.StringVar(&until, "until", "", "")
	fs.StringVar(&trace, "trace", "", "")

	flags, positional := reorder(args, map[string]bool{
		"n": true, "dir": true, "connection": true, "tool": true, "outcome": true,
		"client": true, "since": true, "until": true, "trace": true,
	})
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, activityUsage)
			return exitOK
		}
		fmt.Fprintf(stderr, "mux activity: %v\n\n%s", err, activityUsage)
		return exitUsage
	}
	r.finish()
	journalPath := filepath.Join(r.dir, activity.FileName)
	if path {
		fmt.Fprintln(stdout, journalPath)
		return exitOK
	}

	if len(positional) > 0 {
		if positional[0] != "show" || len(positional) != 2 {
			fmt.Fprintf(stderr, "mux activity: unexpected argument %q\n\n%s", positional[0], activityUsage)
			return exitUsage
		}
		return r.showCall(journalPath, positional[1])
	}

	values := map[string]string{
		"connection": connection, "tool": tool, "outcome": outcome, "client": client,
		"since": since, "until": until, "trace": trace,
	}
	if errorsOnly {
		values["errors"] = "1"
	}
	if writes {
		values["writes"] = "1"
	}
	if all {
		values["origin"] = "*"
	}
	filter, err := activityFilter(func(k string) string { return values[k] }, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "mux activity: %v\n", err)
		return exitUsage
	}

	calls, end, err := activity.QueryFileFrom(journalPath, filter, r.limit)
	if err != nil {
		fmt.Fprintf(stderr, "mux activity: %v\n", err)
		return exitNotFound
	}
	if !r.json && len(calls) > 0 {
		r.activityHeader()
	}
	for i := len(calls) - 1; i >= 0; i-- {
		r.printCall(calls[i])
	}
	if !r.follow {
		if len(calls) == 0 && !r.json {
			fmt.Fprintf(stderr, "no calls recorded in %s that match\n", journalPath)
			if filter.Client != "" {
				// A name is matched as a whole; say which names there are.
				if names := clientsSeen(journalPath); len(names) > 0 {
					fmt.Fprintf(stderr, "clients in the journal: %s\n", printable(strings.Join(names, ", ")))
				}
			}
		}
		return exitOK
	}

	ctx, cancel := interruptible()
	defer cancel()
	_ = activity.FollowFileFrom(ctx, journalPath, end, filter, func(rec activity.Record) {
		// A start line says that a call began; the list shows calls that
		// ended. The record of the call follows.
		if rec.Event == activity.EventStart {
			return
		}
		r.printCall(rec)
	})
	return exitOK
}

// clientsSeen returns the names of the clients in the newest calls of the
// journal.
func clientsSeen(journalPath string) []string {
	calls, _ := activity.QueryFile(journalPath, activity.Filter{}, 500)
	seen := map[string]bool{}
	var names []string
	for _, c := range calls {
		if c.Client != nil && c.Client.Name != "" && !seen[c.Client.Name] {
			seen[c.Client.Name] = true
			names = append(names, c.Client.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (r *reader) activityHeader() {
	fmt.Fprintf(r.out, "%-14s  %-8s  %-11s  %-9s  %-36s  %s\n", "TIME", "CALL", "OUTCOME", "DURATION", "TOOL", "ARGUMENTS")
}

func (r *reader) printCall(rec activity.Record) {
	if r.json {
		fmt.Fprintln(r.out, jsonLine(rec, false))
		return
	}
	name := rec.Tool
	if name == "" {
		name = "(mux) " + rec.Name
		if len(rec.Operations) > 0 {
			name += " " + rec.Operations[0].Target
		}
	}
	outcome := rec.Outcome
	if rec.Outcome == activity.OutcomeOK && rec.UpstreamErrors > 0 {
		outcome = fmt.Sprintf("ok (%d!)", rec.UpstreamErrors)
	}
	// Why a call did not go well belongs next to it: the list is where
	// the question comes up.
	detail := argumentLine(rec.Arguments, 100)
	if why := whyNot(rec); why != "" {
		detail = strings.TrimSpace(detail + "  ← " + cutLine(why, 120))
	}
	fmt.Fprintf(r.out, "%-14s  %-8s  %s  %-9s  %-36s  %s\n",
		r.clock(rec.Time, "01-02 15:04:05"),
		printable(logging.ShortID(rec.SpanID)),
		r.paint(fmt.Sprintf("%-11s", printable(outcome)), outcomeColor(rec)),
		callDuration(rec),
		printable(name),
		printable(detail))
}

// whyNot says in a few words why a call did not end well: its error, the
// rule that refused it, the first operation that failed.
func whyNot(rec activity.Record) string {
	switch {
	case rec.Refusal != "":
		for _, op := range rec.Operations {
			if op.Kind == activity.KindRefusal && op.Detail != "" {
				return "refused (" + rec.Refusal + "): " + op.Detail
			}
		}
		return "refused: " + rec.Refusal
	case rec.Error != "":
		return rec.Error
	case rec.UpstreamErrors > 0:
		for _, op := range rec.Operations {
			if op.Failed() {
				return failureOf(op)
			}
		}
	}
	return ""
}

// failureOf names what went wrong in an operation.
func failureOf(op activity.Operation) string {
	what := strings.TrimSpace(op.Kind + " " + op.Name + " " + op.Target)
	switch {
	case op.Status >= 400:
		return fmt.Sprintf("%s: %d", what, op.Status)
	case op.ExitCode != nil && *op.ExitCode != 0:
		return fmt.Sprintf("%s: exit %d", what, *op.ExitCode)
	default:
		return what + ": " + op.Error
	}
}

// callDuration is the duration of a call for a list: empty for one that has
// no end on record.
func callDuration(rec activity.Record) string {
	if rec.Outcome == activity.OutcomeUnfinished && !rec.Running {
		return ""
	}
	return formatDuration(rec.DurationMS)
}

func (r *reader) clock(t time.Time, layout string) string {
	if r.utc {
		return t.UTC().Format(layout)
	}
	return t.Local().Format(layout)
}

func (r *reader) paint(s, color string) string {
	if !r.color || color == "" {
		return s
	}
	return color + s + "\x1b[0m"
}

func outcomeColor(rec activity.Record) string {
	switch rec.Outcome {
	case activity.OutcomeOK:
		if rec.UpstreamErrors > 0 {
			return "\x1b[33m"
		}
		return "\x1b[32m"
	case activity.OutcomeRefused:
		return "\x1b[33m"
	case activity.OutcomeUnfinished:
		return "\x1b[36m"
	default:
		return "\x1b[31m"
	}
}

func formatDuration(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 59_950:
		// Below what rounds to "60.0s".
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return (time.Duration(ms) * time.Millisecond).Round(time.Second).String()
	}
}

// argumentsView is what the view of one call shows of its arguments: the
// document as recorded — indented for the desktop app — or, where only the
// names were recorded, the names as the list of calls shows them.
func argumentsView(raw json.RawMessage, indent bool) string {
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		return printable(argumentLine(raw, 4096))
	}
	if !indent {
		return string(raw)
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return jsonLine(doc, true)
}

// argumentLine renders the argument summary of a call on one line, cut to
// max characters: name=value pairs, the short ones first and by name among
// those of one length. What names a call — a method, an ID, a path — is
// short; what was written — a body, a text — is long, and in a line that
// began with it nothing else would be left to read.
func argumentLine(raw json.RawMessage, max int) string {
	if len(raw) == 0 {
		return ""
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil {
		// The "names" mode stores a list: the names, one beside the
		// other, quoted like the names of the other modes.
		var list []string
		if json.Unmarshal(raw, &list) != nil {
			return cutLine(string(raw), max)
		}
		for i, name := range list {
			if !plainWord(name) {
				list[i] = strconv.Quote(name)
			}
		}
		return cutLine(strings.Join(list, " "), max)
	}
	names := make([]string, 0, len(args))
	for name := range args {
		names = append(names, name)
	}
	sort.Strings(names)
	pairs := make([]string, 0, len(names))
	for _, name := range names {
		value := string(args[name])
		var s string
		if json.Unmarshal(args[name], &s) == nil {
			value = s
			if !plainWord(s) {
				value = strconv.Quote(s)
			}
		}
		// A name is the client's text like a value: one that is not a
		// plain word is quoted, so that it cannot pass for a second
		// argument or for the end of the line.
		if !plainWord(name) {
			name = strconv.Quote(name)
		}
		pairs = append(pairs, name+"="+value)
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		return utf8.RuneCountInString(pairs[i]) < utf8.RuneCountInString(pairs[j])
	})
	return cutLine(strings.Join(pairs, " "), max)
}

// plainWord reports whether a text can stand in the argument line as it is:
// not empty, no space, no quote, no "=", and none of the signs the line
// itself uses.
func plainWord(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r == ' ' || r == '"' || r == '=' || r == '←' || r == '\\' || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func cutLine(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-1]) + "…"
}

// showCall prints one call in full. id is a span ID or the start of one; the
// start of a trace ID is accepted when it names exactly one call.
func (r *reader) showCall(journalPath, id string) int {
	calls, err := activity.QueryFile(journalPath, activity.Filter{Span: id, Origin: "*"}, 2)
	if err == nil && len(calls) == 0 {
		calls, err = activity.QueryFile(journalPath, activity.Filter{Trace: id, Origin: "*"}, 20)
	}
	if err != nil {
		fmt.Fprintf(r.errOut, "mux activity: %v\n", err)
		return exitNotFound
	}
	switch {
	case len(calls) == 0:
		fmt.Fprintf(r.errOut, "mux activity: no call with the id %s in %s\n", printable(id), journalPath)
		return exitNotFound
	case len(calls) > 1:
		fmt.Fprintf(r.errOut, "mux activity: %s names more than one call:\n", printable(id))
		for i := len(calls) - 1; i >= 0; i-- {
			fmt.Fprintf(r.errOut, "  %s  %s  %s\n", printable(calls[i].SpanID), r.clock(calls[i].Time, "01-02 15:04:05"), printable(calls[i].Tool))
		}
		return exitNotFound
	}
	rec := calls[0]
	entries, logErr := logging.Query(filepath.Join(r.dir, logging.FileName), logging.Filter{Span: rec.SpanID}, maxLogLimit)
	if logErr != nil {
		// The call is shown without its log records, and says so: none
		// listed would otherwise read as none written.
		fmt.Fprintf(r.errOut, "mux activity: the log could not be read, the call is shown without its log records: %s\n", printable(logErr.Error()))
	}

	if r.json {
		log := make([]json.RawMessage, 0, len(entries))
		for i := len(entries) - 1; i >= 0; i-- {
			log = append(log, entryJSON(entries[i]))
		}
		fmt.Fprintln(r.out, jsonLine(callResponse{Call: rec, Log: log}, true))
		return exitOK
	}

	field := func(name, value string) {
		if value != "" {
			fmt.Fprintf(r.out, "  %-11s %s\n", name, printable(value))
		}
	}
	fmt.Fprintf(r.out, "call %s\n", printable(rec.SpanID))
	if rec.Tool != "" {
		field("tool", rec.Tool+" ("+rec.Access+")")
	} else {
		field("origin", "mux itself: "+rec.Name)
	}
	if rec.Connection != "" {
		field("connection", rec.Connection+" ("+rec.ConnectionType+")")
	}
	if rec.Client != nil {
		field("client", strings.TrimSpace(rec.Client.Name+" "+rec.Client.Version))
	}
	field("session", rec.Session)
	field("started", r.clock(rec.Time, "2006-01-02 15:04:05.000 Z07:00"))
	field("duration", callDuration(rec))
	fmt.Fprintf(r.out, "  %-11s %s\n", "outcome", r.paint(printable(rec.Outcome), outcomeColor(rec)))
	field("refused", rec.Refusal)
	field("error", rec.Error)
	field("trace", rec.TraceID)
	field("parent", rec.ParentSpanID)
	if len(rec.Arguments) > 0 {
		field("arguments", argumentsView(rec.Arguments, false))
	}
	if rec.Result != nil {
		result := fmt.Sprintf("%d bytes", rec.Result.Bytes)
		if rec.Result.Truncated {
			result += ", cut at a size limit"
		}
		field("result", result)
	}
	field("process", fmt.Sprintf("pid %d, run %s", rec.PID, rec.Run))

	if len(rec.Operations) > 0 {
		fmt.Fprintf(r.out, "\n  operations\n")
		for _, op := range rec.Operations {
			fmt.Fprintf(r.out, "    %s\n", printable(operationLine(op)))
		}
		if rec.OperationsDropped > 0 {
			fmt.Fprintf(r.out, "    … %d more not kept\n", rec.OperationsDropped)
		}
	}
	if len(entries) > 0 {
		fmt.Fprintf(r.out, "\n  log\n")
		for i := len(entries) - 1; i >= 0; i-- {
			fmt.Fprintf(r.out, "    %s\n", entries[i].Text(logging.TextOptions{Color: r.color, UTC: r.utc}))
		}
	}
	return exitOK
}

// operationLine renders one operation of a call.
func operationLine(op activity.Operation) string {
	parts := []string{fmt.Sprintf("+%-8s %-8s %-7s", formatDuration(op.OffsetMS), formatDuration(op.DurationMS), op.Kind)}
	add := func(s string) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	add(op.Name)
	add(op.Target)
	if op.Status != 0 {
		add(fmt.Sprintf("%d", op.Status))
	}
	if op.ExitCode != nil {
		add(fmt.Sprintf("exit %d", *op.ExitCode))
	}
	if op.Rows != nil {
		add(fmt.Sprintf("%d rows", *op.Rows))
	}
	if op.Bytes != 0 {
		add(fmt.Sprintf("%d bytes", op.Bytes))
	}
	if op.StderrBytes != 0 {
		add(fmt.Sprintf("%d bytes on stderr", op.StderrBytes))
	}
	if op.Unfinished {
		add("not finished when the call ended")
	}
	add(op.Detail)
	if op.Refused != "" {
		add("refused: " + op.Refused)
	}
	if op.Error != "" {
		add("error: " + op.Error)
	}
	return strings.Join(parts, "  ")
}

// ---- mux logs -------------------------------------------------------------

const logsUsage = `mux logs — what mux itself is doing: the diagnostic log

  mux logs [options]              the last records, oldest first

Options:
  -n <count>            how many records (default 200; 0 for all)
  -f                    keep running and print records as they are written
  --level <level>       this level and above: debug, info, warn or error
  --component <name>    only one component (wireguard, vault, imap, …)
  --call <id>           only the records of one tool call (see mux activity)
  --trace <id>          only the records of one trace
  --pid <pid>           only the records of one process
  --since <when>        only records since then: 2h, 3d, or 2026-01-02 15:04
  --until <when>        only records until then; a date alone is its first moment
  --json                the records as JSON, one object per line
  --utc                 times in UTC
  --no-color            no colors
  --dir <path>          read the log in this directory
  --path                print the path of the log and exit
`

func runLogsCommand(args []string, stdout, stderr io.Writer) int {
	r := &reader{out: stdout, errOut: stderr}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	r.register(fs, defaultLogLimit)
	var (
		path                          bool
		level, component, call, trace string
		pid, since, until             string
	)
	fs.BoolVar(&path, "path", false, "")
	fs.StringVar(&level, "level", "", "")
	fs.StringVar(&component, "component", "", "")
	fs.StringVar(&call, "call", "", "")
	fs.StringVar(&trace, "trace", "", "")
	fs.StringVar(&pid, "pid", "", "")
	fs.StringVar(&since, "since", "", "")
	fs.StringVar(&until, "until", "", "")

	flags, positional := reorder(args, map[string]bool{
		"n": true, "dir": true, "level": true, "component": true, "call": true,
		"trace": true, "pid": true, "since": true, "until": true,
	})
	if err := fs.Parse(flags); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, logsUsage)
			return exitOK
		}
		fmt.Fprintf(stderr, "mux logs: %v\n\n%s", err, logsUsage)
		return exitUsage
	}
	if len(positional) > 0 {
		fmt.Fprintf(stderr, "mux logs: unexpected argument %q\n\n%s", positional[0], logsUsage)
		return exitUsage
	}
	r.finish()
	logPath := filepath.Join(r.dir, logging.FileName)
	if path {
		fmt.Fprintln(stdout, logPath)
		return exitOK
	}

	values := map[string]string{
		"level": level, "component": component, "call": call, "trace": trace,
		"pid": pid, "since": since, "until": until,
	}
	filter, err := logFilter(func(k string) string { return values[k] }, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "mux logs: %v\n", err)
		return exitUsage
	}

	entries, end, err := logging.QueryFrom(logPath, filter, r.limit)
	if err != nil {
		fmt.Fprintf(stderr, "mux logs: %v\n", err)
		return exitNotFound
	}
	for i := len(entries) - 1; i >= 0; i-- {
		r.printEntry(entries[i])
	}
	if !r.follow {
		if len(entries) == 0 && !r.json {
			fmt.Fprintf(stderr, "no records in %s that match\n", logPath)
		}
		return exitOK
	}

	ctx, cancel := interruptible()
	defer cancel()
	_ = logging.FollowFrom(ctx, logPath, end, filter, r.printEntry)
	return exitOK
}

func (r *reader) printEntry(e logging.Entry) {
	if r.json {
		fmt.Fprintln(r.out, escapeUnprintable(string(entryJSON(e))))
		return
	}
	fmt.Fprintln(r.out, e.Text(logging.TextOptions{Color: r.color, UTC: r.utc}))
}

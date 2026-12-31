//go:build !notray

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
)

// The desktop app reads activity and the log through these methods. They
// answer from the same files the command line reads;
// the shapes below are those files reduced to what the views show.
//
// Every text that goes to the views passes printable first: what the files
// hold came, in part, from an agent or a remote system, and a character that
// reorders text would make a command line read as another one.

// ActivityQuery selects the calls of the Activity view.
type ActivityQuery struct {
	Connection string `json:"connection"`
	Errors     bool   `json:"errors"`
	Writes     bool   `json:"writes"`
	// Limit is how many ended calls to return; 0 means the default.
	Limit int `json:"limit"`
}

// ActivityPage is what the Activity view shows.
type ActivityPage struct {
	// Running lists the calls in progress in this instance, oldest first.
	Running []ActivityCall `json:"running"`
	// Calls lists the calls that have ended, newest first.
	Calls []ActivityCall `json:"calls"`
	// JournalPath is the file behind the list, "" when the journal is kept
	// in memory only.
	JournalPath string `json:"journalPath"`
	// Export names the collector records are exported to, "" for none.
	Export string `json:"export"`
}

// ActivityCall is one row of the Activity view.
type ActivityCall struct {
	ID             string `json:"id"`
	Time           string `json:"time"` // RFC 3339
	Tool           string `json:"tool"`
	Connection     string `json:"connection"`
	ConnectionType string `json:"connectionType"`
	Access         string `json:"access"`
	Client         string `json:"client"`
	Outcome        string `json:"outcome"`
	Refusal        string `json:"refusal"`
	Error          string `json:"error"`
	DurationMs     int64  `json:"durationMs"`
	Running        bool   `json:"running"`
	// Arguments is the argument summary on one line.
	Arguments      string `json:"arguments"`
	UpstreamErrors int    `json:"upstreamErrors"`
	// Origin is "mux" for something mux did on its own; Tool is then empty
	// and Name says what it was.
	Origin string `json:"origin"`
	Name   string `json:"name"`
}

// ActivityDetail is one call in full.
type ActivityDetail struct {
	Call ActivityCall `json:"call"`
	// ArgumentsJSON is the argument summary as an indented JSON document.
	ArgumentsJSON     string              `json:"argumentsJson"`
	HasResult         bool                `json:"hasResult"`
	ResultBytes       int64               `json:"resultBytes"`
	ResultTruncated   bool                `json:"resultTruncated"`
	TraceID           string              `json:"traceId"`
	ParentSpanID      string              `json:"parentSpanId"`
	Session           string              `json:"session"`
	PID               int                 `json:"pid"`
	Operations        []ActivityOperation `json:"operations"`
	OperationsDropped int                 `json:"operationsDropped"`
	// Log holds the log records written during the call, oldest first.
	Log []LogLine `json:"log"`
	// Error says why the call could not be read; everything else is empty
	// then. A call that is not in the journal any more is no error: for it
	// there is no detail at all.
	Error string `json:"error"`
	// LogError says why the log could not be read.
	LogError string `json:"logError"`
}

// ActivityOperation is one operation of a call.
type ActivityOperation struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Target     string `json:"target"`
	Detail     string `json:"detail"`
	Error      string `json:"error"`
	Refused    string `json:"refused"`
	OffsetMs   int64  `json:"offsetMs"`
	DurationMs int64  `json:"durationMs"`
	Status     int    `json:"status"`
	HasExit    bool   `json:"hasExit"`
	ExitCode   int    `json:"exitCode"`
	Bytes      int64  `json:"bytes"`
	// StderrBytes is what a remote command wrote to stderr.
	StderrBytes int64 `json:"stderrBytes"`
	HasRows     bool  `json:"hasRows"`
	Rows        int64 `json:"rows"`
	Failed      bool  `json:"failed"`
	// Unfinished marks an operation that was still under way when the call
	// ended or was interrupted.
	Unfinished bool `json:"unfinished"`
}

// LogQuery selects the records of the Log view.
type LogQuery struct {
	// Level is the lowest level shown: debug, info, warn or error.
	Level     string `json:"level"`
	Component string `json:"component"`
	// Limit is how many records to return; 0 means the default.
	Limit int `json:"limit"`
}

// LogLine is one record of the diagnostic log.
type LogLine struct {
	Time      string    `json:"time"` // RFC 3339
	Level     string    `json:"level"`
	Component string    `json:"component"`
	Message   string    `json:"message"`
	Attrs     []LogAttr `json:"attrs"`
	// Call is the ID of the tool call the record was written during.
	Call string `json:"call"`
	PID  int    `json:"pid"`
	// Foreign is set for a line of the file that is not a record: the line
	// as it stands.
	Foreign string `json:"foreign"`
}

// LogAttr is one attribute of a log record, rendered as text.
type LogAttr struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// GetActivity returns the calls for the Activity view. An error means the
// journal could not be read: the view says so instead of showing a list that
// looks empty.
func (a *App) GetActivity(q ActivityQuery) (ActivityPage, error) {
	page := ActivityPage{Running: []ActivityCall{}, Calls: []ActivityCall{}}
	if a.obs == nil {
		return page, nil
	}
	page.JournalPath = a.obs.store.Path()
	page.Export = a.obs.telemetry.Export()

	// Tool calls and what mux did on its own: the owner of the machine is
	// the one reader who wants both.
	f := activity.Filter{Connection: q.Connection, Errors: q.Errors, Writes: q.Writes, Origin: "*"}
	var running []activity.Record
	for _, r := range a.obs.store.Running() {
		if f.Match(r) {
			running = append(running, r)
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	calls, err := a.obs.store.Query(f, limit)
	if err != nil {
		return page, fmt.Errorf("the activity journal cannot be read: %w", err)
	}
	// A call that ended between the two reads is in both; it belongs to
	// the calls that have ended.
	running, calls = separateRunning(running, calls)
	for _, r := range running {
		page.Running = append(page.Running, activityCall(r))
	}
	for _, r := range calls {
		page.Calls = append(page.Calls, activityCall(r))
	}
	return page, nil
}

// GetActivityCall returns one call in full, or nil when there is none with
// that ID.
func (a *App) GetActivityCall(id string) *ActivityDetail {
	if a.obs == nil || id == "" {
		return nil
	}
	calls, err := a.obs.store.Query(activity.Filter{Span: id, Origin: "*"}, 1)
	if len(calls) == 0 {
		if err != nil {
			// A file that cannot be read is said to be so; "no longer in
			// the journal" would be a statement about the call.
			return &ActivityDetail{Operations: []ActivityOperation{}, Log: []LogLine{}, Error: printable(err.Error())}
		}
		return nil
	}
	r := calls[0]
	d := &ActivityDetail{
		Call:              activityCall(r),
		TraceID:           printable(r.TraceID),
		ParentSpanID:      printable(r.ParentSpanID),
		Session:           printable(r.Session),
		PID:               r.PID,
		Operations:        []ActivityOperation{},
		OperationsDropped: r.OperationsDropped,
		Log:               []LogLine{},
	}
	if len(r.Arguments) > 0 {
		var doc any
		if json.Unmarshal(r.Arguments, &doc) == nil {
			if _, names := doc.([]any); names {
				// Only the names were recorded: one beside the other,
				// as the list shows them.
				d.ArgumentsJSON = printable(argumentLine(r.Arguments, 4096))
			} else {
				d.ArgumentsJSON = jsonLine(doc, true)
			}
		}
	}
	if r.Result != nil {
		d.HasResult, d.ResultBytes, d.ResultTruncated = true, r.Result.Bytes, r.Result.Truncated
	}
	for _, op := range r.Operations {
		o := ActivityOperation{
			Kind: printable(op.Kind), Name: printable(op.Name), Target: printable(op.Target),
			Detail: printable(op.Detail), Error: printable(op.Error), Refused: printable(op.Refused),
			OffsetMs: op.OffsetMS, DurationMs: op.DurationMS, Status: op.Status, Bytes: op.Bytes,
			StderrBytes: op.StderrBytes, Failed: op.Failed(), Unfinished: op.Unfinished,
		}
		if op.ExitCode != nil {
			o.HasExit, o.ExitCode = true, *op.ExitCode
		}
		if op.Rows != nil {
			o.HasRows, o.Rows = true, *op.Rows
		}
		d.Operations = append(d.Operations, o)
	}
	if path := logging.Path(); path != "" {
		entries, err := logging.Query(path, logging.Filter{Span: r.SpanID}, maxLogLimit)
		for i := len(entries) - 1; i >= 0; i-- {
			d.Log = append(d.Log, logLine(entries[i]))
		}
		if err != nil && len(entries) == 0 {
			d.LogError = printable(err.Error())
		}
	}
	return d
}

// GetLog returns the newest records of the diagnostic log, newest first. An
// error means the log could not be read.
func (a *App) GetLog(q LogQuery) ([]LogLine, error) {
	out := []LogLine{}
	path := logging.Path()
	if path == "" {
		return out, nil
	}
	f := logging.Filter{Component: q.Component}
	if q.Level != "" {
		if level, err := logging.ParseLevel(q.Level); err == nil {
			f.MinLevel, f.HasLevel = level, true
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 500
	}
	entries, err := logging.Query(path, f, min(limit, maxLogLimit))
	if err != nil {
		return out, fmt.Errorf("the log cannot be read: %w", err)
	}
	for _, e := range entries {
		out = append(out, logLine(e))
	}
	return out, nil
}

func activityCall(r activity.Record) ActivityCall {
	c := ActivityCall{
		ID: printable(r.SpanID), Time: r.Time.Format(time.RFC3339Nano), Tool: printable(r.Tool),
		Connection: printable(r.Connection), ConnectionType: printable(r.ConnectionType), Access: printable(r.Access),
		Outcome: printable(r.Outcome), Refusal: printable(r.Refusal), Error: printable(r.Error),
		DurationMs: r.DurationMS, Running: r.Running,
		Arguments: printable(argumentLine(r.Arguments, 160)), UpstreamErrors: r.UpstreamErrors,
		Origin: printable(r.Origin), Name: printable(r.Name),
	}
	if r.Client != nil {
		c.Client = printable(strings.TrimSpace(r.Client.Name + " " + r.Client.Version))
	}
	if r.Tool == "" && len(r.Operations) > 0 {
		// What mux did on its own is described by its one operation.
		c.Name = printable(r.Name + " " + r.Operations[0].Target)
	}
	return c
}

func logLine(e logging.Entry) LogLine {
	l := LogLine{Attrs: []LogAttr{}, Foreign: printable(e.Foreign)}
	if e.Foreign != "" {
		return l
	}
	l.Time = e.Time.Format(time.RFC3339Nano)
	l.Level = e.Level.String()
	l.Component = printable(e.Component)
	l.Message = printable(e.Message)
	l.Call = printable(e.SpanID)
	l.PID = e.PID
	for _, a := range e.Attrs {
		l.Attrs = append(l.Attrs, LogAttr{Key: printable(a.Key), Value: printable(attrText(a.Value))})
	}
	return l
}

func attrText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "null"
	case json.Number:
		return x.String()
	default:
		if raw, err := json.Marshal(x); err == nil {
			return string(raw)
		}
		return fmt.Sprint(x)
	}
}

// watchActivity tells the frontend when a call of this instance starts or
// ends, so the Activity view follows without asking. Changes come in bursts —
// a call that makes fifty requests ends once — and are passed on at most a
// few times a second.
func (a *App) watchActivity(done <-chan struct{}) {
	if a.obs == nil || a.emitEvent == nil {
		return
	}
	changes, cancel := a.obs.store.Subscribe()
	defer cancel()
	for {
		select {
		case <-done:
			return
		case <-changes:
			a.emitEvent("activity:changed", nil)
			select {
			case <-done:
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

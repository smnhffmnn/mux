package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/blob"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/journal"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/telemetry"
	"github.com/smnhffmnn/mux/internal/tools"
)

var (
	provisioningLog = logging.For("provisioning")
	blobLog         = logging.For("blob")
)

// How long the end of a process may spend sending what is queued for a
// collector. The journal is complete before the sending starts; a stdio
// instance is the child of a client that is waiting for it to go away.
const (
	stdioShutdownTimeout  = 2 * time.Second
	serverShutdownTimeout = 5 * time.Second
)

// logTunnelFailed reports a tunnel that is configured and did not come up.
func logTunnelFailed(name string, err error) {
	logger.Error("tunnel not started, connections using it will be skipped", "tunnel", name, logging.Err(err))
}

// journalOptions turns the [log] limits into the options of a journal file.
// Invalid values are reported and replaced by the defaults.
func journalOptions(cfg *config.Config) journal.Options {
	// What is invalid here is named once, by applyLogConfig.
	size, err := cfg.LogSettings().EffectiveMaxSize()
	if err != nil {
		size = 0
	}
	return journal.Options{MaxSize: size, MaxFiles: max(cfg.LogSettings().MaxFiles, 0)}
}

// applyLogConfig applies the [log] section. It runs right after the
// configuration is loaded; until then the log works with its defaults and
// whatever MUX_LOG_LEVEL says.
func applyLogConfig(cfg *config.Config) {
	level, err := logging.ParseLevel(cfg.LogSettings().EffectiveLevel())
	if err != nil {
		logger.Warn("invalid log level, using info", logging.Err(err))
	}
	levels := make(map[string]slog.Level, len(cfg.LogSettings().Levels))
	for component, name := range cfg.LogSettings().Levels {
		l, err := logging.ParseLevel(name)
		if err != nil {
			logger.Warn("invalid log level for a component, ignored", "for", component, logging.Err(err))
			continue
		}
		levels[component] = l
	}
	if _, err := cfg.LogSettings().EffectiveMaxSize(); err != nil {
		logger.Warn("invalid max_size, using the default", logging.Err(err))
	}
	if n := cfg.LogSettings().MaxFiles; n < 0 {
		logger.Warn("invalid max_files, using the default", "value", n, "default", journal.DefaultMaxFiles)
	}
	format := cfg.LogSettings().EffectiveStderrFormat()
	switch strings.ToLower(format) {
	case "", logging.FormatText, logging.FormatJSON:
	default:
		logger.Warn("unknown stderr_format, using text", "value", format)
		format = logging.FormatText
	}
	logging.Configure(logging.Settings{
		Level:   level,
		Levels:  levels,
		Format:  format,
		Journal: journalOptions(cfg),
	})
}

// observability is the activity journal and the telemetry of a process.
type observability struct {
	store     *activity.Store
	telemetry *telemetry.Telemetry
	// once makes Shutdown safe to reach from more than one way out of the
	// process.
	once sync.Once
}

// startObservability opens the activity journal and starts recording tool
// calls. A journal that cannot be opened is reported and replaced by the
// memory of the process: mux serves its tools either way.
func startObservability(cfg *config.Config, stdio bool) *observability {
	if err := telemetry.SetArgumentsMode(cfg.Activity.Arguments); err != nil {
		logger.Warn("invalid [activity] arguments, using names", logging.Err(err))
	}
	store, err := activity.Open(config.LogDir(), journalOptions(cfg))
	if err != nil {
		logger.Error("activity journal not available, keeping the last calls in memory only", logging.Err(err))
	}

	export := telemetry.ExportOptions{
		Endpoint: cfg.Telemetry.Endpoint,
		Traces:   cfg.Telemetry.Traces,
		Logs:     cfg.Telemetry.Logs,
		Content:  cfg.Telemetry.Content,
	}
	// The headers carry the collector's credential and live in the secret
	// store. A vault that is still locked has none to give: export then
	// runs without them, which a collector that wants them will refuse.
	if raw, err := config.GetSecret(config.TelemetryHeadersSecret); err == nil && raw != "" {
		if headers, err := telemetry.ParseHeaders(raw); err != nil {
			logger.Warn("telemetry headers ignored", "key", config.TelemetryHeadersSecret, logging.Err(err))
		} else {
			export.Headers = headers
		}
	}

	return &observability{
		store: store,
		telemetry: telemetry.Setup(context.Background(), telemetry.Options{
			Store:          store,
			LogCalls:       cfg.Activity.LogCalls(),
			Version:        version,
			InstallationID: config.InstanceIdentity().ID,
			Export:         export,
		}),
	}
}

// Shutdown ends the recording: calls still running are written as
// interrupted, and what is queued for a collector gets timeout to be sent.
func (o *observability) Shutdown(timeout time.Duration) {
	if o == nil {
		return
	}
	o.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := o.telemetry.Shutdown(ctx); err != nil {
			logger.Warn("telemetry did not shut down cleanly", logging.Err(err))
		}
		_ = o.store.Close()
	})
}

// Mount adds GET /audit/ssh to the loopback listener: the ssh operations of
// all calls, read from the journal. It sits behind the guard of the blob
// routes: it answers programs on this machine, not a page in a browser.
//
// The journal and the log have no endpoints of their own. They are read from
// their files — by the command line and by the desktop app — and a listener
// that every program on the machine can reach, the tools of an agent among
// them, is not the place for them.
func (o *observability) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /audit/ssh", blob.Guard(tools.SSHAuditHandler()))
}

// Limits of one answer.
const (
	defaultActivityLimit = 50
	defaultLogLimit      = 200
	maxLogLimit          = 2000
)

// separateRunning makes the two lists of an answer disjoint: a call this
// instance is running is in running, every other call in calls. The two are
// read one after the other — a call that ended in between is in both, and
// one that is running is found in the journal as unfinished.
func separateRunning(running, calls []activity.Record) ([]activity.Record, []activity.Record) {
	ended := make(map[string]bool, len(calls))
	rest := make([]activity.Record, 0, len(calls))
	for _, c := range calls {
		if c.Running {
			continue
		}
		rest = append(rest, c)
		if c.Outcome != activity.OutcomeUnfinished {
			ended[c.SpanID] = true
		}
	}
	still := make([]activity.Record, 0, len(running))
	for _, r := range running {
		if !ended[r.SpanID] {
			still = append(still, r)
		}
	}
	return still, rest
}

// callResponse is what "mux activity show --json" prints: one call and the
// records of the diagnostic log written during it, oldest first.
type callResponse struct {
	Call activity.Record   `json:"call"`
	Log  []json.RawMessage `json:"log"`
}

// entryJSON renders a log record as it stands in the file. A line that is not
// a record becomes an object with the line in "foreign".
func entryJSON(e logging.Entry) json.RawMessage {
	if e.Foreign != "" {
		raw, _ := json.Marshal(map[string]string{"foreign": e.Foreign})
		return raw
	}
	return json.RawMessage(strings.TrimRight(string(e.AppendJSON(nil)), "\n"))
}

// activityFilter builds the filter of an activity query from named values —
// the query parameters of a request, or the flags of the command line.
func activityFilter(get func(string) string, now time.Time) (activity.Filter, error) {
	f := activity.Filter{
		Connection: get("connection"),
		Tool:       get("tool"),
		Errors:     truthy(get("errors")),
		Writes:     truthy(get("writes")),
		Outcome:    get("outcome"),
		Client:     get("client"),
		Trace:      get("trace"),
		Origin:     get("origin"),
	}
	// path.Match reports a malformed pattern only when it gets that far
	// into it; ask once, so that "[" is a wrong pattern and not no calls.
	if _, err := path.Match(f.Tool, ""); err != nil {
		return f, fmt.Errorf("tool: %q is not a pattern (* and ? stand for any text and any character, [a-z] for a range, a backslash takes the meaning from the next character)", f.Tool)
	}
	var err error
	if f.Since, err = parseTime(get("since"), now); err != nil {
		return f, fmt.Errorf("since: %w", err)
	}
	if f.Until, err = parseTime(get("until"), now); err != nil {
		return f, fmt.Errorf("until: %w", err)
	}
	switch f.Outcome {
	case "", activity.OutcomeOK, activity.OutcomeError, activity.OutcomeRefused,
		activity.OutcomeInterrupted, activity.OutcomeUnfinished:
	default:
		return f, fmt.Errorf("outcome: %q is not one of ok, error, refused, interrupted, unfinished", f.Outcome)
	}
	return f, nil
}

// logFilter builds the filter of a log query from named values.
func logFilter(get func(string) string, now time.Time) (logging.Filter, error) {
	f := logging.Filter{
		Component: get("component"),
		Trace:     get("trace"),
		Span:      get("call"),
	}
	if name := get("level"); name != "" {
		level, err := logging.ParseLevel(name)
		if err != nil {
			return f, err
		}
		f.MinLevel, f.HasLevel = level, true
	}
	if v := get("pid"); v != "" {
		pid, err := strconv.Atoi(v)
		if err != nil {
			return f, fmt.Errorf("pid: %q is not a number", v)
		}
		f.PID = pid
	}
	var err error
	if f.Since, err = parseTime(get("since"), now); err != nil {
		return f, fmt.Errorf("since: %w", err)
	}
	if f.Until, err = parseTime(get("until"), now); err != nil {
		return f, fmt.Errorf("until: %w", err)
	}
	return f, nil
}

// parseTime reads a point in time: a duration back from now ("90s", "2h",
// "3d"), or a timestamp — RFC 3339, or a date with an optional time of day in
// the local zone ("2026-01-02", "2026-01-02 15:04", "2026-01-02 15:04:05").
// An empty string is the zero time.
func parseTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.ParseFloat(days, 64); err == nil && n >= 0 {
			return now.Add(-time.Duration(n * 24 * float64(time.Hour))), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is neither a duration (2h, 3d) nor a time (2026-01-02 15:04)", s)
}

func truthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

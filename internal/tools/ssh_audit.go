package tools

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/redact"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

// Audit trail for the ssh connection type.
//
// Every command and file copy a connection runs — and every one it refuses —
// is an operation of the tool call it belongs to, in the activity journal,
// and one line in the log. GET /audit/ssh on the loopback listener answers
// "what did the agent just run on that host" from the journal: the ssh
// operations of all calls, newest first, in the shape this endpoint has had
// since before there was a journal.

// SSHAuditEntry is one ssh operation, as the ssh tools report it and as
// GET /audit/ssh returns it.
type SSHAuditEntry struct {
	// Time is when the operation started where one is recorded, and when
	// it ended in what GET /audit/ssh returns.
	Time       time.Time `json:"time"`
	Connection string    `json:"connection"`
	Target     string    `json:"target"` // user@host:port
	Tool       string    `json:"tool"`   // exec, upload, download
	// Command is the command line as sent (exec) or "local → remote" /
	// "remote → local" (file copies), with credentials replaced.
	Command string `json:"command"`
	// Refused holds the policy reason when the operation never ran.
	Refused    string `json:"refused,omitempty"`
	DurationMS int64  `json:"durationMs"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	// Bytes counts stdout (exec) or the file (copies); StderrBytes is exec only.
	Bytes       int64  `json:"bytes"`
	StderrBytes int64  `json:"stderrBytes,omitempty"`
	Error       string `json:"error,omitempty"`
}

// recordSSH records an ssh operation: as an operation of the running tool
// call, and as one line in the log. e.Time may be left zero; the operation
// then ended now and started DurationMS before.
func recordSSH(ctx context.Context, e SSHAuditEntry) {
	duration := time.Duration(e.DurationMS) * time.Millisecond
	if e.Time.IsZero() {
		e.Time = time.Now().Add(-duration)
	}
	user, host, port := splitTarget(e.Target)
	r := telemetry.SSHRecord{
		Tool: e.Tool, User: user, Host: host, Port: port, Command: e.Command,
		Start: e.Time, Duration: duration,
		ExitCode: e.ExitCode, Bytes: e.Bytes, StderrBytes: e.StderrBytes,
		Err: e.Error,
	}
	command := redact.Command(e.Command)
	if telemetry.NamesOnly() {
		// The setting that keeps what was said out of the journal keeps it
		// out of the log as well.
		command = ""
		e.Error, e.Refused = errorMark(e.Error), errorMark(e.Refused)
	}
	if e.Refused != "" {
		r.Refused = telemetry.RefusedPolicy
		telemetry.MarkRefused(ctx, telemetry.RefusedPolicy, e.Refused)
		telemetry.RecordSSH(ctx, r)
		sshLog.WarnContext(ctx, e.Tool+" refused",
			"connection", e.Connection, "target", e.Target, "command", command,
			"reason", redact.Text(e.Refused, 300))
		return
	}
	telemetry.RecordSSH(ctx, r)

	attrs := []any{"connection", e.Connection, "target", e.Target, "command", command,
		"duration", duration, "bytes", e.Bytes}
	if e.ExitCode != nil {
		attrs = append(attrs, "exit", *e.ExitCode)
	}
	if e.StderrBytes > 0 {
		attrs = append(attrs, "stderr_bytes", e.StderrBytes)
	}
	if e.Error != "" {
		attrs = append(attrs, "err", redact.Text(redact.FirstLine(e.Error), 300))
		sshLog.WarnContext(ctx, e.Tool+" failed", attrs...)
		return
	}
	sshLog.InfoContext(ctx, e.Tool, attrs...)
}

// splitTarget takes "user@host:port" apart.
func splitTarget(target string) (user, host string, port int) {
	addr := target
	if i := strings.LastIndex(target, "@"); i >= 0 {
		user, addr = target[:i], target[i+1:]
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return user, addr, 0
	}
	port, _ = strconv.Atoi(p)
	return user, h, port
}

// activityStore is the journal the audit endpoint reads; nil until main has
// opened it.
var activityStore *activity.Store

// SetActivityStore gives the tools package the activity journal.
func SetActivityStore(s *activity.Store) { activityStore = s }

// sshAuditMax is the most entries GET /audit/ssh returns.
const sshAuditMax = 500

// sshAuditEntries returns the newest ssh operations from the journal, at most
// limit, optionally for one connection.
func sshAuditEntries(connection string, limit int) ([]SSHAuditEntry, error) {
	out := []SSHAuditEntry{}
	if activityStore == nil {
		return out, nil
	}
	// A call holds few ssh operations — usually one — so asking for as many
	// calls as entries are wanted is enough.
	records, err := activityStore.Query(activity.Filter{
		Connection: connection, OperationKind: activity.KindSSH,
	}, limit)
	for _, r := range records {
		for i := len(r.Operations) - 1; i >= 0 && len(out) < limit; i-- {
			op := r.Operations[i]
			if op.Kind != activity.KindSSH {
				continue
			}
			e := SSHAuditEntry{
				// The moment the operation ended, as this endpoint has
				// always given it.
				Time:        r.Time.Add(time.Duration(op.OffsetMS+op.DurationMS) * time.Millisecond),
				Connection:  r.Connection,
				Target:      op.Target,
				Tool:        op.Name,
				Command:     op.Detail,
				DurationMS:  op.DurationMS,
				ExitCode:    op.ExitCode,
				Bytes:       op.Bytes,
				StderrBytes: op.StderrBytes,
				Error:       op.Error,
			}
			if op.Refused != "" {
				// The wording of the refusal is the refusal operation of
				// the same call.
				e.Refused = op.Refused
				for _, other := range r.Operations {
					if other.Kind == activity.KindRefusal && other.Detail != "" {
						e.Refused = other.Detail
						break
					}
				}
			}
			out = append(out, e)
		}
	}
	return out, err
}

// SSHAuditHandler serves GET /audit/ssh: the recent ssh operations, newest
// first. Query parameters: connection (filter), limit (default 100, at most
// sshAuditMax).
func SSHAuditHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := 100
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = min(n, sshAuditMax)
			}
		}
		entries, err := sshAuditEntries(r.URL.Query().Get("connection"), limit)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err != nil && len(entries) == 0 {
			// An empty list would say that nothing was done.
			sshLog.Warn("the activity journal could not be read for the ssh audit", logging.Err(err))
			w.WriteHeader(http.StatusInternalServerError)
			_ = enc.Encode(map[string]any{"error": "the activity journal cannot be read; the log of mux says why"})
			return
		}
		answer := map[string]any{
			"capacity": sshAuditMax,
			"count":    len(entries),
			"entries":  entries,
		}
		if err != nil {
			answer["incomplete"] = true
		}
		_ = enc.Encode(answer)
	}
}

// errorMark stands for a text that is not recorded: it says that there was
// one.
func errorMark(text string) string {
	if text == "" {
		return ""
	}
	return "(not recorded)"
}

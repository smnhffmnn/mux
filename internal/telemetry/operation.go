package telemetry

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/net/idna"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/redact"
)

// Operation is a span for one thing mux does to the outside while serving a
// call: a statement, a command, a session. HTTP requests need none of this —
// a client built with Transport records them by itself.
type Operation struct {
	span trace.Span
	once sync.Once
	// quotesData is set for a statement: the error text of a database
	// quotes the values of the statement that failed.
	quotesData bool
	// secrets are the values of the secret arguments of the call the
	// operation belongs to.
	secrets []string
}

// start opens a client span below whatever span ctx carries.
func start(ctx context.Context, kind, name string, attrs ...attribute.KeyValue) (context.Context, *Operation) {
	attrs = append(attrs, attribute.String(attrOperationKind, kind))
	ctx, span := tracer().Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...))
	return ctx, &Operation{span: span, quotesData: kind == activity.KindDB, secrets: secretsOf(ctx)}
}

// secretsOf returns the values of the secret arguments of the call ctx
// belongs to.
func secretsOf(ctx context.Context) []string {
	if c := callFrom(ctx); c != nil {
		return c.secrets
	}
	return nil
}

// secretToken stands for the value of a secret argument while the patterns
// run over a text. A word of lower-case letters, long enough to pass for a
// credential: a pattern that reads the text as a URL, a command line, a pair
// or "Bearer …" reads it as the value it stands for and takes it whole, and
// none changes its case.
const secretToken = "qzxknownvaluestandin"

// maskSecrets puts the token in place of the values of the secret arguments
// of a call; unmaskSecrets turns what is left of it into the mark.
//
// A value that could itself be the name of a credential — PGPASSWORD under
// "secret_name", but also the password "MyPassword2024" — is not masked: a
// pattern that finds a credential by the name in front of it needs to see
// that name. It goes afterwards, wherever it still stands.
func maskSecrets(text string, secrets []string) string {
	for _, secret := range secrets {
		if !nameLike(secret) && strings.Contains(text, secret) {
			text = strings.ReplaceAll(text, secret, secretToken)
		}
	}
	return text
}

// unmaskSecrets marks what stands for a value of a secret argument in a text
// that has been through the patterns, and the values that were left in it
// for the patterns to go by.
func unmaskSecrets(text string, secrets []string) string {
	text = strings.ReplaceAll(text, secretToken, redact.Mark)
	for _, secret := range secrets {
		if nameLike(secret) && strings.Contains(text, secret) {
			text = strings.ReplaceAll(text, secret, redact.Mark)
		}
	}
	// A text that was cut may end in the middle of the word, or of a value.
	end := strings.TrimSuffix(text, "…")
	cut := 0
	for n := len(secretToken) - 1; n >= 4 && cut == 0; n-- {
		if strings.HasSuffix(end, secretToken[:n]) {
			cut = n
		}
	}
	for _, secret := range secrets {
		if !nameLike(secret) {
			continue
		}
		for n := len(secret) - 1; n >= 4 && n > cut; n-- {
			if strings.HasSuffix(end, secret[:n]) {
				cut = n
			}
		}
	}
	if cut > 0 {
		return end[:len(end)-cut] + redact.Mark + text[len(end):]
	}
	return text
}

// nameLike reports whether the value of a secret argument could be the name
// of a credential: one word, with a word in it that names one.
func nameLike(secret string) bool {
	return len(secret) <= 64 && oneWord.MatchString(secret) && redact.SecretName(secret)
}

var oneWord = regexp.MustCompile(`^[A-Za-z_][\w.-]*$`)

// withoutSecrets replaces the values of the secret arguments of a call in a
// text that has been through the patterns already: a URL, a statement. The
// values are sorted, longest first, so that one that contains another goes
// whole.
func withoutSecrets(text string, secrets []string) string {
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			text = strings.ReplaceAll(text, secret, redact.Mark)
		}
	}
	return text
}

// End closes the operation. A non-nil err marks it as failed.
func (o *Operation) End(err error) {
	o.once.Do(func() {
		if err != nil {
			o.span.SetAttributes(attribute.String(attrErrorType, errorType(err)))
			o.span.SetStatus(codes.Error, errorText(err.Error(), o.quotesData, o.secrets))
		}
		o.span.End()
	})
}

// Fail closes the operation as failed without a Go error at hand.
func (o *Operation) Fail(errType, message string) {
	o.once.Do(func() {
		o.span.SetAttributes(attribute.String(attrErrorType, errType))
		o.span.SetStatus(codes.Error, errorText(message, o.quotesData, o.secrets))
		o.span.End()
	})
}

// errorText is what a record keeps of an error: nothing where only names are
// recorded; otherwise its first line up to where a payload begins, redacted
// and bounded. Below that line tools put what the far side sent — the output
// of a command that was killed, the body of an HTTP error — and that is a
// result, which a record does not hold.
//
// The error text of a database quotes the values of the statement, without
// escaping them: with quotesData, everything between the first and the last
// quote is replaced, before the text is cut to a line — a value may hold a
// line break. secrets are the values of the secret arguments of the call:
// an error that mux itself builds from an argument ("invalid header line …")
// must not carry one into the record.
func errorText(text string, quotesData bool, secrets []string) string {
	if recordsNamesOnly() {
		return ""
	}
	if text == "" {
		return ""
	}
	// What is kept is a line of a few hundred bytes. A text of megabytes
	// is not read to its end for it.
	whole := len(text)
	text = redact.Cut(text, maxErrorSource)
	text = maskSecrets(text, secrets)
	if quotesData {
		text = redact.Quoted(text)
	}
	if out := unmaskSecrets(redact.Text(redact.Headline(text), maxErrorText), secrets); out != "" {
		return out
	}
	// The text begins with what the far side sent: there is no message of
	// the tool's in front of it.
	return fmt.Sprintf("(an answer of %d bytes, no message)", whole)
}

// maxErrorSource is how much of an error text is looked at.
const maxErrorSource = 16 * 1024

// said is a text an operation or an event is recorded with — a URL, a
// statement, a command line, the wording of a refusal — or nothing where
// only names are recorded: with that setting a record says that something
// was done and to what, not what was said.
func said(text string) string {
	if recordsNamesOnly() {
		return ""
	}
	return text
}

// Bytes records how much the operation transferred.
func (o *Operation) Bytes(n int64) {
	o.span.SetAttributes(attribute.Int64(attrOperationBytes, n))
}

// RowsReturned records how many rows a statement returned.
func (o *Operation) RowsReturned(n int64) {
	o.span.SetAttributes(attribute.Int64(attrDBReturned, n))
}

// RowsAffected records how many rows a statement changed.
func (o *Operation) RowsAffected(n int64) {
	o.span.SetAttributes(attribute.Int64(attrDBAffected, n))
}

// DB systems, in the terms of db.system.name.
const (
	DBMariaDB    = "mariadb"
	DBPostgreSQL = "postgresql"
	DBClickHouse = "clickhouse"
)

// StartDB opens the operation for one SQL statement. The statement is
// recorded without its data: literals replaced, comments removed (see
// redact.SQL). host and port name the server; port may be zero.
func StartDB(ctx context.Context, system, namespace, host string, port int, statement string) (context.Context, *Operation) {
	op := sqlOperation(statement)
	name := op
	if namespace != "" {
		name = op + " " + namespace
	}
	attrs := []attribute.KeyValue{
		attribute.String(attrDBSystem, system),
		attribute.String(attrDBOperation, op),
		attribute.String(attrDBQuery, said(withoutSecrets(redact.SQL(system, statement), secretsOf(ctx)))),
	}
	if namespace != "" {
		attrs = append(attrs, attribute.String(attrDBNamespace, namespace))
	}
	if host != "" {
		attrs = append(attrs, attribute.String(attrServerAddr, host))
		if port != 0 {
			attrs = append(attrs, attribute.Int(attrServerPort, port))
		}
	}
	return start(ctx, activity.KindDB, name, attrs...)
}

// sqlOperation returns the first keyword of a statement in upper case, or
// "SQL" when there is none to be found. For a statement that begins with
// WITH or EXPLAIN that keyword is the honest answer: what follows it would
// take a parser to tell.
func sqlOperation(statement string) string {
	s := strings.TrimLeft(statement, " \t\r\n(")
	end := strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
	if end < 0 {
		end = len(s)
	}
	if end == 0 || end > 16 {
		return "SQL"
	}
	return strings.ToUpper(s[:end])
}

// SSHRecord describes an ssh operation that is over — or that was refused
// before it began.
type SSHRecord struct {
	Tool    string // exec, upload, download
	User    string
	Host    string
	Port    int
	Command string
	Start   time.Time
	// Duration is zero for an operation that was refused.
	Duration    time.Duration
	ExitCode    *int
	Bytes       int64
	StderrBytes int64
	// Refused is the code of the refusal, when a rule of the connection
	// stopped the operation.
	Refused string
	// Err is what went wrong, when something did.
	Err string
}

// RecordSSH records an ssh operation after the fact, with the times it
// actually had. The ssh tools know everything about an operation only when
// it is over; this spares them carrying a span through it.
func RecordSSH(ctx context.Context, r SSHRecord) {
	attrs := []attribute.KeyValue{
		attribute.String(attrOperationKind, activity.KindSSH),
		attribute.String(attrNetProtocol, "ssh"),
		attribute.String(attrSSHUser, r.User),
		attribute.String(attrServerAddr, r.Host),
		attribute.Int(attrServerPort, r.Port),
		attribute.String(attrSSHCommand, said(unmaskSecrets(redact.Command(maskSecrets(r.Command, secretsOf(ctx))), secretsOf(ctx)))),
	}
	if r.ExitCode != nil {
		attrs = append(attrs, attribute.Int(attrExitCode, *r.ExitCode))
	}
	if r.Bytes != 0 {
		attrs = append(attrs, attribute.Int64(attrOperationBytes, r.Bytes))
	}
	if r.StderrBytes != 0 {
		attrs = append(attrs, attribute.Int64(attrSSHStderrBytes, r.StderrBytes))
	}
	if r.Refused != "" {
		attrs = append(attrs, attribute.String(attrRefusalReason, r.Refused))
	}
	_, span := tracer().Start(ctx, "ssh "+r.Tool,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithTimestamp(r.Start),
		trace.WithAttributes(attrs...))
	if r.Err != "" {
		span.SetAttributes(attribute.String(attrErrorType, "_OTHER"))
		span.SetStatus(codes.Error, errorText(r.Err, false, secretsOf(ctx)))
	}
	// The end is given, not measured: the record keeps it as it is.
	span.SetAttributes(attribute.Bool(attrEndGiven, true))
	span.End(trace.WithTimestamp(r.Start.Add(r.Duration)))
}

// StartMail opens the operation for a session with a mail server. protocol is
// "imap" or "smtp".
func StartMail(ctx context.Context, protocol, host string, port int) (context.Context, *Operation) {
	return start(ctx, activity.KindMail, protocol,
		attribute.String(attrNetProtocol, protocol),
		attribute.String(attrServerAddr, host),
		attribute.Int(attrServerPort, port))
}

// StartMCP opens the operation for a tool call forwarded to an upstream MCP
// server. tool is the name the upstream knows it by.
func StartMCP(ctx context.Context, tool, upstreamURL string) (context.Context, *Operation) {
	attrs := []attribute.KeyValue{
		attribute.String(attrMCPMethod, valueToolsCall),
		attribute.String(attrToolName, tool),
	}
	if u, err := url.Parse(upstreamURL); err == nil && u.Hostname() != "" {
		attrs = append(attrs, attribute.String(attrServerAddr, u.Hostname()))
		if port := portOf(u); port != 0 {
			attrs = append(attrs, attribute.Int(attrServerPort, port))
		}
	}
	return start(ctx, activity.KindMCP, valueToolsCall+" "+tool, attrs...)
}

// FileWritten records that mux wrote a file on the machine it runs on. The
// agent chooses such paths and the content may come from anywhere; the record
// is where the owner of the machine sees afterwards what landed where.
func FileWritten(ctx context.Context, path string, size int64) {
	event(ctx, eventFileWrite,
		attribute.String(attrFilePath, path),
		attribute.Int64(attrFileSize, size))
	// A call that wrote a file here changed something, whoever chose the
	// path — a stdio instance without a blob store puts results into its
	// output directory. Said on the span, so that the journal and the
	// export say the same.
	if c := callFrom(ctx); c != nil {
		c.mu.Lock()
		access := c.access
		c.mu.Unlock()
		if access == "" {
			access = c.declared
		}
		if access == activity.AccessRead {
			SetAccess(ctx, activity.AccessWrite)
		}
	}
}

// Note records something about the call that is none of the above and that
// its reader should know: a fallback taken, a part skipped.
func Note(ctx context.Context, text string) {
	event(ctx, eventNote, attribute.String(attrNoteText, said(unmaskSecrets(redact.Text(maskSecrets(text, secretsOf(ctx)), maxDetail), secretsOf(ctx)))))
}

// event adds an event to the tool call ctx belongs to, or — outside a call —
// to the span ctx carries.
func event(ctx context.Context, name string, attrs ...attribute.KeyValue) {
	if c := callFrom(ctx); c != nil {
		c.addEvent(name, attrs...)
		return
	}
	trace.SpanFromContext(ctx).AddEvent(name, trace.WithAttributes(attrs...))
}

// Transport wraps the transport of an HTTP client so that every request it
// sends is recorded: method, host, URL without credentials and with its query
// values redacted, status, size of the answer. Requests made while serving a
// tool call — with that call's context — appear as operations of the call;
// the others are recorded on their own.
//
// Each attempt is a request of its own: a client that repeats a request
// after a 429 shows two operations, the first with the status that caused
// the second.
//
// No trace header is added to the request. The services mux calls take no
// part in the trace, and a trace ID is nothing to hand to them.
func Transport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{base: base}
}

type transport struct {
	base http.RoundTripper
}

// ownPort is the port mux itself listens on, on the loopback interface.
var ownPort atomic.Int32

// SetOwnPort tells the transports which port is mux's own. A tool does not
// call the instance it runs in — or the one next to it on the same machine:
// that listener serves the blob store, the vault and the MCP endpoint to
// programs of the machine's owner, and a tool is driven by an agent. An
// "http" connection pointed at 127.0.0.1 would otherwise reach through it
// what no tool is given.
func SetOwnPort(port int) { ownPort.Store(int32(port)) }

// ErrOwnListener is the error of a request a tool sent to mux itself.
var ErrOwnListener = errors.New("the address is mux's own listener, which tools do not call")

// toOwnListener reports whether a request goes to mux's own listener: the
// loopback interface, written as an address or as "localhost", and mux's
// port. It reads the host the way the listener's own check reads the Host
// header of what arrives — so whatever that check would let through as
// loopback is refused here first. An address with a zone ("%lo0") is the
// address; an IPv4 address inside an IPv6 one is the IPv4 address.
//
// A host that is not an address is resolved the way the dial will resolve
// it: the resolver of the system reads "127.1", "2130706433" and
// "0x7f000001" as the loopback address, and a name may point there.
//
// This is an obstacle, not a boundary. A name that changes what it resolves
// to between this look and the dial, or a forwarder on another port, gets a
// request there — and is then met by the listener's check of the Host
// header on the routes that have one.
func toOwnListener(req *http.Request) bool {
	port := int(ownPort.Load())
	if port == 0 {
		return false
	}
	if portOf(req.URL) == port {
		host := req.URL.Hostname()
		// As the HTTP client reads it: a host that is not ASCII is mapped
		// first, and full-width digits become digits.
		if ascii, err := idna.Lookup.ToASCII(host); err == nil {
			host = ascii
		}
		if loopback(host) || resolvesToLoopback(req.Context(), host) {
			return true
		}
	}
	if req.Host != "" {
		if host, p, err := net.SplitHostPort(req.Host); err == nil && p == strconv.Itoa(port) && loopback(host) {
			return true
		}
	}
	return false
}

// resolvesToLoopback reports whether a host that is not written as an
// address resolves to the loopback interface. It is asked only for requests
// to the port mux itself listens on.
func resolvesToLoopback(ctx context.Context, host string) bool {
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		// An address: loopback has judged it.
		return false
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		// A name that does not resolve does not connect either. One whose
		// answer is still on its way may: the dial waits longer than this
		// look, so a name that is slow to resolve is not let through on
		// the port that is mux's own. A call that was cancelled meanwhile
		// is not a refusal.
		return ctx.Err() != nil && parent.Err() == nil
	}
	for _, addr := range addrs {
		if addr = addr.Unmap(); addr.IsLoopback() || addr.IsUnspecified() {
			return true
		}
	}
	return false
}

func loopback(host string) bool {
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsUnspecified()
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if toOwnListener(req) {
		MarkRefused(req.Context(), RefusedPolicy, ErrOwnListener.Error())
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, ErrOwnListener
	}
	attrs := []attribute.KeyValue{
		attribute.String(attrOperationKind, activity.KindHTTP),
		attribute.String(attrHTTPMethod, req.Method),
		attribute.String(attrURLFull, said(withoutSecrets(redact.URL(req.URL), secretsOf(req.Context())))),
		attribute.String(attrServerAddr, req.URL.Hostname()),
	}
	if port := portOf(req.URL); port != 0 {
		attrs = append(attrs, attribute.Int(attrServerPort, port))
	}
	ctx, span := tracer().Start(req.Context(), req.Method,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...))

	out := req.WithContext(ctx)
	if _, ok := ctx.Deadline(); ok {
		// http.Client enforces its Timeout twice on a transport it does
		// not know: through the context and through Request.Cancel. Both
		// fire at the same moment, and which one the transport notices
		// first decides between "context deadline exceeded" and "request
		// canceled". The context carries the deadline; one is enough.
		out.Cancel = nil
	}
	resp, err := t.base.RoundTrip(out)
	if err != nil {
		span.SetAttributes(attribute.String(attrErrorType, httpErrorType(err)))
		span.SetStatus(codes.Error, errorText(err.Error(), false, secretsOf(req.Context())))
		span.End()
		return nil, err
	}
	span.SetAttributes(attribute.Int(attrHTTPStatus, resp.StatusCode))
	if resp.StatusCode >= 400 {
		span.SetAttributes(attribute.String(attrErrorType, strconv.Itoa(resp.StatusCode)))
		span.SetStatus(codes.Error, "")
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// An upgraded connection (a WebSocket): the body is the connection
		// itself and stays open for as long as it is used. The operation is
		// the upgrade.
		span.End()
		return resp, nil
	}
	// The request is over when its body has been read, not when the
	// headers arrive: the span ends with the body.
	resp.Body = &countingBody{ReadCloser: resp.Body, span: span, secrets: secretsOf(req.Context())}
	return resp, nil
}

// CloseIdleConnections passes through, so http.Client.CloseIdleConnections
// keeps working on a wrapped transport.
func (t *transport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// countingBody counts what is read from a response body and ends the span of
// the request when the body is finished or closed.
type countingBody struct {
	io.ReadCloser
	span    trace.Span
	secrets []string
	// n is atomic: closing a body from another goroutine is how a read
	// that hangs is unblocked.
	n    atomic.Int64
	once sync.Once
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	if err != nil {
		if !errors.Is(err, io.EOF) {
			b.end(err)
		} else {
			b.end(nil)
		}
	}
	return n, err
}

func (b *countingBody) Close() error {
	err := b.ReadCloser.Close()
	b.end(nil)
	return err
}

func (b *countingBody) end(err error) {
	b.once.Do(func() {
		b.span.SetAttributes(attribute.Int64(attrHTTPBodySize, b.n.Load()))
		if err != nil {
			b.span.SetAttributes(attribute.String(attrErrorType, httpErrorType(err)))
			b.span.SetStatus(codes.Error, errorText(err.Error(), false, b.secrets))
		}
		b.span.End()
	})
}

// httpErrorType names a transport error in the terms of error.type.
func httpErrorType(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	}
	return errorType(err)
}

func portOf(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, _ := strconv.Atoi(p)
		return n
	}
	switch u.Scheme {
	case "https", "wss":
		return 443
	case "http", "ws":
		return 80
	}
	return 0
}

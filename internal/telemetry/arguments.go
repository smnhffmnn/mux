package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/smnhffmnn/mux/internal/redact"
)

// Argument modes: how much of what an agent passed to a tool is recorded.
const (
	ArgumentsNames   = "names"
	ArgumentsSummary = "summary"
	ArgumentsFull    = "full"
)

// defaultArguments is the mode of an installation that has not chosen one:
// what was called, and nothing of what was said. The values of arguments
// are content, and content is recorded when its owner asks for it — the
// rule OpenTelemetry gives for tool calls ("SHOULD NOT capture them by
// default, but SHOULD provide an option for users to opt in").
const defaultArguments = ArgumentsNames

// Limits of the argument record.
const (
	// summaryString is the longest text value the summary keeps as it is.
	summaryString = 120
	// summaryItems is how many entries of a list or an object it keeps.
	summaryItems = 8
	// summaryDepth is how deep it follows nested lists and objects.
	summaryDepth = 3
	// summaryTotal bounds the summary of one call.
	summaryTotal = 4 * 1024
	// fullTotal bounds the arguments of one call in full mode.
	fullTotal = 16 * 1024
)

var argumentsMode atomic.Value // string

// SetArgumentsMode sets how arguments are recorded. An unknown mode is an
// error and leaves the setting as it was.
func SetArgumentsMode(mode string) error {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case "":
		argumentsMode.Store(defaultArguments)
	case ArgumentsNames, ArgumentsSummary, ArgumentsFull:
		argumentsMode.Store(m)
	default:
		return fmt.Errorf("unknown arguments mode %q (names, summary or full)", mode)
	}
	return nil
}

func currentArgumentsMode() string {
	if m, ok := argumentsMode.Load().(string); ok {
		return m
	}
	return defaultArguments
}

// recordsNamesOnly reports whether the setting is "names": the least a
// record holds. It then says which tool was called, on which connection, by
// which client, with which outcome and through which operations — and
// nothing of what was said: no argument values, no URL, statement or command
// line, no error text.
func recordsNamesOnly() bool { return currentArgumentsMode() == ArgumentsNames }

// NamesOnly is recordsNamesOnly for the code that writes about an operation
// elsewhere — the log line of an ssh command.
func NamesOnly() bool { return recordsNamesOnly() }

// The summary sorts an argument into a class by its name. The names are the
// vocabulary of mux's own tools; a proxied tool that uses other names for the
// same things falls under the rule for everything else, which keeps only
// what is short and on one line.
var (
	// secretArgument: names whose value is a credential in the arguments of
	// a tool, beyond what redact.SecretName recognizes in any name. Never
	// recorded, in any mode.
	secretArgument = regexp.MustCompile(`(?i)^headers?$|^code$|(device|auth|verification)[-_]?code|^pin$|basic[-_]suffix`)

	// headersName: the value is a set of headers.
	headersName = regexp.MustCompile(`(?i)^headers?$`)

	// environmentName: the value is a set of variables. Their names say
	// what was configured; their values are, as often as not, credentials.
	environmentName = regexp.MustCompile(`(?i)^(env|envs|environment|env[-_]vars|variables)$`)

	// contentName: the value is what was written, said or sent — a body, a
	// text, a prompt. The summary keeps its size.
	contentName = regexp.MustCompile(`(?i)(^|[-_])(body|text|html|content|comment|description|notes?|prompt|task|input|expression|stdin|message|instructions?|zonefile|schema|form[-_]fields|session[-_]options|user[-_]data|script|code[-_]block|markdown|payload|data)$`)

	// urlName: the value is a URL or a path with a query string.
	urlName = regexp.MustCompile(`(?i)(^|[-_])(path|url|urls|uri|endpoint|href|link)$`)

	// sqlName: the value is a SQL statement.
	sqlName = regexp.MustCompile(`(?i)^(query|sql|statement)$`)

	// sqlStatement: what a SQL statement begins with, after any comments.
	// An argument called "query" is as often a search phrase as a
	// statement; for a tool that is not known to speak SQL, only a
	// statement is treated as one.
	sqlStatement = regexp.MustCompile(`(?i)^(?:\s|\(|--[^\n]*\n|#[^\n]*\n|/\*[\s\S]*?\*/)*(select|insert|update|delete|replace|merge|with|show|describe|desc|explain|create|alter|drop|truncate|grant|revoke|set|use|call|begin|commit|rollback|optimize|analyze|pragma|values|kill|lock|unlock|load|copy|vacuum|rename|do|execute|prepare|handler|flush|reset|table)\b`)

	// commandName: the value is a command line or part of one.
	commandName = regexp.MustCompile(`(?i)^(command|cmd|args|argv|arguments)$`)
)

// sqlDialect returns the SQL dialect of a connection type, and whether the
// type speaks SQL at all.
func sqlDialect(connectionType string) (string, bool) {
	switch connectionType {
	case "mariadb":
		return redact.MariaDB, true
	case "postgresql":
		return redact.PostgreSQL, true
	case "supabase":
		// Its tools take statements for two engines: PostgreSQL for the
		// database, another dialect for the logs. Not knowing which, the
		// reading that hides more is taken.
		return "", true
	case "clickhouse":
		return redact.ClickHouse, true
	}
	return "", false
}

// maxArgumentName is how much of an argument name is recorded.
const maxArgumentName = 64

// argumentName prepares the name of an argument for the record. Names come
// from the client like values do: a name can be made to carry one.
func argumentName(name string) string {
	return clean(redact.Scrub(name), maxArgumentName)
}

// summarizeArguments renders the arguments of a call for its record, as a
// JSON document, according to the current mode. raw is whatever the client
// sent as arguments; info says what the tool declares about them. It returns
// "" when there is nothing to record, and — in every mode — the values of the
// secret arguments, which the error text of the call is checked against.
func summarizeArguments(raw any, info ToolInfo) (summary string, secrets []string) {
	args, ok := raw.(map[string]any)
	if !ok {
		// mcp-go hands arguments it did not decode on as raw JSON.
		if msg, isRaw := raw.(json.RawMessage); isRaw {
			if json.Unmarshal(msg, &args) != nil {
				return "", nil
			}
		}
	}
	if len(args) == 0 {
		return "", nil
	}
	r := reducer{info: info, mode: currentArgumentsMode(), secrets: &secrets}
	// The values of the secret arguments are collected in every mode, in a
	// walk of their own: the summary stops at a depth, at a count and at
	// whatever is content, and a password is no less one for standing in
	// the ninth field of a body. The texts recorded with the call are
	// checked against them. Longest first, so that a value that contains
	// another is replaced whole.
	r.collectSecrets(args)
	sort.SliceStable(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	unique := secrets[:0]
	for i, v := range secrets {
		if i == 0 || v != secrets[i-1] {
			unique = append(unique, v)
		}
	}
	secrets = unique

	if r.mode == ArgumentsNames {
		names := make([]string, 0, len(args))
		for name := range args {
			names = append(names, argumentName(name))
		}
		sort.Strings(names)
		// The same limit as for a summary: a call can have any number of
		// arguments.
		size := 2
		for i, name := range names {
			if size += len(name) + 3; size > summaryTotal {
				names = append(names[:i:i], fmt.Sprintf("… %d more", len(names)-i))
				break
			}
		}
		out, _ := marshalPlain(names)
		return string(out), secrets
	}

	out, err := marshalPlain(r.object(args, 0))
	if err != nil {
		return "", secrets
	}
	if r.mode == ArgumentsFull && len(out) > fullTotal {
		// Too much to keep in full. The summary of the same call is the
		// next best thing: it still says who a mail went to and what it
		// was about, where sizes alone would not.
		r.mode = ArgumentsSummary
		if out, err = marshalPlain(r.object(args, 0)); err != nil {
			return "", secrets
		}
	}
	if len(out) > summaryTotal && !r.shortURLs && r.mode != ArgumentsFull {
		// Too large with its URLs at length: with them as short as any
		// other text, the call may still say what it was about.
		r.shortURLs = true
		if out, err = marshalPlain(r.object(args, 0)); err != nil {
			return "", secrets
		}
	}
	limit := summaryTotal
	if r.mode == ArgumentsFull {
		// What was passed is kept up to the limit of this mode, not up to
		// that of a summary.
		limit = fullTotal
	}
	if len(out) > limit {
		// Still too large: many arguments, or wide lists. Keep the names
		// and the sizes — as many as fit — and say that this is what
		// happened.
		names := make([]string, 0, len(args))
		for name := range args {
			names = append(names, name)
		}
		sort.Strings(names)
		flat := make(map[string]any, len(args)+1)
		size := 0
		for i, name := range names {
			var v any = sizeOf(args[name])
			if r.secret(name) {
				v = redact.Mark
			}
			size += len(name) + len(fmt.Sprint(v)) + 8
			if size > limit {
				flat["…"] = fmt.Sprintf("arguments of %d bytes reduced to their sizes, %d more not listed", len(out), len(names)-i)
				break
			}
			flat[argumentName(name)] = v
		}
		if _, cut := flat["…"]; !cut {
			flat["…"] = fmt.Sprintf("arguments of %d bytes reduced to their sizes", len(out))
		}
		out, _ = marshalPlain(flat)
	}
	return string(out), secrets
}

// marshalPlain is json.Marshal without the escaping of <, > and & that makes
// JSON safe inside HTML: the journal is read by people and by jq, and a URL
// in an argument is the commonest thing in it.
func marshalPlain(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

type reducer struct {
	info ToolInfo
	mode string
	// shortURLs keeps a URL only as far as a label is kept: the summary
	// of a call whose long URLs do not fit into it.
	shortURLs bool
	// secrets collects the values of the secret arguments.
	secrets *[]string
}

// secret reports whether an argument of that name is a credential: the tool
// declared it, or its name says so. Names match in any case.
func (r reducer) secret(name string) bool {
	for _, s := range r.info.SecretArguments {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return redact.SecretName(name) || secretArgument.MatchString(words(name))
}

// minSecret is the shortest value that is looked for in an error text. A
// shorter one — "1", "on" — would be found in every other word.
const minSecret = 6

// formBody tells a text that is the fields of a form: it begins with the
// name of a field — which may be percent-encoded, user%5Bpassword%5D — and
// "=". A path does not: "rest/issues?key=…" has a "/" before its "=".
var formBody = regexp.MustCompile(`^[A-Za-z_%][\w.%\[\]-]*=`)

// maxSecretNodes is how many values of the arguments are looked at for
// secrets, and maxSecretDocument how long a text may be to be read as a
// document: a call can pass any amount of either.
const (
	maxSecretNodes    = 20000
	maxSecretDocument = 256 * 1024
)

// collectSecrets remembers the values of the secret arguments, wherever in
// the arguments they stand: under a secret name at any depth, as the value
// of a pair whose name is secret, as the value of a variable, in a header
// whose name says it carries a credential.
func (r reducer) collectSecrets(args map[string]any) {
	nodes := 0
	// item says that v is an item of a list whose name was looked at
	// already: a name is judged once, not once per item.
	var walk func(name string, v any, depth int, item bool)
	walk = func(name string, v any, depth int, item bool) {
		if nodes++; nodes > maxSecretNodes || depth > 64 {
			return
		}
		if !item && r.secret(name) {
			if headersName.MatchString(words(name)) {
				r.rememberHeaders(v)
			} else {
				r.remember(v)
			}
			return
		}
		switch x := v.(type) {
		case map[string]any:
			if environmentName.MatchString(words(name)) {
				// The summary shows no value of a variable. Remembered
				// for the other texts of the call are those that are
				// credentials by their name or by their look: "/srv/app"
				// and "production" are not, and a command that names
				// them should still be readable.
				for variable, item := range x {
					if text, isText := item.(string); r.secret(variable) || isText && redact.TokenLike(text) {
						r.remember(item)
					}
				}
				return
			}
			var valueKey string
			named := false
			for key, item := range x {
				switch strings.ToLower(key) {
				case "value":
					valueKey = key
				case "name", "key":
					if n, ok := item.(string); ok && r.secret(n) {
						named = true
					}
				}
			}
			if named && valueKey != "" {
				r.remember(x[valueKey])
			}
			for key, item := range x {
				walk(key, item, depth+1, false)
			}
		case []any:
			if environmentName.MatchString(words(name)) {
				// Variables as a list: ["TOKEN=…", "DIR=/srv"].
				for _, item := range x {
					if text, ok := item.(string); ok {
						if variable, value, ok := strings.Cut(text, "="); ok && (r.secret(variable) || redact.TokenLike(value)) {
							r.remember(value)
						}
					}
				}
			}
			for _, item := range x {
				walk(name, item, depth+1, true)
			}
		case string:
			// A document passed as a text — a body: JSON, JSON Lines, or
			// the fields of a form.
			doc := strings.TrimSpace(x)
			if len(doc) < 2 || len(x) > maxSecretDocument {
				break
			}
			switch {
			case doc[0] == '{' || doc[0] == '[':
				var parsed any
				if json.Unmarshal([]byte(doc), &parsed) == nil {
					walk(name, parsed, depth+1, true)
					break
				}
				for _, line := range strings.Split(doc, "\n") {
					if line = strings.TrimSpace(line); strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &parsed) == nil {
						walk(name, parsed, depth+1, true)
					}
				}
			case strings.ContainsRune(doc, '=') && !strings.ContainsAny(doc, " \t\r\n"):
				// The fields of a form, or the query of a URL. Of a path
				// with a query only what stands behind the "?" is fields:
				// in "/v1/secrets?env=production" the path is no name.
				// A token may also come back in the fragment of a URL:
				// …/cb#access_token=… .
				forms := []string{doc}
				if !formBody.MatchString(doc) {
					rest, fragment, _ := strings.Cut(doc, "#")
					_, query, _ := strings.Cut(rest, "?")
					forms = []string{query, fragment}
				}
				for _, form := range forms {
					fields, err := url.ParseQuery(form)
					if err != nil || form == "" {
						continue
					}
					for field, values := range fields {
						for _, value := range values {
							walk(field, value, depth+1, false)
						}
					}
				}
			}
		}
	}
	// The arguments that are secret by their own name first: what else
	// the call passes — a list of twenty thousand items — must not use up
	// the walk before it reaches them.
	for name, v := range args {
		if r.secret(name) {
			walk(name, v, 0, false)
		}
	}
	for name, v := range args {
		if !r.secret(name) {
			walk(name, v, 0, false)
		}
	}
}

// maxSecrets is how many values of secret arguments one call remembers.
const maxSecrets = 128

// keep remembers one text as the value of a secret argument: as it is, as
// it reads when an error quotes it with %q or as JSON, and as it is written
// in a URL.
func (r reducer) keep(x string) {
	if r.secrets == nil || len(x) < minSecret || len(*r.secrets) >= maxSecrets || redact.NameOrProgram(x) {
		// (One of the plain words a credential is called by, or the name
		// of a program, is in every other text of a call: "password"
		// under "auth". It is not a value to take out of them.)
		return
	}
	*r.secrets = append(*r.secrets, x)
	forms := []string{strconv.Quote(x)[1:], url.QueryEscape(x), url.PathEscape(x)}
	if j, err := json.Marshal(x); err == nil {
		forms = append(forms, string(j[1:]))
	}
	for _, form := range forms {
		form = strings.TrimSuffix(form, `"`)
		if form != x && len(form) >= minSecret {
			*r.secrets = append(*r.secrets, form)
		}
	}
}

// rememberHeaders is remember for a set of headers. Any header may carry a
// credential, so the summary shows none of them; but "application/json" is
// no secret, and an error that names it should still say so. Remembered are
// the values of the headers whose name says they are a credential, and a
// line that has no name to judge it by.
func (r reducer) rememberHeaders(v any) {
	switch x := v.(type) {
	case map[string]any:
		for name, item := range x {
			if redact.SecretName(name) {
				r.remember(item)
			}
		}
	case string:
		for _, line := range strings.FieldsFunc(x, func(c rune) bool { return c == '\n' || c == '\r' }) {
			name, value, ok := strings.Cut(line, ":")
			switch {
			case !ok:
				r.keep(strings.TrimSpace(line))
			case redact.SecretName(strings.TrimSpace(name)):
				r.keep(strings.TrimSpace(value))
				r.keep(strings.TrimSpace(line))
			}
		}
	default:
		r.remember(v)
	}
}

// remember keeps the texts inside the value of a secret argument: the value
// itself and its lines, since an error tends to quote the line it choked on.
func (r reducer) remember(v any) {
	if r.secrets == nil {
		return
	}
	switch x := v.(type) {
	case string:
		r.keep(x)
		if strings.ContainsAny(x, "\r\n") {
			for _, line := range strings.FieldsFunc(x, func(c rune) bool { return c == '\n' || c == '\r' }) {
				r.keep(strings.TrimSpace(line))
			}
		}
	case float64:
		r.keep(strconv.FormatFloat(x, 'f', -1, 64))
	case json.Number:
		r.keep(x.String())
	case map[string]any:
		for _, item := range x {
			r.remember(item)
		}
	case []any:
		for _, item := range x {
			r.remember(item)
		}
	}
}

// words writes a name the way the classes below are spelled: lower case,
// with an underscore where a lower-case letter meets an upper-case one, so
// that "emailBody" and "htmlContent" are read as "email_body" and
// "html_content".
func words(name string) string {
	var b strings.Builder
	var prev rune
	for _, c := range name {
		if unicode.IsUpper(c) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(c))
		prev = c
	}
	return b.String()
}

func (r reducer) object(m map[string]any, depth int) any {
	if depth >= summaryDepth && r.mode != ArgumentsFull {
		return sizeOf(m)
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]any, len(m))
	for i, name := range names {
		// The arguments themselves are all named; it is what is nested in
		// them that is cut to a few entries.
		if r.mode != ArgumentsFull && depth > 0 && i >= summaryItems {
			out["…"] = fmt.Sprintf("%d more", len(names)-i)
			break
		}
		out[argumentName(name)] = r.value(name, m[name], depth)
	}
	// A pair of name and value — {"name": "DB_PASSWORD", "value": "…"} — is
	// a named value like any other, written differently.
	// Written in any case, like the names themselves.
	var valueKey string
	var named bool
	for key, v := range m {
		switch strings.ToLower(key) {
		case "value":
			valueKey = key
		case "name", "key":
			if n, ok := v.(string); ok && r.secret(n) {
				named = true
			}
		}
	}
	if named && valueKey != "" {
		if _, kept := out[argumentName(valueKey)]; kept {
			out[argumentName(valueKey)] = redact.Mark
		}
	}
	return out
}

// value reduces one argument. name is the name it was passed under, or the
// name of the list it sits in.
func (r reducer) value(name string, v any, depth int) any {
	if r.secret(name) {
		// A secret name on a list or an object covers everything in it.
		return redact.Mark
	}
	switch x := v.(type) {
	case string:
		return r.text(name, x)
	case map[string]any:
		if environmentName.MatchString(words(name)) {
			return r.environment(x)
		}
		if r.mode != ArgumentsFull && contentName.MatchString(words(name)) {
			return sizeOf(x)
		}
		return r.object(x, depth+1)
	case []any:
		if commandName.MatchString(words(name)) {
			// A command given as a list is one command line. A password
			// is recognizable next to its flag, not as an item by itself.
			if line, ok := r.commandLine(x); ok {
				return line
			}
		}
		if r.mode != ArgumentsFull && (depth >= summaryDepth || contentName.MatchString(words(name))) {
			return sizeOf(x)
		}
		out := make([]any, 0, min(len(x), summaryItems+1))
		for i, item := range x {
			if r.mode != ArgumentsFull && i >= summaryItems {
				out = append(out, fmt.Sprintf("… %d more", len(x)-i))
				break
			}
			out = append(out, r.value(name, item, depth+1))
		}
		return out
	default:
		// Numbers, booleans and null say what they are.
		return x
	}
}

// environment reduces a set of variables to their names.
func (r reducer) environment(m map[string]any) any {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]any, len(m))
	for i, name := range names {
		if r.mode != ArgumentsFull && i >= 4*summaryItems {
			out["…"] = fmt.Sprintf("%d more", len(names)-i)
			break
		}
		out[argumentName(name)] = redact.Mark
	}
	return out
}

// commandLine joins a list of strings into the command line it stands for.
func (r reducer) commandLine(items []any) (string, bool) {
	args := make([]string, len(items))
	for i, item := range items {
		switch x := item.(type) {
		case string:
			args[i] = x
		case float64:
			// A port given as a number does not make it something other
			// than a command line.
			args[i] = strconv.FormatFloat(x, 'f', -1, 64)
		case bool, json.Number, int, int64:
			args[i] = fmt.Sprint(x)
		default:
			return "", false
		}
	}
	return r.scrubbed("", func(string) string {
		if r.secrets != nil {
			for i := range args {
				args[i] = maskSecrets(args[i], *r.secrets)
			}
		}
		return redact.CommandLine(args)
	}), true
}

// scrubbed runs a text the summary keeps through the patterns, with the
// values of the secret arguments of the same call taken out of it first: a
// password passed under its own name and again inside a command is the same
// password. They are taken out as a word that stands for them while the
// patterns run — so that a pattern which takes the first half of a value
// does not leave the second, and one that reads the text as a URL or a
// command line still can — and marked afterwards.
func (r reducer) scrubbed(text string, patterns func(string) string) string {
	if r.secrets == nil || len(*r.secrets) == 0 {
		return patterns(text)
	}
	return unmaskSecrets(patterns(maskSecrets(text, *r.secrets)), *r.secrets)
}

// text reduces a string argument.
func (r reducer) text(name, s string) any {
	w := words(name)
	isURL := urlName.MatchString(w)
	if r.mode == ArgumentsFull {
		if len(s) > fullTotal {
			// It cannot be kept whole, and is not searched for the sake
			// of a size.
			return sizeOf(s)
		}
		return r.scrubbed(s, func(t string) string {
			if isURL {
				t = redact.URLArgument(t)
			}
			return redact.Scrub(t)
		})
	}
	switch {
	case sqlName.MatchString(w):
		// The tool of a database connection takes statements under this
		// name and nothing else. Elsewhere a "query" is a statement if it
		// begins like one. A statement is read as it was written — a
		// value taken out of it could take a quote with it — and the
		// known values go from what is left.
		if dialect, isSQL := sqlDialect(r.info.Type); isSQL || sqlStatement.MatchString(s) {
			statement := redact.SQL(dialect, s)
			if r.secrets != nil {
				statement = withoutSecrets(statement, *r.secrets)
			}
			return statement
		}
	case commandName.MatchString(w):
		return r.scrubbed(s, redact.Command)
	}
	if contentName.MatchString(w) || !isURL && !label(s) || len(s) > maxURLArgument {
		// Recorded as its size: its own, and without a search through it.
		return sizeOf(s)
	}
	kept := r.scrubbed(s, func(t string) string {
		if isURL {
			// A URL says what the call was about however long its path
			// is. Longer than a label it is kept only in the shape the
			// rules clean whole — see plainURL — and as far as the URL
			// of a request is kept.
			t = redact.URLArgument(t)
			long := !r.shortURLs && plain(t, summaryURL) && plainURL.MatchString(t)
			if !long && !label(t) {
				return ""
			}
		} else if !label(t) {
			return ""
		}
		return redact.Scrub(t)
	})
	if kept == "" && s != "" {
		return sizeOf(s)
	}
	return kept
}

// maxURLArgument is how long a text under a URL name may be to be read as
// one.
const maxURLArgument = 16 * 1024

// label reports whether a text is short enough and plain enough to be a
// name, an ID, a subject — something that says what the call was about —
// rather than something that was written.
func label(s string) bool { return plain(s, summaryString) }

// summaryURL is the longest URL or path the summary keeps: the length a
// URL of an operation is kept to.
const summaryURL = 1024

// plainURL is the shape of a URL or a path that the rules clean whole, as
// redact.URLArgument leaves it: http or https or no scheme, a host, a path
// of segments made of letters, digits and "._~%@+-", a query whose values
// are replaced, a plain fragment. What a text under a URL name holds
// besides — a second URL inside the path, a data URL, parameters behind a
// semicolon, a query without its "?", a sentence — is not of this shape,
// and longer than a label it is recorded as its size.
var plainURL = regexp.MustCompile(`^(?:https?://[A-Za-z0-9.-]+(?::[0-9]+)?)?(?:/?[A-Za-z0-9._~%@+-]+)*/?` +
	`(?:\?[A-Za-z0-9._~%\[\]-]+(?:=REDACTED)?(?:&[A-Za-z0-9._~%\[\]-]+(?:=REDACTED)?)*)?(?:#[A-Za-z0-9._~%/+-]*)?$`)

// plain reports whether a text of at most max bytes holds nothing but
// printable characters.
func plain(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if redact.Unprintable(r) {
			return false
		}
	}
	return true
}

// sizeOf describes a value by its size alone.
func sizeOf(v any) string {
	switch x := v.(type) {
	case string:
		return fmt.Sprintf("(%d characters)", utf8.RuneCountInString(x))
	case map[string]any:
		return fmt.Sprintf("(%d fields)", len(x))
	case []any:
		return fmt.Sprintf("(%d items)", len(x))
	case nil:
		return "null"
	default:
		return fmt.Sprint(x)
	}
}

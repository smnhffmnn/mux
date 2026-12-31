// Package redact removes what a record must not hold from text that reaches
// one from outside mux's own code: an argument, an error a remote system sent
// back, a command line, a statement, a URL.
//
// A record holds what was done, not what was said. The functions here are
// what stands between the two. They work on text they do not understand —
// any shell, any SQL dialect, any service's way of passing a credential — so
// they are a net, not a proof: they catch the forms listed in this file and
// its tests, and a form nobody thought of passes. Where mux knows better than
// to guess (an argument a tool declares secret, a body, a result) it does not
// rely on them.
package redact

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Mark replaces a value that was removed.
const Mark = "[redacted]"

// urlMark replaces a value inside a URL, where brackets would be escaped.
const urlMark = "REDACTED"

// Limits of recorded text.
const (
	maxURL     = 1024
	maxCommand = 4 * 1024
	maxSQL     = 2 * 1024
)

// Cut shortens s to at most max bytes without splitting a character, and
// marks the cut.
func Cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// Unprintable reports whether a character has no place in a record that
// people read: control characters (a terminal acts on them), and the
// characters that reorder or hide text, with which a value can be made to
// display as something it is not.
func Unprintable(r rune) bool {
	// Letters, marks, numbers, punctuation, symbols and the spaces print.
	// What does not: control characters, the format characters — among
	// them the bidirectional controls, the zero-width ones, the soft
	// hyphen, the tag characters —, line and paragraph separators, private
	// use and unassigned code points.
	if !unicode.IsPrint(r) && !unicode.Is(unicode.Zs, r) {
		return true
	}
	// Letters and symbols that are drawn as nothing: the Hangul fillers and
	// the empty braille pattern. A text can hide in them as it can in the
	// tag characters.
	switch r {
	case 0x115f, 0x1160, 0x3164, 0xffa0, 0x2800:
		return true
	}
	return false
}

// flatten replaces every unprintable character by a space.
func flatten(s string) string {
	return strings.Map(func(r rune) rune {
		if Unprintable(r) {
			return ' '
		}
		return r
	}, s)
}

// Text prepares a text for a record: an error message, a note. Such text is
// written by whoever failed — a remote service, a library that quotes the
// full request URL — so it is treated as content: credentials are replaced,
// URLs lose their query values, control characters are flattened, and the
// result is cut to max bytes (0: not cut).
func Text(s string, max int) string {
	s = strings.TrimSpace(flatten(Scrub(s)))
	if max > 0 {
		s = Cut(s, max)
	}
	return s
}

// FirstLine returns s up to its first line break, without surrounding space.
// The first line of an error says what went wrong; tools put what the far
// side sent — the output of a command, the body of an answer — below it,
// and that is a result, which a record does not hold.
func FirstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// Command renders a command line for a record.
func Command(line string) string {
	return Cut(flatten(Scrub(line)), maxCommand)
}

// maxScrub is how much of a text is looked at. What is recorded of any text
// is a small part of this; a text of megabytes — a command with a file in
// it — is not searched to its end for the sake of the kilobytes that stay.
const maxScrub = 64 * 1024

// Headline is what a record keeps of an error text: its first line, up to
// where a payload begins. Tools put what the far side sent after what went
// wrong — below it, or behind a colon on the same line: "API error (HTTP
// 400): {…}". The JSON or HTML that follows is a body, and a body is not
// recorded.
func Headline(s string) string {
	s = FirstLine(s)
	if loc := payloadStart.FindStringSubmatchIndex(s); loc != nil {
		s = strings.TrimRight(strings.TrimSpace(s[:loc[2]]), ":—-")
		s = strings.TrimSpace(s)
	}
	return s
}

// payloadStart is where a JSON document or markup begins: at the start of
// the text or behind a blank, a colon or a dash. An object begins with "{";
// a list counts when it holds an object, a text or a list — "[::1]:993" and
// "[a b]" are no payload —, and markup when it begins like a document.
var payloadStart = regexp.MustCompile(`(?i)(?:^|[\s:—-])\s*(\{|\[\s*[{"\[]|<(?:!|\?xml|html|head|body|title|h[1-6]\b|center|pre\b|error|soap|response))`)

// CommandLine renders a command given as a list of arguments. The list is
// joined into the line a shell would have been given before it is looked at:
// a password is recognizable next to the flag or the program it belongs to,
// not on its own.
func CommandLine(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return Command(strings.Join(quoted, " "))
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SecretName reports whether a name — of an argument, a header, a variable,
// a flag — says that its value is a credential. It looks at the words the
// name is made of, so "db_password", "X-Api-Key", "clientSecret" and
// "STRIPE_KEY" are recognized and "passed", "author" and "keyboard" are not.
// It errs on the side of yes: a "token_count" lost to it costs a number, a
// "token" missed by it costs a credential.
func SecretName(name string) bool {
	words := nameWords(name)
	joined := strings.Join(words, "_")
	if plainName[joined] {
		return false
	}
	if strings.Contains(strings.Join(words, ""), "connectionstring") {
		return true
	}
	for i, w := range words {
		// "apiKey1", "pass2": a number at the end numbers the name.
		w = strings.TrimRight(w, "0123456789")
		for _, part := range secretParts {
			if strings.Contains(w, part) {
				return true
			}
		}
		switch w {
		case "pwd", "pass", "pw", "passin", "passout", "creds", "bearer", "jwt", "psk", "otp", "dbpass", "userpass", "storepass", "keypass":
			return true
		case "dsn":
			// "dsn", "db_dsn" — not "dsn_name".
			if i == len(words)-1 {
				return true
			}
		case "auth":
			// "auth", "x-auth", "proxy_auth", "auth_header" — not
			// "auth_type", "auth_url" or "auth_header_name".
			if i == len(words)-1 || i == len(words)-2 && words[i+1] == "header" {
				return true
			}
		case "key":
			// "api_key", "private_key", "STRIPE_KEY" — not a key that is a
			// name of something: "issue_key", "primary_key", or "key" alone.
			if i > 0 && !plainKey[words[i-1]] {
				return true
			}
		case "keys":
			// Several of them: only where the word before says of what.
			// "max_keys", "missing_keys", "authorized_keys" are counts and
			// names.
			if i > 0 && secretKeys[words[i-1]] {
				return true
			}
		}
	}
	return false
}

// secretParts are recognized inside a word as well, so that names written
// without a separator — PGPASSWORD, apikey, authtoken — are caught.
var secretParts = []string{
	"password", "passwd", "passphrase", "passcode", "secret", "token", "apikey",
	"privatekey", "sshkey", "accesskey", "encryptionkey",
	"credential", "authorization", "cookie", "signature",
}

// plainName lists names that hold one of the words above and are no
// credential: settings of a connection that say how it authenticates — a
// change to them belongs in the record —, the cursor of a paged list, a
// limit counted in tokens.
var plainName = map[string]bool{
	"host_key": true, "verify_jwt": true, "token_header": true, "token_scheme": true,
	"token_type": true, "token_url": true, "token_endpoint": true,
	"page_token": true, "next_page_token": true,
	"max_tokens": true, "max_output_tokens": true, "max_completion_tokens": true,
}

// secretKeys lists what keys are keys of when they are credentials.
var secretKeys = map[string]bool{
	"api": true, "private": true, "access": true, "secret": true, "ssh": true,
	"signing": true, "encryption": true, "auth": true, "license": true,
}

// plainKey lists what a key is a key of when it is not a credential.
var plainKey = map[string]bool{
	"public": true, "primary": true, "foreign": true, "sort": true, "partition": true,
	"cache": true, "idempotency": true, "issue": true, "project": true, "object": true,
	"row": true, "routing": true, "group": true, "dedup": true, "storage": true,
	"s3": true, "file": true, "map": true, "json": true, "hot": true, "unique": true,
}

// nameWords splits a name into its words, in lower case: at every character
// that is not a letter or a digit, and where a lower-case letter is followed
// by an upper-case one.
func nameWords(name string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	var prev rune
	for _, r := range name {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && unicode.IsLower(prev):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return words
}

// sqlLiteral is a text in quotes as it stands in a statement on a command
// line: in single quotes with ” for a quote inside, in double quotes, and
// in the quotes one level down — \"…\" and the placeholder for '\”.
const (
	// sqlString is a text in single quotes: with backslash escapes as
	// MariaDB reads them, and — where that finds no end, a password that
	// ends in a backslash — without, as the standard has it.
	sqlString  = `(?:E|N)?'(?:[^'\\\n]|\\.|'')*'|'(?:[^'\n]|'')*'|\$\$[^$\n]*\$\$`
	sqlLiteral = sqlString + `|"[^"\n]*"|\\"[^"\n]*\\"|\x01[^\x01\n]*\x01`
)

var (
	// pemBlock: a private key.
	pemBlock = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`)

	// writtenEnd is where a URL in a quoted text ends: at the backslash of
	// an escaped quote or of a line break that is written out.
	writtenEnd = regexp.MustCompile(`\\+(["'nrt]|$)`)
	// urlInText finds URLs of any scheme in running text.
	urlInText = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>\x60]+`)

	// scheme: an authorization scheme followed by its credential. Whether
	// what follows is a credential or the next word of a sentence ("basic
	// authentication failed") is decided by credentialLike.
	scheme = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)([A-Za-z0-9._~+/=-]{8,})`)

	// queryInText: a query string that stands without a URL around it, as
	// in "curl example.com/x?key=…&sig=…".
	queryInText = regexp.MustCompile(`\?([A-Za-z_][\w.%-]*=[^\s"'&#]*(?:&[\w.%-]+=[^\s"'&#]*)*)`)

	// bare matches credentials that are recognizable without a name next
	// to them. Each alternative is anchored on something that only a
	// credential looks like, because a scrubber that eats ordinary words
	// teaches its readers to distrust the record.
	bare = regexp.MustCompile(strings.Join([]string{
		// JSON Web Token
		`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}`,
		// Tokens recognizable by their prefix
		`\b(sk|pk|rk)-[A-Za-z0-9_-]{16,}`,
		`\b(sk|pk|rk)_(live|test)_[A-Za-z0-9]{16,}`,
		`\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`,
		`\bgithub_pat_[A-Za-z0-9_]{20,}`,
		`\bglpat-[A-Za-z0-9_-]{16,}`,
		`\bxox[abposr]-[A-Za-z0-9-]{10,}`,
		`\bxapp-[A-Za-z0-9-]{10,}`,
		`\b(AKIA|ASIA)[0-9A-Z]{16}\b`,
		`\bAIza[0-9A-Za-z_-]{30,}`,
		`\b(sbp|whsec|npm|hf|re|gsk|shpat)_[A-Za-z0-9+/=]{20,}`,
		`\b(sb_secret|dop_v1)_[A-Za-z0-9_-]{16,}`,
		`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}`,
		`\btskey-[A-Za-z0-9-]{16,}`,
		`\bya29\.[A-Za-z0-9._-]{20,}`,
		// Telegram bot token
		`\b\d{8,10}:[A-Za-z0-9_-]{35}\b`,
	}, "|"))

	// sqlPassword: the password in the SQL that creates or changes a user,
	// as it is passed to a client on its command line: IDENTIFIED BY '…',
	// PASSWORD '…' — behind WITH, LOGIN, ENCRYPTED or a user —, PASSWORD('…'),
	// SET PASSWORD … = '…'. A literal in quotes only: "identified by the
	// token" is a sentence.
	sqlPassword = regexp.MustCompile(`(?i)((?:\b|\\[nrt])identified\s+(?:with\s+\S+\s+)?(?:by|as)\s+(?:password\s+)?|\bpassword\s*\(\s*|\bset\s+password\b[^=\n]{0,80}=\s*)(` + sqlLiteral + `)|(\b(?:(?:create(?:\s+or\s+replace)?|alter)\s+(?:user|role)\b(?:[^;&|]|[&|][^&|\s]){0,300}?(?:\s|\\[nrt])|with\s+|login\s+|encrypted\s+)password\s+)(` + sqlString + `|\x01[^\x01\n]*\x01)`)

	// chpasswd: "user:password" piped into chpasswd.
	chpasswd = regexp.MustCompile(`([\w.-]+:)([^\s|:]+)(\s*\|\s*(?:sudo\s+)?chpasswd\b)`)
)

// shellQuoteEscape is how a single quote is written inside a single-quoted
// shell word. Scrub hides it while it works, so that a value quoted this way
// — the form mux itself builds for a command given as a list — reads as one
// run.
const shellQuoteEscape = `'\''`

// A control character of its own, and not the zero byte: "no quote" is 0
// wherever quotes are compared.
const quotePlaceholder = "\x01"

// Scrub replaces what looks like a credential inside a text.
func Scrub(s string) string {
	if s == "" {
		return s
	}
	if len(s) > maxScrub {
		s = Cut(s, maxScrub)
	}
	s = strings.ReplaceAll(s, quotePlaceholder, " ")
	s = strings.ReplaceAll(s, shellQuoteEscape, quotePlaceholder)

	s = pemBlock.ReplaceAllString(s, Mark)

	s = urlInText.ReplaceAllStringFunc(s, func(raw string) string {
		// Trailing punctuation belongs to the sentence, not the URL.
		tail := ""
		// So does what a quoted text writes out behind it: the escaped
		// quote that closes the URL (\"https://h/x\"), the line break
		// (\n). Taken into the URL, the backslash became %5C and the rest
		// of the command was read as part of an address.
		if k := writtenEnd.FindStringIndex(raw); k != nil {
			raw, tail = raw[:k[0]], raw[k[0]:]
		}
		for len(raw) > 0 && strings.ContainsRune(".,;:)]}"+quotePlaceholder, rune(raw[len(raw)-1])) {
			tail = raw[len(raw)-1:] + tail
			raw = raw[:len(raw)-1]
		}
		return RawURL(raw) + tail
	})

	s = scrubNamed(s)
	s = scrubPrograms(s)
	s = sqlPassword.ReplaceAllStringFunc(s, func(m string) string {
		p := sqlPassword.FindStringSubmatch(m)
		// The word PASSWORD is taken for the clause only in a statement
		// that creates or alters a user or a role, or directly behind
		// WITH, LOGIN or ENCRYPTED, and in front of a string in single
		// quotes: grep password 'config/' is no statement.
		// The statement ends at ";" and at what joins two commands of a
		// shell (&&, ||, a pipe); the name "r&d" does not end it.
		lead, literal := p[1], p[2]
		if lead == "" {
			lead, literal = p[3], p[4]
		}
		if done(literal) {
			return m
		}
		return lead + Mark
	})
	s = chpasswd.ReplaceAllStringFunc(s, func(m string) string {
		p := chpasswd.FindStringSubmatch(m)
		if done(p[2]) {
			return m
		}
		return p[1] + Mark + p[3]
	})

	s = queryInText.ReplaceAllStringFunc(s, func(m string) string {
		return "?" + Query(m[1:])
	})

	s = scheme.ReplaceAllStringFunc(s, func(m string) string {
		p := scheme.FindStringSubmatch(m)
		if !credentialLike(p[3]) {
			return m
		}
		return p[1] + p[2] + Mark
	})
	s = bare.ReplaceAllStringFunc(s, func(m string) string {
		// "sk-" and its like open a key and a good many hyphenated words.
		// A key has a digit in it.
		if len(m) > 3 && m[2] == '-' && !strings.ContainsAny(m, "0123456789") {
			return m
		}
		return Mark
	})

	return strings.ReplaceAll(s, quotePlaceholder, shellQuoteEscape)
}

// credentialLike tells the credential after "Bearer" or "Basic" from a word:
// it has a digit, a capital inside, a character of base64 — or is longer
// than words are.
func credentialLike(v string) bool {
	if len(v) >= 20 || strings.ContainsAny(v, "0123456789+/=") {
		return true
	}
	return strings.IndexFunc(v[1:], unicode.IsUpper) >= 0
}

// URL renders a URL for a record: without user and password, without
// fragment, with the value of every query parameter replaced, and with path
// segments that look like tokens replaced. Parameter names stay — they say
// what was asked for — while values may be search terms, signatures or keys.
func URL(u *url.URL) string {
	if u == nil {
		return ""
	}
	c := *u
	c.User = nil
	c.Fragment, c.RawFragment = "", ""
	if c.Opaque != "" {
		// "scheme:rest": nothing says what the rest holds.
		c.Opaque = urlMark
	}
	if c.RawQuery != "" {
		c.RawQuery = Query(c.RawQuery)
	}
	if path := c.EscapedPath(); path != "" {
		redactedPath := Path(path)
		c.Path, c.RawPath, c.Opaque = "", "", ""
		if p, err := url.PathUnescape(redactedPath); err == nil {
			c.Path = p
			c.RawPath = redactedPath
		} else {
			c.Path = redactedPath
		}
	}
	return Cut(c.String(), maxURL)
}

// RawURL is URL for a URL given as text. A text that does not parse as a URL
// is reduced to nothing rather than recorded unseen.
func RawURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return Mark
	}
	return URL(u)
}

// URLArgument treats a text that holds a URL, or a path with a query string,
// like the URL of a request.
func URLArgument(s string) string {
	if hasScheme.MatchString(s) {
		return RawURL(s)
	}
	// Without a scheme: "//user:password@host/x", "user:password@host/x".
	// What stands in front of the last "@" of the first segment goes.
	lead := len(s) - len(strings.TrimLeft(s, "/"))
	if lead == 0 || lead == 2 {
		host := s[lead:]
		if k := strings.IndexByte(host, '/'); k >= 0 {
			host = host[:k]
		}
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			s = s[:lead] + s[lead+at+1:]
		}
	}
	// A fragment stays when it is a place in a document or a part of a
	// file name; one that carries values or looks like a token does not.
	s, fragment, hasFragment := strings.Cut(s, "#")
	path, query, hasQuery := strings.Cut(s, "?")
	out := Path(path)
	if hasQuery {
		out += "?" + Query(query)
	}
	if hasFragment {
		switch {
		case strings.Contains(fragment, "="):
			out += "#" + Query(fragment)
		case tokenLike(fragment):
			out += "#" + urlMark
		default:
			out += "#" + fragment
		}
	}
	return out
}

// hasScheme tells a URL from a path.
var hasScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// Path replaces the segments of a path that look like tokens: a webhook URL
// or a bot API carries its credential there.
func Path(path string) string {
	segments := strings.Split(path, "/")
	for i, seg := range segments {
		if tokenLike(seg) {
			segments[i] = urlMark
		}
	}
	return strings.Join(segments, "/")
}

// plainFlag is a query parameter without a value that is a word: "?debug",
// "?pretty". Anything else standing alone in a query may be the secret.
var plainFlag = regexp.MustCompile(`^[A-Za-z][A-Za-z_.-]{0,23}$`)

// Query replaces the values of a query string and keeps its names.
func Query(raw string) string {
	var b strings.Builder
	for i, part := range strings.Split(raw, "&") {
		if i > 0 {
			b.WriteByte('&')
		}
		name, _, hasValue := strings.Cut(part, "=")
		switch {
		case hasValue:
			b.WriteString(name)
			b.WriteString("=" + urlMark)
		case part == "" || plainFlag.MatchString(part):
			b.WriteString(part)
		default:
			b.WriteString(urlMark)
		}
	}
	return b.String()
}

// NameOrProgram reports whether a text is one of the plain words a
// credential is called by (password, token, api_key) or the name of a
// program that takes one (docker), and nothing else. Passed as the value of
// a secret argument — the kind of authentication, the program to run — such
// a word is not something to take out of the other texts of a call: it
// stands in every other one of them.
func NameOrProgram(s string) bool {
	return len(s) <= 48 && (plainSecretWord.MatchString(s) || wholeProgram.MatchString(s))
}

var (
	plainSecretWord = regexp.MustCompile(`^(password|passwd|secret|token|apikey|api[_-]key|apiKey|access[_-]token|accessToken|client[_-]secret|clientSecret|private[_-]key|credentials?|bearer|basic)$`)
	wholeProgram    = regexp.MustCompile(`^(mysql|mariadb|mysqldump|mycli|sshpass|redis-cli|curl|docker|podman|nerdctl|psql|ssh|kubectl)$`)
)

// TokenLike reports whether a text looks like a credential rather than a
// name, a path or a word: long, letters and digits mixed.
func TokenLike(s string) bool { return tokenLike(s) }

var uuidLike = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// tokenLike reports whether a path segment looks like a credential rather
// than a name or an ID: long, mixing letters and digits, and without the
// separators a name would have — or very long with them. A UUID is an ID and
// stays.
func tokenLike(seg string) bool {
	if len(seg) < 20 || uuidLike.MatchString(seg) {
		return false
	}
	var letters, digits, separators int
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			letters++
		case strings.ContainsRune("_-+=.:~%", r):
			separators++
		default:
			return false
		}
	}
	if letters < 2 || digits < 2 {
		return false
	}
	return separators == 0 || len(seg) >= 32
}

// Quoted replaces what stands in quotes, from the first quote of a text to
// its last. For the error texts of databases, which quote the values of the
// statement that failed — "Duplicate entry 'jane@example.com' for key …" —
// without escaping a quote inside the value, so that where one quoted text
// ends and the next begins cannot be told. The names they quote go with the
// values; the statement of the operation still shows them. A text with one
// quote loses everything behind it. An apostrophe between two letters —
// "Can't connect", "doesn't exist" — is not a quote.
func Quoted(s string) string {
	first, last := -1, -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '`':
		case '\'':
			if i > 0 && i+1 < len(s) && isLetter(s[i-1]) && isLetter(s[i+1]) {
				continue
			}
		default:
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
	}
	switch {
	case first < 0:
		return s
	case last == first:
		return s[:first+1] + "?"
	}
	return s[:first+1] + "?" + s[last:]
}

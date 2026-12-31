package redact

import (
	"regexp"
	"sort"
	"strings"
)

// This file holds the two walks that find a credential by what stands next
// to it: a name that says so (scrubNamed) and a program that takes its
// password in a flag only it gives away (scrubPrograms). Both read the text
// once, from left to right, and look at a value only behind a name or a flag
// that calls for it — so a long text costs its length, whatever is in it.
//
// Neither knows what it is reading. The same characters are a command line,
// a line of JSON, a sentence of an error message or all three inside each
// other, and a quote opens a value in one and closes a string in the next.
// The rules below are the ones that hold for the forms in redact_test.go,
// and that file is the list to add to when a form gets through.

func isBlank(c byte) bool   { return c == ' ' || c == '\t' }
func isLineEnd(c byte) bool { return c == '\n' || c == '\r' }
func isLetter(c byte) bool  { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// isNameChar reports whether c can stand inside a name: db_password,
// X-Api-Key, spring.datasource.password.
func isNameChar(c byte) bool {
	return isLetter(c) || isDigit(c) || c == '_' || c == '.' || c == '-'
}

// --- words ---

// A value, and an argument of a command, is a word as a shell reads it:
// quoted and unquoted pieces that follow each other without a blank —
// 'a b', "a\"b", abc, -p'x'"y".
//
// What a quote means depends on where the word stands. Inside a quoted text
// — the argument of sh -c, the string of a JSON document — the quote of
// that text ends it, and with it the word; the other kind, and an escaped
// one, open a piece one level down. Outside, either kind opens a piece.
// outer says which it is: the quote the word stands in, or 0.

type wordMode int

const (
	// valueWord: the value behind a name. It ends at a blank and at what
	// separates pairs: & ; and a comma that another pair follows.
	valueWord wordMode = iota
	// shellWord: a word of a command line. It ends at a blank and at what
	// separates commands: | & ;
	shellWord
)

// spanLimit is how far a quote or a bracket that opens a value is followed
// across lines for the one that closes it.
const spanLimit = 4 * 1024

// word reads the word that begins at i and returns where it ends, and its
// text without the quotes. It does not read past limit.
//
// A quote that opens the word and has no partner takes the rest of its
// line: a value that was cut off is still a value. In the middle of a word
// such a quote is a character when the word goes on behind it, and the end
// of the word when it does not.
func word(s string, i, limit int, mode wordMode, outer byte) (end int, text string) {
	var b strings.Builder
	start := i
	// afterPiece: the last thing read was a quoted piece or a mark.
	afterPiece := false
	// depth counts the brackets a bare run has opened.
	depth := 0
	for i < limit {
		c := s[i]
		switch {
		case isBlank(c) || isLineEnd(c) || c == ';':
			return i, b.String()
		case c == '&' && !(i > start && (s[i-1] == '>' || s[i-1] == '<')):
			// Not the "&" of a redirection: 2>&1.
			return i, b.String()
		case c == '|' && (mode == shellWord || afterPiece):
			return i, b.String()
		case c == ',' && (mode == valueWord && commaEnds(s, i, limit) || afterPiece && listSeparator(s, i, limit)):
			return i, b.String()
		case c == '}' || c == ']' || c == ')':
			// What closes the structure the word stands in: behind a
			// quoted piece always — {"password": "x"} keeps its brace —,
			// behind a bare run when the run did not open it and nothing
			// of the word follows.
			if afterPiece || depth == 0 && onlyClosers(s, i, limit) {
				return i, b.String()
			}
			if depth > 0 {
				depth--
			}
		case c == '{' || c == '[' || c == '(':
			if !(c == '[' && strings.HasPrefix(s[i:limit], Mark)) {
				depth++
			}
		}
		switch {
		case c == '[' && strings.HasPrefix(s[i:limit], Mark):
			// What was replaced before stands for a quoted piece, so that
			// replacing twice is replacing once.
			b.WriteString(Mark)
			i, afterPiece = i+len(Mark), true
			continue
		case c == '$' && i+1 < limit && s[i+1] == '(':
			// A command whose output is the value: $(cat file).
			if k := closingParen(s, i+1, limit); k >= 0 {
				b.WriteString(s[i : k+1])
				i, afterPiece = k+1, true
				continue
			}
		case c == '`':
			// At the start of a word, a command whose output is the value.
			// Behind one, the end of what the word stands in.
			if i > start {
				return i, b.String()
			}
			if k := partner(s, i+1, limit, '`', 0); k >= 0 {
				b.WriteString(s[i : k+1])
				i, afterPiece = k+1, true
				continue
			}
		case outer != 0 && writtenBreak(s, i, limit) > 0:
			// The line goes on, written out, directly behind the word:
			// "docker login\\\n -u …".
			return i, b.String()
		case c == '\\' && i+1 < limit:
			next := s[i+1]
			switch {
			case next == '"' || next == '\'':
				// An escaped quote is a quote one level down: \"a b\".
				k := escapedPartner(s, i+2, limit, next)
				if k < 0 {
					return i, b.String()
				}
				b.WriteString(s[i+2 : k])
				i, afterPiece = k+2, true
				continue
			case next == '\n':
				// A line that goes on.
				i += 2
				continue
			case next == '\r' && i+2 < limit && s[i+2] == '\n':
				i += 3
				continue
			case outer == '"' && mode == valueWord && (next == 'n' || next == 'r' || next == 't'):
				// A line break written out in a string: the value ends
				// with its line. (The word of a command does not: C:\repo
				// is a path.)
				return i, b.String()
			}
			b.WriteByte(next)
			i, afterPiece = i+2, false
			continue
		case c == '"' || c == '\'' || c == quotePlaceholder[0]:
			if c == outer {
				// The quote the word stands in — unless it stands where a
				// value begins and plainly opens one: the quotes before it
				// were not what they seemed.
				if !(i == start || flagPrefix(b.String())) || !opensValue(s, i, limit) {
					return i, b.String()
				}
				outer = 0
			}
			if c == '\'' && apostrophe(s, i) {
				break
			}
			k := partner(s, i+1, limit, c, outer)
			if outer == 0 && (k < 0 && i == start || c == '"' && strings.Contains(s[i+1:max(k, i+1)], "$(")) {
				// A text in quotes may run over lines, and what stands in
				// $( … ) inside double quotes has quotes of its own.
				// (Where the brackets do not add up — "costs $(5" — the
				// text ends at its next quote, as it did.)
				if far := closingQuote(s, i+1, min(limit, i+spanLimit), c); far >= 0 || k < 0 {
					k = far
				}
			}
			if k < 0 && i == start && outer != 0 && i+1 < limit && s[i+1] == outer {
				// The quote of a shell spliced into a document:
				// '{"token":"'value'"}'. The value stands between the two
				// outer quotes, and the inner one closes behind them.
				if j := partner(s, i+2, limit, outer, 0); j >= 0 && j+1 < limit && s[j+1] == c {
					return j + 2, s[i+2 : j]
				}
			}
			if k < 0 {
				if i > start {
					if i+1 < limit && (isLetter(s[i+1]) || isDigit(s[i+1])) {
						// Nothing closes it and the word goes on behind
						// it: a character of the value.
						break
					}
					return i, b.String()
				}
				end := min(lineEnd(s, i), limit)
				if outer != 0 {
					if q := partner(s, i+1, end, outer, 0); q >= 0 {
						end = q
					}
				}
				return end, s[i+1 : end]
			}
			b.WriteString(s[i+1 : k])
			i, afterPiece = k+1, true
			continue
		}
		b.WriteByte(c)
		i, afterPiece = i+1, false
	}
	return i, b.String()
}

// flagPrefix reports whether the text of a word so far is a flag that its
// value is attached to: -p, --token=.
func flagPrefix(text string) bool {
	if len(text) == 2 && text[0] == '-' && isLetter(text[1]) {
		return true
	}
	return len(text) > 2 && text[0] == '-' && (text[len(text)-1] == '=' || text[len(text)-1] == ':')
}

// opensValue reports whether the quote at i, where a value should begin,
// opens one: it has a partner on its line, and what follows it is not what
// follows the end of a text.
func opensValue(s string, i, limit int) bool {
	k := i + 1
	if k >= limit || strings.IndexByte(" \t\r\n;&|),]}", s[k]) >= 0 {
		return false
	}
	return partner(s, k, limit, s[i], 0) >= 0
}

// apostrophe reports whether the single quote at i stands inside a word of
// a sentence — don't, it's, O'Brien — and not at the edge of a quoted text:
// letters on both sides, and nothing but letters back to the start of the
// word. "-p'x'" and "user='x'" are quotes, and so is f'x'.
func apostrophe(s string, i int) bool {
	if i == 0 || i+1 >= len(s) || !isLetter(s[i-1]) || !isLetter(s[i+1]) {
		return false
	}
	for k := i - 1; k >= 0 && i-k <= 24; k-- {
		c := s[k]
		if isLetter(c) {
			continue
		}
		if stringPrefix(s[k+1 : i]) {
			return false
		}
		return isBlank(c) || isLineEnd(c) || c == '(' || c == '"'
	}
	return !stringPrefix(s[:min(i, 2)]) || i > 2
}

// stringPrefix reports whether the letters in front of a quote are the
// prefix of a string in Python: f'Bearer …', rb'…'.
func stringPrefix(letters string) bool {
	return len(letters) >= 1 && len(letters) <= 2 && strings.Trim(letters, "fFrRbBuU") == ""
}

// closingParen returns the index of the parenthesis that closes the one at
// i, on the same line and not far, or -1.
func closingParen(s string, i, limit int) int {
	limit = min(limit, i+1024)
	depth := 0
	for k := i; k < limit && !isLineEnd(s[k]); k++ {
		switch s[k] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return k
			}
		}
	}
	return -1
}

// partner returns the index of the quote that closes the one before i: the
// next q on the same line, before limit. In double quotes a backslash
// escapes the character behind it. The quote the word stands in, outer,
// ends the search: a piece does not reach past the text it is part of.
func partner(s string, i, limit int, q, outer byte) int {
	for ; i < limit; i++ {
		switch {
		case isLineEnd(s[i]):
			return -1
		case s[i] == '\\' && (q == '"' || outer == '"'):
			i++
		case s[i] == q:
			return i
		case outer != 0 && s[i] == outer:
			return -1
		}
	}
	return -1
}

// partnerBeyond is partner across line breaks.
func partnerBeyond(s string, i, limit int, q byte) int {
	for ; i < limit; i++ {
		switch {
		case s[i] == '\\' && q == '"':
			i++
		case s[i] == q:
			return i
		}
	}
	return -1
}

// escapedPartner returns the index of the backslash of the next escaped
// quote \q on the same line, or -1.
func escapedPartner(s string, i, limit int, q byte) int {
	for ; i+1 < limit; i++ {
		switch {
		case isLineEnd(s[i]):
			return -1
		case s[i] == '\\':
			if s[i+1] == q {
				return i
			}
			i++
		}
	}
	return -1
}

// commaEnds reports whether the comma at i ends a value: another pair, a
// quote or a blank follows it. "a,b" is one value; "a, b", `a,"b"` and
// "a,user=x" are not.
func commaEnds(s string, i, limit int) bool {
	i++
	if i >= limit {
		return true
	}
	c := s[i]
	if isBlank(c) || isLineEnd(c) || c == '"' || c == '\'' || c == '\\' {
		return true
	}
	if !isLetter(c) && c != '_' {
		return false
	}
	for i < limit && isNameChar(s[i]) {
		i++
	}
	if i < limit && (s[i] == '"' || s[i] == '\'') {
		i++
	}
	return i < limit && (s[i] == '=' || s[i] == ':')
}

// listSeparator reports whether the comma at i, behind a quoted piece,
// stands between the items of a list: ["curl", "-u", "…"].
func listSeparator(s string, i, limit int) bool {
	i++
	return i >= limit || isBlank(s[i]) || isLineEnd(s[i]) || s[i] == '"' || s[i] == '\'' || s[i] == '\\'
}

// onlyClosers reports whether everything from i to the end of the word is
// what closes something around it.
func onlyClosers(s string, i, limit int) bool {
	// A word does not end in more of them than this.
	limit = min(limit, i+16)
	for ; i < limit; i++ {
		c := s[i]
		if isBlank(c) || isLineEnd(c) || c == '|' || c == '&' || c == ';' || c == ',' || c == ':' {
			return true
		}
		if strings.IndexByte(")`\"'}]", c) < 0 {
			return false
		}
	}
	return true
}

// lineEnd returns the index of the end of the line that holds i.
func lineEnd(s string, i int) int {
	if k := strings.IndexAny(s[i:], "\r\n"); k >= 0 {
		return i + k
	}
	return len(s)
}

// skipBlanks returns the index of the first character at or after i that is
// not a blank. A backslash at the end of a line makes the next line part of
// this one.
func skipBlanks(s string, i int) int {
	for i < len(s) {
		switch {
		case isBlank(s[i]):
			i++
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == '\n':
			i += 2
		case s[i] == '\\' && i+2 < len(s) && s[i+1] == '\r' && s[i+2] == '\n':
			i += 3
		default:
			return i
		}
	}
	return i
}

// quoteTracker says, for a position in a text, which quote it stands in —
// by the quotes that came before. It is asked for positions in rising order
// and reads every character once.
//
// A quote is open from where it stands to its partner. One that has no
// partner — on its line, or within a bound on the lines below — opens
// nothing: the 5" disk, the boys' room. Inside $( … ) the quotes begin
// anew, as they do for a shell.
type quoteTracker struct {
	s     string
	pos   int
	outer byte
	// until is where the open quote closes.
	until int
	// levels holds, for each $( that is open, the quote it stands in and
	// how many parentheses have opened inside it.
	levels []quoteLevel
}

type quoteLevel struct {
	outer  byte
	until  int
	parens int
}

// copy returns a tracker that goes on from where this one stands, on its
// own.
func (q *quoteTracker) copy() *quoteTracker {
	c := *q
	c.levels = append([]quoteLevel(nil), q.levels...)
	return &c
}

func (q *quoteTracker) at(i int) byte {
	for ; q.pos < i && q.pos < len(q.s); q.pos++ {
		c := q.s[q.pos]
		switch {
		case q.outer != 0:
			switch {
			case q.pos >= q.until:
				q.outer = 0
			case c == '\\' && q.outer == '"':
				q.pos++
			case c == '$' && q.outer == '"' && q.pos+1 < len(q.s) && q.s[q.pos+1] == '(':
				q.levels = append(q.levels, quoteLevel{outer: q.outer, until: q.until})
				q.outer = 0
				q.pos++
			}
		case c == '\\':
			q.pos++
		case c == '$' && q.pos+1 < len(q.s) && q.s[q.pos+1] == '(' && len(q.levels) > 0:
			q.levels = append(q.levels, quoteLevel{})
			q.pos++
		case c == '(' && len(q.levels) > 0:
			q.levels[len(q.levels)-1].parens++
		case c == ')' && len(q.levels) > 0:
			if top := &q.levels[len(q.levels)-1]; top.parens > 0 {
				top.parens--
			} else {
				q.outer, q.until = top.outer, top.until
				q.levels = q.levels[:len(q.levels)-1]
			}
		case c == '"' || c == '\'':
			if c == '\'' && apostrophe(q.s, q.pos) {
				continue
			}
			limit := min(len(q.s), q.pos+1+spanLimit)
			if len(q.levels) > 0 {
				// Inside $( … ) a quote closes before the quote around it.
				limit = min(limit, q.levels[len(q.levels)-1].until)
			}
			if k := closingQuote(q.s, q.pos+1, limit, c); k >= 0 {
				q.outer, q.until = c, k
			}
		}
	}
	return q.outer
}

// closingQuote returns the index of the quote that closes one of kind q
// opened before i, looking as far as limit and over line breaks. In double
// quotes a backslash escapes the character behind it, and $( … ) is passed
// over as a whole.
func closingQuote(s string, i, limit int, q byte) int {
	depth := 0
	for ; i < limit; i++ {
		c := s[i]
		switch {
		case c == '\\' && q == '"':
			i++
		case q == '"' && c == '$' && i+1 < limit && s[i+1] == '(':
			depth++
			i++
		case depth > 0 && c == '(':
			depth++
		case depth > 0 && c == ')':
			depth--
		case c == q && depth == 0:
			return i
		}
	}
	return -1
}

// --- names ---

// scrubNamed replaces the values of names that say they are a credential:
//
//	password=…   "api_key": "…"   DB_PASS='…'   token => …   <password>…</password>
//	--password …   --api_key=…   -Password …
//	Authorization: …   Cookie: …   X-Api-Key: …      (to the end of the line)
//
// Whether a name is one of a credential is decided by SecretName.
func scrubNamed(s string) string {
	var b strings.Builder
	n := len(s)
	written := 0
	replace := func(from, to int) {
		b.WriteString(s[written:from])
		b.WriteString(Mark)
		written = to
	}
	quotes := &quoteTracker{s: s}
	// pending is how far a name that was given as a value — "name":
	// "DB_PASSWORD" — reaches for the value that belongs to it.
	pending := 0
	for i := 0; i < n; {
		c := s[i]
		switch {
		case c == '-' && (i == 0 || strings.IndexByte(" \t\r\n\"'([,=", s[i-1]) >= 0):
			end := flagEnd(s, i)
			if end == i {
				i++
				continue
			}
			// The name first: a value is only looked at behind a flag that
			// calls for it.
			if SecretName(s[i:end]) {
				if from, to, ok := flagValue(s, i, end, quotes); ok && !done(s[from:to]) {
					replace(from, to)
					i = to
					continue
				}
			}
			i = end
		case isLetter(c) || c == '_':
			end := i + 1
			for end < n && isNameChar(s[end]) {
				end++
			}
			if i > 0 && s[i-1] == '<' && end < n && s[end] == '>' && SecretName(s[i:end]) {
				// <password>…</password>
				if k := strings.IndexAny(s[end+1:], "<\r\n"); k > 0 && s[end+1+k] == '<' && !done(s[end+1:end+1+k]) {
					replace(end+1, end+1+k)
					i = end + 1 + k
					continue
				}
			}
			if p, ok := separator(s, end); ok && (end-i == 3 || end-i == 4 || end-i == 5) {
				// A pair written as two: {"name": "DB_PASSWORD", "value":
				// "…"}, "- name: DB_PASSWORD" over "value: …".
				switch strings.ToLower(s[i:end]) {
				case "name", "key":
					// Each name speaks for the value that follows it and
					// for no other.
					pending = 0
					// A name is short: no more of the text is read for it
					// than a name is long.
					if to, text := word(s, p.value, min(n, p.value+128), valueWord, quotes.at(p.value)); to > p.value && SecretName(text) {
						pending = to + 256
					}
				case "value":
					if i < pending {
						if from, first, ok := namedValue(s, i, end, p, quotes); ok && !done(s[from:first]) {
							replace(from, first)
							i, pending = first, 0
							continue
						}
					}
				}
			}
			if p, ok := separator(s, end); ok && SecretName(s[i:end]) {
				from, first, ok := namedValue(s, i, end, p, quotes)
				if ok && !notAPair(s, i, end, p, from, first) {
					to := chain(s, from, first, quotes)
					if !done(s[from:to]) {
						replace(from, to)
						i = to
						continue
					}
				}
			}
			i = end
		default:
			i++
		}
	}
	if written == 0 {
		return s
	}
	b.WriteString(s[written:])
	return b.String()
}

// sep is what stands between a name and its value.
type sep struct {
	// char is '=' or ':'.
	char byte
	// quoted says that the name stood in quotes of its own: "password": …
	quoted bool
	// end is where the separator ends, before any blanks; value is where
	// the value begins, after them.
	end, value int
	// below says that the value stands on the lines below the name.
	below bool
}

// isQuote reports whether c is a quote, or what stands for one inside a
// text that mux quoted itself.
func isQuote(c byte) bool { return c == '"' || c == '\'' || c == quotePlaceholder[0] }

// separator reads what follows a name that ends at i: the closing quote of a
// quoted name, blanks, "=" or ":" — also ":=", "==", "=>" — and blanks. A
// value may stand on the next line when that line is indented, as in YAML.
func separator(s string, i int) (sep, bool) {
	n := len(s)
	var p sep
	switch {
	case i < n && isQuote(s[i]):
		i, p.quoted = i+1, true
	case i+1 < n && s[i] == '\\' && s[i+1] == '"':
		i, p.quoted = i+2, true
	}
	if i < n && s[i] == ']' {
		// The name as an index: os.environ["API_KEY"] = …, arr[password]=…
		i++
	}
	before := i
	for i < n && isBlank(s[i]) {
		i++
	}
	spaced := i > before
	if i+1 < n && (s[i] == '?' || s[i] == '+' || s[i] == '!') && s[i+1] == '=' {
		// PASSWORD?=…, PASSWORD+=…, password != …
		i++
	}
	if i >= n || s[i] != '=' && s[i] != ':' {
		return p, false
	}
	p.char = s[i]
	i++
	for k := 0; k < 2 && i < n && (s[i] == '=' || s[i] == '>'); k++ {
		i++
	}
	p.end = i
	i = skipBlanks(s, i)
	if p.char == '=' && !spaced && !p.quoted && i > p.end && i < n && !isQuote(s[i]) {
		// "NAME= command …": in a shell, a value that is empty and a
		// command that follows — more than one word, or the next pair. A
		// single word behind the blank is taken for the value: that is
		// how some files are written.
		k := i
		for k < n && !isBlank(s[k]) && !isLineEnd(s[k]) {
			k++
		}
		if more := skipBlanks(s, k); pairAhead.MatchString(s[i:min(i+64, n)]) || more < n && !isLineEnd(s[more]) {
			return p, false
		}
	}
	if i < n && isLineEnd(s[i]) {
		k := i + 1
		if s[i] == '\r' && k < n && s[k] == '\n' {
			k++
		}
		if k >= n || !isBlank(s[k]) {
			return p, false
		}
		i = skipBlanks(s, k)
		// The lines below are the value — unless they are names with
		// values of their own: "password:" over "minLength: 8" is a
		// heading.
		item := i
		if item+1 < n && s[item] == '-' && isBlank(s[item+1]) {
			item = skipBlanks(s, item+1)
		}
		if pairAhead.MatchString(s[item:min(item+64, n)]) {
			return p, false
		}
		p.below = true
	}
	p.value = i
	return p, i < n && !isLineEnd(s[i])
}

// headerName tells the names of headers that carry a credential. Behind one
// of them everything to the end of the line is the credential: a scheme has
// parameters, a cookie has several.
var headerName = regexp.MustCompile(`(?i)^((proxy-)?authorization|(set-)?cookie|x-[\w-]*(auth|key|token|secret|signature)[\w-]*)$`)

// schemeWord is a word that names how a credential is to be read and is
// followed by the credential: "Bearer …", "Basic …".
var schemeWord = regexp.MustCompile(`(?i)^(bearer|basic|digest|negotiate|token|apikey|api-key)$`)

// pairAhead tells a word that is a pair of its own: host=db.
var pairAhead = regexp.MustCompile(`^[A-Za-z_][\w.-]*[=:]`)

// namedValue returns where the value of the name s[start:end] begins, and
// where its first word ends.
func namedValue(s string, start, end int, p sep, quotes *quoteTracker) (from, first int, ok bool) {
	n := len(s)
	from = p.value
	outer := quotes.at(from)
	// The quote a header or a pair stands in as a whole: 'Authorization:
	// Bearer …', 'pass:my secret' — also one level down: \"Authorization: …\".
	var enclosing byte
	escaped := false
	if !p.quoted && start > 0 && isQuote(s[start-1]) {
		enclosing = s[start-1]
		escaped = start > 1 && s[start-2] == '\\'
	}
	if c := s[from]; (c == '"' || c == '\'') && (c == outer || c == enclosing && !escaped) {
		// A quote where the value should begin, of the kind the name stands
		// in: it closes that text — grep "password=" .env. Unless a value
		// plainly follows it and the quotes of the line were not what they
		// seemed.
		if !opensValue(s, from, n) {
			return 0, 0, false
		}
		outer = 0
	}
	if p.char == ':' && !p.quoted && headerName.MatchString(s[start:end]) {
		to := lineEnd(s, from)
		k := -1
		switch {
		case escaped:
			k = escapedPartner(s, from, to, enclosing)
		case enclosing != 0:
			k = partner(s, from, to, enclosing, 0)
		case outer != 0:
			k = partner(s, from, to, outer, 0)
		}
		if k >= 0 {
			to = k
		}
		for to > from && isBlank(s[to-1]) {
			to--
		}
		return from, to, to > from
	}
	if enclosing != 0 && !escaped && !isQuote(s[from]) && (p.char == ':' || pairArgument(s, start-1)) {
		// Behind a colon the value is what the quote around the pair
		// holds, blanks or not. Behind "=" it is a word — what follows the
		// blank in 'DB_PASS=x ./deploy.sh' is the command — unless the
		// quoted text is the argument of an option that takes a pair:
		// -e 'MYSQL_ROOT_PASSWORD=my secret'.
		if k := partner(s, from, n, enclosing, 0); k >= 0 {
			return from, k, k > from
		}
	}
	if p.below {
		// The lines below the name that are indented deeper than it.
		if k := blockLines(s, start, from); k > from {
			return from, k, true
		}
	}
	if s[from] == '[' || s[from] == '{' {
		// A list or an object under a secret name: all of it.
		if k := closingBracket(s, from); k > from {
			return from, k, true
		}
	}
	first, text := word(s, from, n, valueWord, outer)
	if blockScalar.MatchString(text) {
		// YAML: the value is the lines below that are indented deeper.
		if k := blockLines(s, start, first); k > first {
			return from, k, true
		}
	}
	if schemeWord.MatchString(text) {
		// "token: Bearer …": the word that says how to read the
		// credential, and then the credential — unless what follows is a
		// pair of its own: auth=basic host=db.
		if k := skipBlanks(s, first); k > first && k < n && !isLineEnd(s[k]) && !pairAhead.MatchString(s[k:min(k+64, n)]) {
			if next, _ := word(s, k, n, valueWord, outer); next > k {
				first = next
			}
		}
	}
	return from, first, first > from
}

// pairOption tells the options whose argument is one pair of a name and a
// value: a variable for a container, a field of a form.
var pairOption = regexp.MustCompile(`(?:^|[\s"'])(-e|--env|-d|--data(-raw|-binary|-urlencode)?|-F|--form(-string)?|--set(-string)?|--build-arg|--from-literal)[ =]$`)

// pairArgument reports whether the quote at i opens the argument of such an
// option.
func pairArgument(s string, i int) bool {
	return pairOption.MatchString(s[max(i-24, 0):i])
}

// blockScalar is how YAML announces a value on the lines that follow.
var blockScalar = regexp.MustCompile(`^[|>][+-]?[0-9]?[+-]?$`)

// blockLines returns the end of the block below the line of a name that
// begins at start: the lines indented deeper than that line, and the empty
// lines between them. after is where the announcement ends; it is returned
// when no such line follows.
func blockLines(s string, start, after int) int {
	indentOf := func(i int) (indent int, empty bool) {
		k := i
		for k < len(s) && (isBlank(s[k]) || s[k] == '-' && k+1 < len(s) && isBlank(s[k+1])) {
			k++
		}
		return k - i, k >= len(s) || isLineEnd(s[k])
	}
	line := start
	for line > 0 && !isLineEnd(s[line-1]) {
		line--
	}
	own, _ := indentOf(line)
	end := after
	for k := lineEnd(s, after); k < len(s); {
		next := k + 1
		if s[k] == '\r' && next < len(s) && s[next] == '\n' {
			next++
		}
		if next >= len(s) {
			break
		}
		indent, empty := indentOf(next)
		k = lineEnd(s, next)
		if empty {
			continue
		}
		if indent <= own {
			break
		}
		end = k
	}
	return end
}

// closingBracket returns the index behind the bracket that closes the one
// at i, with the strings between them read as strings — on later lines too,
// within a bound; or i when it is not closed.
func closingBracket(s string, i int) int {
	limit := min(len(s), i+2*spanLimit)
	depth := 0
	for k := i; k < limit; k++ {
		switch s[k] {
		case '\\':
			// \"…\": the strings of a document that is itself in a string.
			if k+1 < limit && s[k+1] == '"' {
				q := escapedPartner(s, k+2, limit, '"')
				if q < 0 {
					return i
				}
				k = q
			}
			k++
		case '"', '\'':
			q := partnerBeyond(s, k+1, limit, s[k])
			if q < 0 {
				return i
			}
			k = q
		case '[', '{':
			depth++
		case ']', '}':
			if depth--; depth == 0 {
				return k + 1
			}
		}
	}
	return i
}

// chain returns where a value that begins at from and whose first word ends
// at to really ends. A word that ends in a secret name and a separator has
// a value of its own, which goes with it: sed 's/PASSWORD=.*/PASSWORD=new/'.
// The "=" at the end of a key in base64 is not one.
func chain(s string, from, to int, quotes *quoteTracker) int {
	n := len(s)
	for to > from && to < n && (s[to-1] == '=' || s[to-1] == ':') {
		name := to - 1
		for name > from && isNameChar(s[name-1]) {
			name--
		}
		if !SecretName(s[name : to-1]) {
			break
		}
		k := to
		for k < n && isBlank(s[k]) {
			k++
		}
		next, _ := word(s, k, n, valueWord, quotes.at(k))
		if next == k {
			break
		}
		to = next
	}
	return to
}

// flagEnd returns where the flag that begins at i ends, or i when what
// begins there is not a flag: one or two dashes, a letter, and then
// letters, digits, "_", "-" and "." (--spring.datasource.password).
// Whether it is one that names a credential is for SecretName to say.
func flagEnd(s string, i int) int {
	n := len(s)
	j := i + 1
	double := j < n && s[j] == '-'
	if double {
		j++
	}
	if j >= n || !isLetter(s[j]) {
		return i
	}
	for j < n && isNameChar(s[j]) {
		if !double && isLetter(s[j]) && isDigit(s[j-1]) && strings.IndexByte("pau", s[i+1]) >= 0 {
			// Behind -p, -a or -u, a letter after a digit is no name any
			// more: "-pZx9SECRETq7" is a flag with its value attached.
			// "-oauth2Token" is a name.
			return i
		}
		j++
	}
	return j
}

// flagValue returns where the value of the flag s[start:end] lies: behind
// "=" or ":", or behind blanks; for a flag that stands in quotes of its own
// — "--password" "x", ["--password","x"] — behind those. A flag that is
// followed by the next flag has no value, and neither has one that says no:
// --no-password.
func flagValue(s string, start, end int, quotes *quoteTracker) (from, to int, ok bool) {
	n := len(s)
	if end >= n || strings.HasPrefix(s[start:end], "--no-") {
		return 0, 0, false
	}
	switch c := s[end]; {
	case (c == '"' || c == '\'') && start > 0 && s[start-1] == c:
		from = end + 1
		for from < n && (isBlank(s[from]) || s[from] == ',' || isLineEnd(s[from])) {
			// The items of a list, each on a line of its own or not.
			from++
		}
		if from < n && strings.IndexByte("]})", s[from]) >= 0 {
			// The last item of a list: no value follows.
			return 0, 0, false
		}
	default:
		from = skipBlanks(s, end)
		switch {
		case from < n && (s[from] == '=' || s[from] == ':'):
			glued := from == end
			from++
			if k := skipBlanks(s, from); k > from {
				if glued && s[from-1] == '=' {
					// "--password= --host db": an empty value.
					return 0, 0, false
				}
				from = k
			}
		case from == end || from < n && s[from] == '-':
			// Nothing between the flag and what follows, or the next flag.
			return 0, 0, false
		}
	}
	if from >= n || isLineEnd(s[from]) {
		return 0, 0, false
	}
	outer := quotes.at(from)
	if s[from] == outer && !opensValue(s, from, n) {
		return 0, 0, false
	}
	to, _ = word(s, from, n, valueWord, outer)
	return from, to, to > from
}

// notAPair tells the forms that look like a secret name with its value and
// are something else. Both only behind a colon — what follows "=" is a
// value:
//
//   - a source file with a line number: "token.go:42:", without a blank;
//   - the name of a file or of a field in front of what is wrong with it:
//     "/etc/passwd: permission denied", "password: is required".
func notAPair(s string, start, end int, p sep, from, first int) bool {
	if p.char != ':' || p.end-end > 1 && !p.quoted {
		// Not a plain colon directly behind the name.
		return false
	}
	if p.value == p.end {
		return sourceFile.MatchString(s[start:end]) && lineNumber.MatchString(s[from:first])
	}
	return complaint.MatchString(s[from:min(from+48, len(s))])
}

var (
	sourceFile = regexp.MustCompile(`(?i)\.(go|py|js|jsx|ts|tsx|mjs|rb|java|kt|c|h|cc|cpp|hpp|cs|rs|php|swift|sh|sql|svelte|vue|toml|ya?ml|json|conf|ini)$`)
	lineNumber = regexp.MustCompile(`^[0-9]+(:[0-9]+)?:?$`)
	// complaint is how the message behind a name begins when the name is
	// what the message is about. Phrases of two words: a single one could
	// be the first word of a passphrase.
	complaint = regexp.MustCompile(`(?i)^(permission denied|access (is )?denied|no such file|not found\b|not a directory|is a directory|operation not permitted|read-only file system|file exists|too (short|long|many|weak)|value too |is (required|invalid|incorrect|missing|empty|not |too )|(must|cannot|can't|should|may) (not )?be\b|must (not )?(contain|match|have)|does(n't| not) (match|exist)|do(n't| not) match|has expired|expired at |required field|authentication failed|invalid or expired)`)
)

// done reports whether a value has been replaced already. It has to be the
// mark and nothing but what closes the text it stood in: a value that
// merely contains the mark is a value.
func done(v string) bool {
	for _, mark := range []string{Mark, urlMark} {
		if rest, ok := strings.CutPrefix(v, mark); ok && strings.Trim(rest, "}])\"',;"+quotePlaceholder) == "" {
			return true
		}
	}
	return false
}

// --- programs ---

// A password on a command line that only the program gives away: mysql
// -p…, sshpass -p …, curl -u …, redis-cli -a …, docker login -p … .
//
// The program is looked for wherever its name stands as a word of its own —
// at the start of a command, inside $(…), in the argument of sh -c, in a
// line of JSON, in the error that quotes the command. From there the words
// of its command are read, up to what ends a command: | & ; a line break,
// the quote the command stands in. So the password is found in the command
// of its program and in no other: "curl … && sudo -u postgres psql" has
// none. A name that turns up again inside the command — a host called
// docker, a path under /etc/mysql — is a word of it like any other.

var programAt = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-]|\\[nrt])(mysql[a-z_]*|mariadb(?:-[a-z]+)*|mariabackup|mycli|sshpass|redis-cli|curl|docker|podman|nerdctl)(?:\.exe)?`)

// span is a piece of the text to replace by the mark.
type span struct{ from, to int }

// The programs, as bits of what a command has named so far.
const (
	progMySQL = 1 << iota
	progSSHPass
	progDocker
	progDockerLogin
	progRedis
	progCurl
)

func programBit(name string) int {
	switch {
	case name == "mysql_config":
		// Prints compiler flags and takes no password: gcc $(mysql_config
		// --cflags) -pthread.
		return 0
	case strings.HasPrefix(name, "mysql") || strings.HasPrefix(name, "maria") || name == "mycli":
		return progMySQL
	case name == "sshpass":
		return progSSHPass
	case name == "redis-cli":
		return progRedis
	case name == "curl":
		return progCurl
	}
	return progDocker
}

// curlPlain are the short options of curl that take no value, so that a "u"
// behind them in one word is the option -u: -sSu, -4u.
const curlPlain = "#0123469aBfgGiIjJkLlMnNOpqRsSvVZ"

// scrubPrograms replaces the passwords that only their program gives away.
func scrubPrograms(s string) string {
	found := programAt.FindAllStringSubmatchIndex(s, -1)
	if found == nil {
		return s
	}
	w := &programWalk{s: s, quotes: &quoteTracker{s: s}}
	// A name that goes on is another word: mysql-client, curly, docker.io.
	for _, loc := range found {
		if loc[1] >= len(s) || !isNameChar(s[loc[1]]) {
			w.programs = append(w.programs, loc)
		}
	}
	for w.p < len(w.programs) {
		start := w.programs[w.p][2]
		w.quotes.at(start)
		w.command(start, len(s), w.quotes.copy(), 0)
	}
	if len(w.spans) == 0 {
		return s
	}
	sort.Slice(w.spans, func(i, j int) bool { return w.spans[i].from < w.spans[j].from })
	var b strings.Builder
	written := 0
	for _, sp := range w.spans {
		if sp.from < written {
			continue
		}
		b.WriteString(s[written:sp.from])
		b.WriteString(Mark)
		written = sp.to
	}
	b.WriteString(s[written:])
	return b.String()
}

// writtenBreak returns the length of a line continuation that is written
// out at s[i:] — the backslash of the shell as \\ or the backtick of
// PowerShell, the line break as \n or \r\n — and 0 if there is none.
func writtenBreak(s string, i, limit int) int {
	// What says that the line goes on: the backslash of a shell, written
	// out as two, or the backtick of PowerShell.
	k := i
	switch {
	case i+1 < limit && s[i] == '\\' && s[i+1] == '\\':
		k = i + 2
	case i < limit && s[i] == '`':
		k = i + 1
	default:
		return 0
	}
	switch {
	case k+1 < limit && s[k] == '\\' && s[k+1] == 'n':
		return k + 2 - i
	case k+3 < limit && s[k] == '\\' && s[k+1] == 'r' && s[k+2] == '\\' && s[k+3] == 'n':
		return k + 4 - i
	}
	return 0
}

// programWalk is one pass over the programs a text names.
type programWalk struct {
	s      string
	quotes *quoteTracker
	// programs are the places where a program is named, p the first of
	// them that no command has taken yet.
	programs [][]int
	p        int
	spans    []span
}

func (w *programWalk) mark(from, to int) {
	if from < to && !done(w.s[from:to]) {
		w.spans = append(w.spans, span{from, to})
	}
}

// command walks one command: from the name of a program at start to what
// ends it, and not past limit. outer is the quote the command stands in.
// It returns the programs that were still waiting for their password when
// the walk reached limit.
func (w *programWalk) command(start, limit int, local *quoteTracker, depth int) (left int) {
	s := w.s
	// i is where the next word is looked for.
	i := start
	// The quotes are followed from here, with what was open in front of
	// the name. A name that stands directly behind a quote stands in it,
	// whatever the quotes before it on the line add up to:
	// Command '['mysql', '-p…']' failed.
	if i > 0 && local.outer == 0 && (s[i-1] == '"' || s[i-1] == '\'') {
		if k := closingQuote(s, i, min(limit, i+spanLimit), s[i-1]); k >= 0 {
			local.outer, local.until = s[i-1], k
		}
	}
	active := 0
	// wordStart is the state of the quotes where the word read last began.
	wordStart := local.copy()
	// listed: the command is written as the items of a YAML list, one to
	// a line.
	listed := start >= 2 && s[start-2] == '-' && isBlank(s[start-1])
	// justNamed: the word read last was the name of a program.
	justNamed := false
	// next reads the next word of the command. ok is false at its end.
	next := func() (from, to int, text string, ok bool) {
		// spaced: something stands between the word read last and here.
		spaced := false
		for i < limit {
			switch {
			case isBlank(s[i]):
				i++
				spaced = true
			case s[i] == '\\' && i+1 < limit && s[i+1] == '\n':
				i += 2
				spaced = true
			case writtenBreak(s, i, limit) > 0 && local.at(i) != 0:
				// A line that goes on, written out in a quoted text: a
				// backslash or a backtick, and behind it the line break
				// as \n.
				i += writtenBreak(s, i, limit)
				spaced = true
			case s[i] == '`' && i+1 < limit && (s[i+1] == '\n' || s[i+1] == '\r' && i+2 < limit && s[i+2] == '\n'):
				// The line of a PowerShell script that goes on.
				i += 2
				spaced = true
			case s[i] == ')' || s[i] == '}' || s[i] == '`':
				// What closes $( … ) or ${ … } is no word, and no end of
				// the command either: $(which mysql) -p… .
				i++
			case s[i] == '\\' && i+1 < limit && s[i+1] == 't' && local.at(i) != 0:
				i += 2
				spaced = true
			case s[i] == '\\' && i+1 < limit && s[i+1] == 'n' && local.at(i) != 0,
				s[i] == '\\' && i+3 < limit && s[i+1] == 'r' && s[i+2] == '\\' && s[i+3] == 'n' && local.at(i) != 0:
				// A line break written out in a quoted text ends the
				// command like a real one.
				return 0, 0, "", false
			case listed && isLineEnd(s[i]):
				// The next item, if the next line is one.
				k := i + 1
				for k < limit && (isBlank(s[k]) || isLineEnd(s[k])) {
					k++
				}
				if k+1 >= limit || s[k] != '-' || !isBlank(s[k+1]) {
					return 0, 0, "", false
				}
				i = k + 2
			case s[i] == ',' && i > 0 && (isQuote(s[i-1]) || i+1 < limit && (isQuote(s[i+1]) || isLineEnd(s[i+1]))):
				// Between the items of a list: ["mysql","-p…"], also when
				// each item has a line of its own.
				i++
				for i < limit && (isBlank(s[i]) || isLineEnd(s[i])) {
					i++
				}
				spaced = true
			default:
				from = i
				outer := local.at(i)
				wordStart = local.copy()
				if justNamed && (s[i] == outer || !spaced && isQuote(s[i])) {
					// The quote that closes a quoted program name:
					// "C:\…\mysql.exe" -p… , also inside a quoted
					// command: ssh h '"$HOME/bin/mysql" -p…'. The command
					// goes on.
					i++
					justNamed = false
					continue
				}
				if justNamed && !spaced && s[i] == '\\' && i+1 < limit && isQuote(s[i+1]) {
					i += 2
					justNamed = false
					continue
				}
				// In a quoted text the word ends in front of a line break
				// that is written out and has the name of a program
				// behind it: the next command. (C:\new is a path.)
				end := limit
				if outer != 0 {
					for k := w.p; k < len(w.programs); k++ {
						at := w.programs[k][2]
						if at-2 > from && s[at-2] == '\\' && s[at-1] == 'n' {
							end = min(end, at-2)
							break
						}
					}
				}
				to, text = word(s, i, end, shellWord, outer)
				i = to
				return from, to, text, to > from
			}
		}
		return 0, 0, "", false
	}
	// attached marks what follows flag in the word s[from:to]: "-pX",
	// "-p'X Y'", "'-pX Y'".
	attached := func(from, to int, text, flag string) {
		if done(text[len(flag):]) {
			return
		}
		raw := s[from:to]
		q := 0
		switch {
		case isQuote(raw[0]):
			q = 1
		case len(raw) > 1 && raw[0] == '\\' && (raw[1] == '"' || raw[1] == '\''):
			q = 2
		}
		if !strings.HasPrefix(raw[q:], flag) {
			w.mark(from, to)
			return
		}
		end := len(raw)
		if q > 0 && end-q >= q+len(flag) && raw[end-q:] == raw[:q] {
			end -= q
		}
		w.mark(from+q+len(flag), from+end)
	}
	// following marks the word after a flag.
	following := func() {
		if from, to, _, ok := next(); ok {
			w.mark(from, to)
			for w.p < len(w.programs) && w.programs[w.p][2] < to {
				w.p++
			}
		}
	}
	for {
		from, to, text, ok := next()
		if !ok {
			break
		}
		// The programs this word names. The word that begins the command
		// does; so may any other — a host, a path, a user. A word that
		// holds a command line of its own — the argument of sh -c, of
		// ssh, of docker exec — is walked as one.
		named := false
		nested := strings.ContainsAny(text, " \t") && depth < 3
		for w.p < len(w.programs) && w.programs[w.p][2] < to {
			at := w.programs[w.p][2]
			if at < from {
				w.p++
				continue
			}
			if nested && at > from {
				inner := wordStart.copy()
				inner.at(at)
				// A command that reaches the end of its word without having
				// found its password hands its programs on:
				// docker exec db "$(which mysql)" -p… .
				active |= w.command(at, to, inner, depth+1)
				continue
			}
			active |= programBit(strings.ToLower(s[at:w.programs[w.p][3]]))
			named = true
			w.p++
		}
		justNamed = named
		short := strings.HasPrefix(text, "-") && !strings.HasPrefix(text, "--")
		switch {
		case !strings.HasPrefix(text, "-"):
			switch {
			case text == "login" && active&progDocker != 0:
				active |= progDockerLogin
			case active&progSSHPass != 0 && !named:
				// The options of sshpass end where the command it runs
				// begins.
				active &^= progSSHPass
			}
		case short && strings.HasPrefix(text, "-p") && len(text) > 2 && active&(progMySQL|progSSHPass|progDockerLogin) != 0:
			attached(from, to, text, "-p")
			active &^= progMySQL | progSSHPass | progDockerLogin
		case text == "-p" && active&(progSSHPass|progDockerLogin) != 0:
			following()
			active &^= progSSHPass | progDockerLogin
		case active&progSSHPass != 0 && (text == "-f" || text == "-d" || text == "-P"):
			next()
		case active&progRedis != 0 && text == "-a":
			following()
			active &^= progRedis
		case active&progRedis != 0 && short && strings.HasPrefix(text, "-a") && len(text) > 2:
			attached(from, to, text, "-a")
			active &^= progRedis
		case active&progCurl != 0 && (text == "--user" || text == "--proxy-user"):
			following()
		case active&progCurl != 0 && (strings.HasPrefix(text, "--user=") || strings.HasPrefix(text, "--proxy-user=")):
			attached(from, to, text, text[:strings.IndexByte(text, '=')+1])
		case active&progCurl != 0 && short:
			// Short options in one word: the first u or U takes what
			// follows it, in this word or as the next.
			u := strings.IndexAny(text, "uU")
			if u < 1 || strings.Trim(text[1:u], curlPlain) != "" {
				break
			}
			if u == len(text)-1 {
				following()
			} else {
				attached(from, to, text, text[:u+1])
			}
		}
	}
	// The command has ended at i. The programs named up to there have had
	// their turn; the next one begins a command of its own.
	for w.p < len(w.programs) && w.programs[w.p][2] < max(i, start+1) {
		w.p++
	}
	if i >= limit {
		return active
	}
	return 0
}

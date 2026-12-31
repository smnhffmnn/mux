package redact

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// SQL dialects SQL knows. They differ in exactly the points that decide where
// a literal ends.
const (
	// MariaDB also stands for MySQL: backslash escapes in strings, double
	// quotes around strings, backticks around names, "#" comments.
	MariaDB = "mariadb"
	// PostgreSQL: no backslash escapes outside E'…', double quotes around
	// names, dollar-quoted strings, nested comments.
	PostgreSQL = "postgresql"
	// ClickHouse: backslash escapes, double quotes and backticks around
	// names, dollar-quoted strings.
	ClickHouse = "clickhouse"
)

// SQL renders a statement for a record: every literal replaced by "?",
// comments removed, whitespace collapsed. What remains is the shape of the
// statement — which tables, which columns, which conditions — without the
// data it carries.
//
// dialect is one of the constants above, or "" when it is not known. Then
// the reading that hides more is taken: double quotes hold a string, and a
// backslash before a quote — which ends the string in one dialect and not in
// another — ends the record of the statement.
//
// Whatever is still open at the end of the statement — a string, a comment —
// is data as far as anyone can tell, and is dropped.
// SQLWhole is SQL without the cut at the length a record keeps: for a
// caller that asks what a statement holds outside its literals and
// comments, not for a record.
func SQLWhole(dialect, statement string) string {
	s := sqlScanner{in: statement, dialect: dialect}
	s.run()
	return flatten(s.out.String())
}

func SQL(dialect, statement string) string {
	s := sqlScanner{in: statement, dialect: dialect, limit: maxSQL + 64}
	s.run()
	// Names and keywords are written as they came. What a terminal would
	// act on, or what would hide a part of the statement, is flattened like
	// in any other text of a record.
	return Cut(strings.TrimSpace(flatten(s.out.String())), maxSQL)
}

type sqlScanner struct {
	in      string
	pos     int
	dialect string
	out     strings.Builder
	// space is set when whitespace or a comment was passed and nothing has
	// been written since.
	space bool
	// word is set while the last thing written was a name or keyword: a
	// digit that follows belongs to it.
	word bool
	// limit ends the reading once that much has been written; 0 reads to
	// the end.
	limit int
}

func (s *sqlScanner) backslashEscapes() bool {
	return s.dialect == MariaDB || s.dialect == ClickHouse
}

// doubleQuotedNames reports whether "…" is a name. Where the dialect is not
// known it is taken for a string.
func (s *sqlScanner) doubleQuotedNames() bool {
	return s.dialect == PostgreSQL || s.dialect == ClickHouse
}

func (s *sqlScanner) hashComments() bool { return s.dialect != PostgreSQL }

// dollarQuotes reports whether $tag$…$tag$ is a string: in PostgreSQL, in
// ClickHouse (which calls it a heredoc), and where the dialect is not known.
func (s *sqlScanner) dollarQuotes() bool { return s.dialect != MariaDB }

func (s *sqlScanner) emit(text string) {
	if s.space && s.out.Len() > 0 {
		s.out.WriteByte(' ')
	}
	s.space = false
	s.out.WriteString(text)
}

func (s *sqlScanner) rest() string { return s.in[s.pos:] }

func (s *sqlScanner) run() {
	for s.pos < len(s.in) {
		// The record keeps maxSQL bytes; a statement of megabytes need not
		// be read to its end for that.
		if s.limit > 0 && s.out.Len() > s.limit {
			return
		}
		c := s.in[s.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			s.pos++
			s.space, s.word = true, false

		case strings.HasPrefix(s.rest(), "--"), c == '#' && s.hashComments():
			if i := strings.IndexByte(s.rest(), '\n'); i >= 0 {
				s.pos += i
			} else {
				s.pos = len(s.in)
			}
			s.space, s.word = true, false

		case strings.HasPrefix(s.rest(), "/*!"):
			// MariaDB runs what stands in such a comment. It is part of the
			// statement and read as that.
			s.emit("/*!")
			s.pos += 3
			s.word = false

		case strings.HasPrefix(s.rest(), "/*"):
			if !s.comment() {
				return
			}
			s.space, s.word = true, false

		case c == '\'':
			escapes := s.backslashEscapes() || s.afterPrefix('E')
			if !s.quoted('\'', escapes, s.dialect == "") {
				s.emit("?")
				return
			}
			s.emit("?")
			s.word = false

		case c == '"':
			if s.doubleQuotedNames() {
				if !s.name('"') {
					return
				}
				break
			}
			if !s.quoted('"', s.backslashEscapes(), s.dialect == "") {
				s.emit("?")
				return
			}
			s.emit("?")
			s.word = false

		case c == '`':
			if !s.name('`') {
				return
			}

		case c == '$' && s.dollarQuotes() && !s.word:
			if tag, ok := s.dollarTag(); ok {
				end := strings.Index(s.in[s.pos+len(tag):], tag)
				s.emit("?")
				if end < 0 {
					return
				}
				s.pos += len(tag) + end + len(tag)
				s.word = false
				break
			}
			// A positional parameter: $1.
			s.emit("$")
			s.pos++
			s.word = true

		case (c >= '0' && c <= '9' || c == '.' && s.pos+1 < len(s.in) && isDigit(s.in[s.pos+1])) && !s.word:
			s.number()
			s.emit("?")
			s.word = false

		default:
			r, size := utf8.DecodeRuneInString(s.rest())
			if r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r) {
				start := s.pos
				for s.pos < len(s.in) {
					r, size = utf8.DecodeRuneInString(s.rest())
					if r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
						break
					}
					s.pos += size
				}
				if s.word {
					// Continues what was written last: no space between.
					s.out.WriteString(s.in[start:s.pos])
				} else {
					s.emit(s.in[start:s.pos])
				}
				s.word = true
				break
			}
			s.emit(s.in[s.pos : s.pos+size])
			s.pos += size
			s.word = false
		}
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// afterPrefix reports whether the quote at pos follows the letter that marks
// a string of another kind (E'…' in PostgreSQL), written without a space.
func (s *sqlScanner) afterPrefix(letter byte) bool {
	if s.pos == 0 || s.space {
		return false
	}
	p := s.in[s.pos-1]
	if p != letter && p != letter+('a'-'A') {
		return false
	}
	return s.pos < 2 || !isWordByte(s.in[s.pos-2])
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// comment passes a /* … */ comment, which may hold further ones. It reports
// false when the comment does not end.
func (s *sqlScanner) comment() bool {
	depth := 0
	for s.pos < len(s.in) {
		switch {
		case strings.HasPrefix(s.rest(), "/*"):
			depth++
			s.pos += 2
		case strings.HasPrefix(s.rest(), "*/"):
			depth--
			s.pos += 2
			if depth == 0 {
				return true
			}
		default:
			s.pos++
		}
	}
	return false
}

// quoted passes a string that starts at pos with the quote q. A doubled quote
// is part of the string; so is an escaped one when escapes is set. With
// ambiguous set — the dialect is not known — a backslash before a quote is
// taken as the end of what can be read. It reports false when the string
// does not end, or cannot be read to its end.
func (s *sqlScanner) quoted(q byte, escapes, ambiguous bool) bool {
	s.pos++
	for s.pos < len(s.in) {
		c := s.in[s.pos]
		switch {
		case c == '\\' && escapes:
			s.pos += 2
		case c == '\\' && ambiguous && s.pos+1 < len(s.in) && s.in[s.pos+1] == q:
			s.pos = len(s.in)
			return false
		case c == q:
			if s.pos+1 < len(s.in) && s.in[s.pos+1] == q {
				s.pos += 2
				continue
			}
			s.pos++
			return true
		default:
			s.pos++
		}
	}
	s.pos = len(s.in)
	return false
}

// name passes a quoted name and writes it as it stands. It reports false when
// the name does not end; it is then dropped.
func (s *sqlScanner) name(q byte) bool {
	start := s.pos
	s.pos++
	for s.pos < len(s.in) {
		if s.in[s.pos] == q {
			if s.pos+1 < len(s.in) && s.in[s.pos+1] == q {
				s.pos += 2
				continue
			}
			s.pos++
			s.emit(flatten(s.in[start:s.pos]))
			s.word = false
			return true
		}
		s.pos++
	}
	s.emit("?")
	return false
}

// dollarTag returns the opening tag of a dollar-quoted string at pos — "$$"
// or "$name$" — if there is one.
func (s *sqlScanner) dollarTag() (string, bool) {
	rest := s.rest()
	for i := 1; i < len(rest); i++ {
		c := rest[i]
		if c == '$' {
			return rest[:i+1], true
		}
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 1 && isDigit(c) || c >= 0x80) {
			return "", false
		}
	}
	return "", false
}

// number passes a numeric literal in any of its forms: 42, 1.5e-3, 0xFF,
// 0b0101, 1_000_000 — and whatever else begins with a digit.
func (s *sqlScanner) number() {
	for s.pos < len(s.in) {
		c := s.in[s.pos]
		switch {
		case isWordByte(c) || c == '.':
			if (c == 'e' || c == 'E') && s.pos+2 < len(s.in) &&
				(s.in[s.pos+1] == '+' || s.in[s.pos+1] == '-') && isDigit(s.in[s.pos+2]) {
				s.pos += 2
			}
			s.pos++
		default:
			return
		}
	}
}

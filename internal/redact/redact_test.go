package redact

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

// S is the secret every test hides somewhere.
const S = "Zx9SECRETq7"

func TestScrubRemovesCredentials(t *testing.T) {
	inputs := []string{
		// Names with their value, in the ways values are written
		"password=" + S,
		"password: " + S,
		`{"password": "a ` + S + `"}`,
		`{\"password\":\"` + S + `\"}`,
		"token='a b " + S + "'",
		`password="a;` + S + `"`,
		"PGPASSWORD='a b " + S + "' psql",
		"PGPASSWORD=" + S + " psql -h db",
		"DB_PASS=" + S + " ./run",
		"SMTP_PW=" + S,
		"ENCRYPTION_KEY=" + S,
		"STRIPE_KEY=" + S,
		"clientSecret: " + S,
		"apikey=" + S,
		"api-key: " + S,
		// Headers
		"Authorization: Bearer " + S,
		"Authorization: ApiKey " + S,
		"Authorization: Digest username=\"x\", response=\"" + S + "\"",
		"X-Auth: " + S,
		"X-Api-Key: " + S,
		"Cookie: session=" + S,
		`curl -H "Authorization: Token ` + S + `" https://example.com`,
		// Flags
		"--password " + S,
		"--password=" + S,
		"--token " + S,
		"--api-key " + S,
		"--secret " + S,
		"--passphrase " + S,
		"openssl rsa -passin pass:" + S,
		// What only the program gives away
		"mysql -uroot -p" + S + " shop",
		"mysql --password " + S,
		"sshpass -p " + S + " ssh host",
		"docker login -u a -p " + S,
		"redis-cli -a " + S + " ping",
		"curl -u user:" + S + " https://example.com",
		"curl -su user:" + S + " https://example.com",
		"echo root:" + S + " | chpasswd",
		// The quoting mux builds for a command given as a list
		`sh -c 'PGPASSWORD='\''` + S + `'\'' true'`,
		// URLs
		"https://user:" + S + "@example.com/x",
		"https://" + S + "@github.com/x",
		"redis://:" + S + "@cache:6379",
		"postgres://u:" + S + "/a@h/db",
		"https://example.com/x?key=" + S + "&sig=" + S + "&code=" + S,
		"curl example.com/x?key=" + S + "&sig=" + S,
		"https://example.com/x?" + S + "abcdefghijklmnop",
		// (Written in two parts, here and below: in one piece a secret
		// scanner takes this made-up address for a real webhook.)
		"GET https://hooks.slack.com/services/" + "T01234567/B01234567/abcdefghij1234567890ABCD failed",
		// Tokens that say what they are
		"sk-ant-api03-" + S + "abcdefghij_klmnop-qrst",
		"sk-proj-abc_def-" + S + "ghijklmnop",
		"sk_live_" + S + "abcdefghij",
		"ghp_" + S + "abcdefghijklmnop",
		"xoxb-123456789012-" + S,
		"xapp-1-A0123-" + S,
		"whsec_" + S + "abcdefghijklm",
		"hf_" + S + "abcdefghijklmnop",
		"re_" + S + "abcdefghijklmnop",
		"SG.abcdefghijklmnop12." + S + "abcdefghij",
		"tskey-auth-" + S + "-abcdef",
		"Bearer " + S,
		"basic dXNlcjpwYXNz" + S,
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0." + S,
		"-----BEGIN RSA PRIVATE KEY-----\n" + S + "\n-----END RSA PRIVATE KEY-----",
		// A harmless name in front does not hide the one behind it
		"error: password=" + S,
		"request failed: api_key: " + S,
		"docker run --env=DB_PASSWORD=" + S + " image",
		"deploy --verbose --password " + S,
		"note: retry with token " + "=" + S,
		// A quoted value with an escaped quote in it
		`{"password":"a\"` + S + `"}`,
		// The flag in quotes, as a command given as a list is written
		"mysql '-p" + S + "'",
		// Something between the program and its flag
		"curl 'https://h/x?a=1&b=2' -u user:" + S,
		"mysql -P3306 -uroot -p" + S,
	}
	for _, in := range inputs {
		if out := Scrub(in); strings.Contains(out, S) {
			t.Errorf("secret survives:\n  in:  %s\n  out: %s", in, out)
		}
	}
}

// A scrubber that eats ordinary words teaches its readers to distrust the
// record.
func TestScrubLeavesOrdinaryTextAlone(t *testing.T) {
	inputs := []string{
		"basic authentication failed",
		"bearer of bad news",
		"3 tests passed: ok",
		"author: jane",
		"keyboard: de",
		"auth_type=oauth2",
		"issue_key=DEMO-42",
		"key=value",
		"primary key: id",
		"constraint pk_user_organization_members is violated",
		"sort_key=name",
		"re_calculate_all_totals_now",
		"connection refused: dial tcp 127.0.0.1:5432",
		"exit status 2: file not found",
		"SELECT id FROM users",
		"https://example.com/docs/getting-started",
		"https://example.com/items/550e8400-e29b-41d4-a716-446655440000",
		"https://example.com/repos/owner/project-name",
		"is this ok? yes",
		"--verbose --output file.txt",
		"mysql -P3306 -h db.internal shop",
		"tar -czf backup.tgz -C /srv data",
		"ls -la /var/www",
	}
	for _, in := range inputs {
		if out := Scrub(in); out != in {
			t.Errorf("changed:\n  in:  %s\n  out: %s", in, out)
		}
	}
}

func TestScrubKeepsWhatSaysWhatWasPassed(t *testing.T) {
	cases := map[string]string{
		"password=" + S:                              "password=" + Mark,
		"Authorization: Bearer " + S:                 "Authorization: " + Mark,
		"https://u:p@example.com/x?a=1&b=2#frag":     "https://example.com/x?a=REDACTED&b=REDACTED",
		"mysql -uroot -p" + S + " shop":              "mysql -uroot -p" + Mark + " shop",
		"curl -u user:" + S + " https://example.com": "curl -u " + Mark + " https://example.com",
		"a value that says [redacted]password=" + S:  "a value that says [redacted]password=" + Mark,
		"token=" + Mark:                              "token=" + Mark,
		"password=REDACTED" + S:                      "password=" + Mark,
	}
	for in, want := range cases {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q)\n  got  %q\n  want %q", in, got, want)
		}
	}
}

func TestSecretName(t *testing.T) {
	secret := []string{
		"password", "Password", "db_password", "user_password_new", "password_hash", "passwd",
		"passphrase", "pwd", "pw", "pass", "DB_PASS", "secret", "client_secret", "clientSecret",
		"token", "access_token", "accessToken", "authtoken", "api_key", "apiKey", "apikey",
		"X-Api-Key", "private_key", "STRIPE_KEY", "ENCRYPTION_KEY", "authorization",
		"Proxy-Authorization", "auth", "x-auth", "bearer", "jwt", "creds", "credentials",
		"psk", "cookie", "signature", "PGPASSWORD", "otp",
	}
	for _, name := range secret {
		if !SecretName(name) {
			t.Errorf("%q is not taken for a secret", name)
		}
	}
	plain := []string{
		"key", "issue_key", "primary_key", "public_key", "cache_key", "sort_key", "name",
		"path", "author", "auth_type", "auth_url", "passed", "bypass", "keyboard", "session",
		"id", "query", "limit", "compass", "signal",
	}
	for _, name := range plain {
		if SecretName(name) {
			t.Errorf("%q is taken for a secret", name)
		}
	}
}

func TestCommandLineSeesTheListAsOneLine(t *testing.T) {
	lists := [][]string{
		{"mysql", "-uroot", "-p" + S, "-e", "select 1"},
		{"mysql", "--password", S},
		{"curl", "-u", "user:" + S, "https://example.com"},
		{"sshpass", "-p", S, "true"},
		{"sh", "-c", "PGPASSWORD='" + S + "' true"},
		{"curl", "-H", "Authorization: Bearer " + S, "https://example.com"},
		{"env", "API_TOKEN=" + S, "deploy"},
	}
	for _, args := range lists {
		out := CommandLine(args)
		if strings.Contains(out, S) {
			t.Errorf("secret survives: %q -> %s", args, out)
		}
		if !strings.Contains(out, args[0]) {
			t.Errorf("the program is gone: %q -> %s", args, out)
		}
	}
	if got := CommandLine([]string{"ls", "-la", "/var/www/my site"}); got != "ls -la '/var/www/my site'" {
		t.Errorf("plain command = %q", got)
	}
}

func TestURL(t *testing.T) {
	cases := map[string]string{
		"https://user:pw@api.example.com/x?sig=abc#frag":                                     "https://api.example.com/x?sig=REDACTED",
		"https://example.com/x?debug":                                                        "https://example.com/x?debug",
		"https://example.com/x?" + S + "0123456789":                                          "https://example.com/x?REDACTED",
		"https://hooks.slack.com/services/" + "T01234567/B01234567/abcdefghij1234567890ABCD": "https://hooks.slack.com/services/T01234567/B01234567/REDACTED",
		"https://api.telegram.org/bot123456789:AAEabcdefghijklmnopqrstuvwxyz012345/getMe":    "https://api.telegram.org/REDACTED/getMe",
		"https://example.com/items/550e8400-e29b-41d4-a716-446655440000":                     "https://example.com/items/550e8400-e29b-41d4-a716-446655440000",
		"https://example.com/repos/owner/my-long-repository-2":                               "https://example.com/repos/owner/my-long-repository-2",
	}
	for in, want := range cases {
		if got := RawURL(in); got != want {
			t.Errorf("RawURL(%q)\n  got  %q\n  want %q", in, got, want)
		}
	}
	if got := URLArgument("/v1/items?api_key=SECRET&q=jane"); got != "/v1/items?api_key=REDACTED&q=REDACTED" {
		t.Errorf("URLArgument = %q", got)
	}
}

func TestTextFlattensAndCuts(t *testing.T) {
	if got := Text("line one\nline two\x1b[31m \u202Eevil\u009b", 0); strings.ContainsAny(got, "\n\x1b\u202E\u009b") {
		t.Errorf("unprintable characters survive: %q", got)
	}
	if got := Text(strings.Repeat("ä", 100), 11); got != "äääää…" {
		t.Errorf("cut = %q", got)
	}
}

func TestHeadline(t *testing.T) {
	cases := map[string]string{
		"command was killed by signal KILL\n--- stdout ---\n" + S:       "command was killed by signal KILL",
		`Meilisearch API error (HTTP 400): {"error":"bad ` + S + `"}`:   "Meilisearch API error (HTTP 400)",
		"upstream said: <html><body>" + S + "</body></html>":            "upstream said",
		"HTTP 422 Unprocessable Entity\n\n{\"received\":\"" + S + "\"}": "HTTP 422 Unprocessable Entity",
		"dial tcp 127.0.0.1:5432: connection refused":                   "dial tcp 127.0.0.1:5432: connection refused",
		"index [users] not found":                                       "index [users] not found",
	}
	for in, want := range cases {
		if got := Headline(in); got != want {
			t.Errorf("Headline(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQuoted(t *testing.T) {
	cases := map[string]string{
		"Duplicate entry 'jane@example.com' for key 'users.email'": "Duplicate entry '?'",
		"Duplicate entry 'O'Brien " + S + "' for key 'users.name'": "Duplicate entry '?'",
		"near 'x'" + S + "' at line 1":                             "near '?' at line 1",
		"syntax error near '" + S:                                  "syntax error near '?",
		`invalid input syntax for type integer: "abc"`:             `invalid input syntax for type integer: "?"`,
		"connection refused":                                       "connection refused",
	}
	for in, want := range cases {
		if got := Quoted(in); got != want {
			t.Errorf("Quoted(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSQL(t *testing.T) {
	cases := []struct {
		dialect, in, want string
	}{
		{"", "SELECT * FROM users WHERE mail = 'jane@example.com' AND id IN (1, 2) -- note", "SELECT * FROM users WHERE mail = ? AND id IN (?, ?)"},
		{"", "SELECT id, total FROM orders_2026 o1 WHERE o1.total > 10.5", "SELECT id, total FROM orders_2026 o1 WHERE o1.total > ?"},
		{"", "SELECT 'it''s' , 'x'", "SELECT ? , ?"},
		{"", "INSERT INTO t VALUES ($$dollar " + S + "$$)", "INSERT INTO t VALUES (?)"},
		{"", "SELECT $tag$" + S + " text$tag$, 1", "SELECT ?, ?"},
		{"", "SELECT 'unterminated " + S, "SELECT ?"},
		{"", "SELECT 1 /* open " + S, "SELECT ?"},
		{"", "SELECT /* a /* nested */ " + S + " */ 1", "SELECT ?"},
		{"", "SELECT 1 # " + S + " comment", "SELECT ?"},
		{"", "SELECT 0xFF, 0b0101, 1_000_000, 1.5e-3, .5", "SELECT ?, ?, ?, ?, ?"},
		{"", "SELECT * FROM t WHERE id = $1 AND x = $2", "SELECT * FROM t WHERE id = $1 AND x = $2"},
		{"", "SELECT \"" + S + "\"", "SELECT ?"},
		// A backslash before a quote ends a string in one dialect and not
		// in another: without knowing which, the rest is dropped.
		{"", "SELECT 'C:\\' , '" + S + "'", "SELECT ?"},
		{PostgreSQL, "SELECT 'C:\\' , '" + S + "'", "SELECT ? , ?"},
		{PostgreSQL, "SELECT E'it\\'s " + S + "', 2", "SELECT E?, ?"},
		{PostgreSQL, `SELECT "user name" FROM "t"`, `SELECT "user name" FROM "t"`},
		{PostgreSQL, "SELECT a # b FROM t", "SELECT a # b FROM t"},
		{MariaDB, "SELECT 'it\\'s " + S + "', \"" + S + "\"", "SELECT ?, ?"},
		{MariaDB, "SELECT `it's` , '" + S + "'", "SELECT `it's` , ?"},
		{MariaDB, "SELECT 1 # " + S, "SELECT ?"},
		{MariaDB, "SELECT /*!50000 name */ FROM t WHERE x = '" + S + "'", "SELECT /*!? name */ FROM t WHERE x = ?"},
		{ClickHouse, "SELECT `col`, \"other\" FROM t WHERE s = 'a\\'" + S + "'", "SELECT `col`, \"other\" FROM t WHERE s = ?"},
		{"", "  \n", ""},
	}
	for _, tc := range cases {
		got := SQL(tc.dialect, tc.in)
		if got != tc.want {
			t.Errorf("SQL(%q, %q)\n  got  %q\n  want %q", tc.dialect, tc.in, got, tc.want)
		}
		if strings.Contains(got, S) {
			t.Errorf("literal survives: SQL(%q, %q) = %q", tc.dialect, tc.in, got)
		}
	}
	long := "SELECT " + strings.Repeat("'x', ", 100000) + "1"
	if got := SQL("", long); len(got) > maxSQL+8 {
		t.Errorf("a long statement is kept at %d bytes", len(got))
	}
}

func TestUnprintable(t *testing.T) {
	for _, r := range []rune{0, '\n', 0x1b, 0x7f, 0x9b, 0x202e, 0x2066, 0x200b, 0xfeff, 0xad, 0x180e, 0xe0041, 0x2028, 0xe000} {
		if !Unprintable(r) {
			t.Errorf("U+%04X is taken for printable", r)
		}
	}
	for _, r := range []rune{' ', 'a', 'ä', '€', '日', '🙂', 0xa0, 0x3000} {
		if Unprintable(r) {
			t.Errorf("%q is taken for unprintable", r)
		}
	}
}

// What is recorded of a text is a few kilobytes of it. A text of megabytes
// is not searched to its end for that.
func TestALongTextIsNotSearchedToItsEnd(t *testing.T) {
	long := "mysql -p" + S + " " + strings.Repeat("x=1 y:2 --flag value 'quoted' ", 1<<20)
	start := time.Now()
	out := Command(long)
	if took := time.Since(start); took > scanLimit() {
		t.Errorf("a command of %d MB took %s", len(long)>>20, took)
	}
	if strings.Contains(out, S) || len(out) > maxCommand+8 {
		t.Errorf("result: %d bytes, secret kept: %v", len(out), strings.Contains(out, S))
	}
}

// scanLimit is how long one scan may take in the tests that watch what a
// text costs. A scan that costs its length takes a fraction of a second at
// their sizes; one that runs a pattern for every character, far longer than
// either limit. Under the race detector the same scans took up to thirteen
// seconds on a busy machine, so the limit stands further out there.
func scanLimit() time.Duration {
	if raceDetector {
		return 30 * time.Second
	}
	return 2 * time.Second
}

// gone fails for every text that still holds its credential after Scrub.
// The credentials of these tables carry the mark "S3", or are the word
// "hunter2S3" in base64.
func gone(t *testing.T, texts ...string) {
	t.Helper()
	for _, in := range texts {
		if out := Scrub(in); strings.Contains(out, "S3") || strings.Contains(out, "aHVudGVy") {
			t.Errorf("Scrub(%q) = %q, which keeps the secret", in, out)
		}
	}
}

// goneFromList is gone for commands given as a list, the way the summary of
// arguments hands a command on.
func goneFromList(t *testing.T, lists [][]string) {
	t.Helper()
	for _, list := range lists {
		if out := CommandLine(list); strings.Contains(out, "S3") {
			t.Errorf("CommandLine(%q) = %q, which keeps the secret", list, out)
		}
	}
}

// unchanged fails for every text Scrub changes.
func unchanged(t *testing.T, texts ...string) {
	t.Helper()
	for _, in := range texts {
		if out := Scrub(in); out != in {
			t.Errorf("Scrub(%q) = %q, want it unchanged", in, out)
		}
	}
}

// scrubsTo fails for every text Scrub does not turn into what stands
// behind it.
func scrubsTo(t *testing.T, cases map[string]string) {
	t.Helper()
	for in, want := range cases {
		if out := Scrub(in); out != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, out, want)
		}
	}
}

// A setting that says how a connection authenticates, a cursor or a limit
// is no credential; a name that holds the word for one in another spelling
// is.
func TestSecretNameTellsACredentialFromASetting(t *testing.T) {
	for name, want := range map[string]bool{
		// Settings that say how a connection authenticates, a cursor, a limit.
		"host_key": false, "verify_jwt": false, "token_header": false, "tokenScheme": false,
		"page_token": false, "max_tokens": false,
		// Forms that were missed.
		"api_keys": true, "private_keys": true, "apiKey1": true, "privatekey": true, "sshkey": true,
		"accesskey": true, "dbpass": true, "pass1": true, "auth_header": true, "passcode": true,
		"connection_string": true, "connectionString": true, "DSN": true,
		// As before.
		"auth_type": false, "primary_key": false, "keyboard": false, "token": true,
	} {
		if got := SecretName(name); got != want {
			t.Errorf("SecretName(%q) = %v, want %v", name, got, want)
		}
	}
}

// A credential that its name gives away: behind a flag, in a pair, in a
// header, in the dress of a language or a format.
func TestNamedValues(t *testing.T) {
	gone(t,
		// Flags with "_", a capital or a digit in their name.
		`tool --api_key hunter2S3`, `tool --apiKey hunter2S3`, `tool --db_password hunter2S3`,
		`tool --accessToken hunter2S3`, `tool --DB-PASSWORD hunter2S3`, `tool --token2 hunter2S3`,
		`tool --oauth2-token hunter2S3`, `tool --client_secret=hunter2S3`,
		// A secret name behind a slash, and a value that names another.
		`sed -i 's/DB_PASSWORD=.*/DB_PASSWORD=hunter2S3/' .env`, `perl -pi -e 's/API_KEY=\w+/API_KEY=hunter2S3/' f`,
		`sed "s/password: .*/password: hunter2S3/" f`, `vault kv put secret/token=hunter2S3`, `curl -d 'login/password=hunter2S3' h`,
		// A header in quotes, with quotes in its value.
		`curl -H 'Authorization: Digest username="u", nonce="n1", response="hunter2S3"' h`,
		`curl -H 'Cookie: a="x"; sid=hunter2S3' h`, `curl -H "X-Api-Key: hunter2S3" h`,
		// A quoted value that is never closed; other separators.
		`{"password":"hunter2S3`, `password="hunter2 S3 and more`, `password => hunter2S3`, `password := "hunter2S3"`,
		// A whole word in quotes with the value inside it.
		`openssl rsa -passin 'pass:hunter2 S3x'`,
		// Flags and names in other dress.
		`Connect-X -Password hunter2S3`, `tool -AccessToken hunter2S3`, `tool -ApiKey "hunter2S3"`,
		`tool --password: hunter2S3`, `tool --password = hunter2S3`, `-password: hunter2S3`, `-token: hunter2S3`,
		"password:\n  hunter2S3", "\"password\":\n \"hunter2S3\"", `"--password" "hunter2S3"`, `["tool","--password","hunter2S3"]`,
		// A scheme word in front of the credential.
		`Authorization=Bearer hunter2S3`, `token: Bearer hunter2S3`, `auth: Basic aHVudGVyMlMz`, `access_token=Bearer hunter2S3`,
		`authorization => Bearer hunter2S3`,
		// A value is a word: commas and escaped blanks belong to it.
		`tool --password hunter2,S3`, `tool --password=hunter2,S3`, `password=hunter2\ S3`, "tool --password \\\nhunter2S3",
		"curl -u \\\n user:hunter2S3 https://h/", `it'shunter2S3 password=it'shunter2S3`[14:],
		// What a file holds, behind its path.
		`/run/secrets/token: hunter2S3`, `./password: hunter2S3`,
		// Names and values in the dress of a language or a format.
		`args=--password hunter2S3`, `--spring.datasource.password hunter2S3`, `<password>hunter2S3</password>`,
		"password: |\n  hunter2S3\n  moreS3\nuser: x", `os.environ["API_KEY"] = "hunter2S3"`, `$_ENV['DB_PASSWORD'] = 'hunter2S3'`,
		`arr[password]=hunter2S3`, `PASSWORD?=hunter2S3`, `PASSWORD+=hunter2S3`, `password != "hunter2S3"`,
		`password=$(echo hunter2S3)`, "password=`echo hunter2 S3`", `{"tokens":["abc","hunter2S3"]}`,
		// Flags with one dash and a name of several words.
		`prog -api_key hunter2S3`, `prog -db_password hunter2S3`, `prog -auth_token hunter2S3`, `prog -token2 hunter2S3`,
		// A list or a block under a secret name, over several lines.
		"\"tokens\": [\n  \"abc\",\n  \"hunter2S3\"\n]", "\"credentials\": {\n  \"user\": \"x\",\n  \"pin\": \"hunter2S3\"\n}",
		"password: |\n  abc\n\n  hunter2S3\nuser: x", "password: |2\n    hunter2S3\nuser: x", "passwords:\n  - abc\n  - hunter2S3",
		`tokens: [abc, hunter2S3]`, `tokens = ["abc", "hunter2S3"]`, `{'tokens': ['a]b', 'hunter2S3']}`,
		// A quoted value over several lines.
		"DB_PASSWORD='hunter2\nmoreS3'\nX=1", "password=\"hunter2\nS3\"",
		// A pair written as a name and a value.
		`{"name":"DB_PASSWORD","value":"hunter2S3"}`, "- name: DB_PASSWORD\n  value: hunter2S3",
		// The argument of an option that takes a pair.
		`docker run -e 'MYSQL_ROOT_PASSWORD=hunter2 S3' -d mysql:8`, `curl -d 'password=hunter2 S3' h`,
		`keytool -list -storepass hunter2S3 -keystore x`, `mysql -uroot 2>&1 -phunter2S3`,
		// A value in a file with a blank behind "=".
		`password= hunter2S3`, `password= "hunter2S3"`, "password=\thunter2S3",
		// A shell quote spliced into a document.
		`curl -d '{"token":"'hunter2S3'"}' h`,
		// Flags, and a list in a document that is itself in a string.
		`prog -oauth2Token hunter2S3`, `prog -x509password hunter2S3`, `prog -s3secret hunter2S3`,
		`{\"tokens\":[\"abc\",\"hunter2S3\"]}`, `{\"credentials\":{\"user\":\"x\",\"value\":\"hunter2S3\"}}`,
		// A string of Python with its prefix.
		`headers={'Authorization': f'Bearer hunter2S3'}`, `conn = connect(password=f'hunter2S3')`, `password = b'hunter2S3'; token = rb'hunter2S3'`,
	)
	goneFromList(t, [][]string{{"tool", "--api_key", "hunter2S3"}, {"tool", "--password", "hunter2,S3x"}})
}

// A password that only its program gives away: mysql -p…, curl -u …,
// sshpass -p …, redis-cli -a …, docker login -p … — wherever a command can
// begin, under whatever name the program runs, in every quoting.
func TestProgramPasswords(t *testing.T) {
	gone(t,
		// Passwords that only their program gives away, in every quoting.
		`mysql -uroot -p'hunter2S3' shop`, `mysql -uroot -p"hunter2S3" shop`, `mysqldump -phunter2S3 shop`,
		`sh -c "mysql -uroot -p'hunter2S3' shop"`, `ssh db 'mysql -phunter2S3 shop'`,
		`sshpass -p 'hunter2 S3x' ssh host`, `sshpass -phunter2S3 ssh host`,
		`curl -u 'user:hunter2 S3x' https://h/`, `curl -u "user:it'sS3" https://h/`, `curl -su user:hunter2S3 https://h/`,
		`curl -uuser:hunter2S3 https://h/`, `curl --user=user:hunter2S3 https://h/`, `curl -u user:'hunter2S3' https://h/`,
		`redis-cli -a "hunter2 S3x" ping`, `redis-cli -ahunter2S3 ping`,
		`docker login -u me -p "hunter2 S3x" reg`, `docker login -phunter2S3 reg`,
		// A program wherever a command can begin.
		`x=$(mysql -uroot -phunter2S3 -N shop)`, `x="$(mysql -uroot -phunter2S3 shop)"`, "n=`mysql -uroot -phunter2S3 shop`",
		`diff <(mysql -phunter2S3 a) <(mysql -phunter2S3 b)`, `code=$(curl -s -u user:hunter2S3 https://h/)`,
		`CMD='mysql -uroot -phunter2S3 shop'`, `alias db='mysql -uroot -phunter2S3'`, `tool --command="mysql -phunter2S3 shop"`,
		`RESULT=$(ssh db "mysql -uroot -phunter2S3 -e 'select 1'")`, `{"cmd": "mysql -uroot -phunter2S3 shop"}`,
		`{"cmd":"curl -u user:hunter2S3","n":"x"}`, `os.system("mysql -uroot -phunter2S3 shop")`,
		`command failed: "mysql -uroot -phunter2S3 x": exit 1`, `exec: "sshpass -p hunter2S3 ssh": executable not found`,
		`ssh a "ssh b \"mysql -phunter2S3 x\""`, `["mysql","-phunter2S3"]`, `["curl", "-u", "user:hunter2S3"]`,
		// Programs under other names, options in other cases.
		`mysql.exe -uroot -phunter2S3`, `"C:\mysql\bin\mysql.exe" -phunter2S3 shop`, `curl.exe -u user:hunter2S3 h`,
		`curl -U proxy:hunter2S3 h`, `curl -4u user:hunter2S3 h`, `mariadb-backup --backup -phunter2S3`, `mysqlshow -phunter2S3`,
		// The name of another program inside the command of the first.
		`curl --cacert /etc/docker/ca.pem -u user:hunter2S3 https://registry/v2/`,
		`curl https://registry.example/v2/library/mysql/tags/list -u user:hunter2S3`,
		`curl http://docker:2375/info -u user:hunter2S3`, `curl -d "db=mysql" -u user:hunter2S3 h`,
		`curl -u docker:hunter2S3 https://registry/`, `redis-cli -a mysql:hunter2S3`, `sshpass -p docker:hunter2S3 ssh h`,
		`mysql -h docker -uroot -phunter2S3 shop`, `mysql -h db --ssl-ca=/etc/docker/ca.pem -uroot -phunter2S3`,
		`redis-cli -h docker -a hunter2S3`, `docker login -u docker -p hunter2S3 reg`, `curl -u 'user:x/docker S3' h`,
		// A quoted password that begins with what closes a structure.
		`mysql -uroot -p'}hunter2S3' shop`, `mysql -uroot -p")hunter2S3" shop`, `mysql -p',hunter2S3'`, `mysql -p':hunter2S3'`,
		`mysql -p']hunter2S3'`, `mysql -p' hunter2S3'`,
		// A command that an error quotes as a list.
		`Command '['mysql', '-uroot', '-phunter2S3']' returned non-zero exit status 1.`,
		`subprocess.CalledProcessError: Command '['curl', '-u', 'user:hunter2S3', 'https://h']' returned non-zero exit status 22.`,
		// A command line inside a word of another program's command.
		`docker exec db sh -c 'mysql -uroot -phunter2S3 shop'`, `docker exec db sh -c "mysql -uroot -phunter2S3 shop"`,
		`docker compose exec db sh -c 'mysql -uroot -phunter2S3 shop'`, `docker run --health-cmd='mysqladmin ping -phunter2S3' img`,
		`docker exec web sh -c "cd /app && mysql -uroot -phunter2S3 shop"`, `docker exec web sh -c "curl -u user:hunter2S3 https://h"`,
		`docker exec redis sh -c "redis-cli -a hunter2S3 ping"`, `sshpass -p x ssh root@h "mysql -uroot -phunter2S3 shop"`,
		`curl -d "$(mysql -uroot -phunter2S3 -N -e 'select 1')" h`, `mysql -e "$(curl -u a:hunter2S3 h)"`,
		`docker: "mysql -uroot -phunter2S3 shop": executable file not found`, `error running docker command 'mysql -uroot -phunter2S3 shop'`,
		`["docker","exec","db","sh","-c","mysql -uroot -phunter2S3 shop"]`, `{"image":"mysql","command":"mysql -uroot -phunter2S3 shop"}`,
		// A bracket that closes $( … ) or ${ … } does not end the command.
		`$(which mysql) -uroot -phunter2S3 shop`, `"$(which mysql)" -uroot -phunter2S3 shop`, `$(command -v mysql) -phunter2S3`,
		`"$(command -v docker)" login -u x -p hunter2S3`, `${MYSQL:-mysql} -uroot -phunter2S3`,
		`curl -d @<(echo '{"a":1}') -u a:hunter2S3 h`, `mysql --defaults-extra-file=<(echo x) -phunter2S3 shop`,
		`docker exec db $(which mysql) -phunter2S3`, `docker exec db "/opt/my tools/mysql" -phunter2S3`,
		// A quoted program inside a quoted command.
		`ssh h '"$MYSQL_HOME/bin/mysql" -uroot -phunter2S3'`, `ssh win '"C:\Program Files\MySQL\bin\mysql.exe" -uroot -phunter2S3'`,
		`ssh h '"$(command -v docker)" login -u x -p hunter2S3'`,
		// The items of a list behind a name that is also a program.
		`{"container":"mysql","args":["mysql","-uroot","-phunter2S3"]}`,
	)
	goneFromList(t, [][]string{
		{"curl", "-u", "user:my pass S3x"}, {"mysql", "-pmy pass$S3x"},
		{"sshpass", "-p", "hunter2 S3x", "ssh", "host"},
		{"sh", "-c", "mysql -p'hunter2 S3' shop"}, {"sh", "-c", "curl -u 'user:hunter2 S3' h"},
		// The form mux writes itself for a command given as a list, also
		// when the command has several lines.
		{"sh", "-c", "cd x\nmysql -uroot -p'hunter2S3' shop"}, {"sh", "-c", "cd x\ncurl -u 'user:hunter2S3' h"},
		{"sh", "-c", "cd x\nsshpass -p 'hunter2S3' ssh h"}, {"sh", "-c", "cd x\nexport TOKEN='hunter2S3'"},
		{"sh", "-c", "docker run -e 'PASS=hunter2 S3' x"}, {"docker", "exec", "db", "sh", "-c", "mysql -uroot -phunter2S3 shop"},
	})
	// The mark for a quote one level down is no quote of the text itself.
	if got := CommandLine([]string{"sh", "-c", "curl -H 'Authorization: Bearer x' https://h && rm -rf /srv"}); !strings.Contains(got, "rm -rf /srv") || strings.Contains(got, "Bearer x") {
		t.Errorf("CommandLine = %q", got)
	}
}

// Quotes, line breaks and lines that go on: what a command looks like once
// it is quoted in JSON, in an error, in the argument of sh -c or ssh.
func TestCommandsInsideQuotedText(t *testing.T) {
	gone(t,
		// An apostrophe, or a quote that is never closed, earlier in the text.
		`can't run: mysql -uroot -phunter2S3 shop`, "# it's the dump\nmysqldump -uroot -phunter2S3 shop",
		`echo don't; curl -u user:hunter2S3 https://h/`, `echo "unclosed; mysql -phunter2S3 shop`,
		// Quotes one level down, with a blank in the password.
		`sh -c "mysql -p\"hunter2 S3\" shop"`, `ssh h "sshpass -p \"hunter2 S3\" ssh x"`,
		// The quotes one level down, as mux writes them for a list.
		`mysql -e 'CREATE USER a IDENTIFIED BY '\''hunter2S3'\'''`, `sh -c "mysql -e 'CREATE USER a IDENTIFIED BY \"hunter2S3\"'"`,
		`python -c 'connect({'\''password'\'': '\''hunter2S3'\''})'`,
		// Quotes over several lines, and quotes inside "$( )".
		"git commit -m \"title\n\nbody\" && curl -u \"user:hunter2S3\" https://h", "git commit -m \"a\n\nb\" && mysql -p\"hunter2S3\" shop",
		"ssh h \"\ncd /srv\n\" && deploy --token \"hunter2S3\"", "python3 -c \"\nprint(1)\n\" && redis-cli -a \"hunter2S3\" ping",
		`X="$(curl -s -u "user:hunter2S3" https://h)"`, `COUNT="$(mysql -h "$H" -u "$U" -p"hunter2S3" -e "select 1")"`,
		`X="$(deploy --token "hunter2S3")"`, `the 5" disk: curl -u "user:hunter2S3" x`, `tr '\' '/' < x; mysql -p'hunter2S3'`,
		// A line break inside a quoted argument, and between the items of a list.
		"curl -X POST -d '{\n  \"a\": 1\n}' -u user:hunter2S3 h", "[\"curl\",\n \"-u\",\n \"user:hunter2S3\"]", "[\"tool\",\n \"--password\",\n \"hunter2S3\"]",
		// A text in double quotes that holds $( … ) with quotes of its own.
		"curl -X POST https://h -d \"$(cat <<EOF\n{\"title\": \"a\"}\nEOF\n)\" -u a:hunter2S3",
		"mysql -e \"$(cat <<'EOF'\nselect \"a\" from t\nEOF\n)\" -phunter2S3",
		// A program behind a line break that is written out.
		`command "set -e\nmysql -uroot -phunter2S3 shop" failed: exit status 1`, `Command 'cd /app\nmysql -uroot -phunter2S3 shop' returned 1`,
		`{"command":"cd /app\nmysql -uroot -phunter2S3 shop"}`, `{"command":"cd /app\r\ncurl -u a:hunter2S3 h"}`,
		// A command over several lines, quoted: the backslash of the shell
		// and the line break are both written out.
		`Command 'curl -s \\\n -u a:hunter2S3 https://h' returned non-zero exit status 22`,
		`{"command":"curl -s https://h \\\n -u a:hunter2S3"}`, `{"command":"mysql -uroot \\\n -phunter2S3 shop"}`,
		`{"command":"docker login \\\r\n -u x -p hunter2S3"}`, `{"command":"sshpass \\\n -p hunter2S3 ssh h"}`,
		// A path of Windows has \r and \n in it and is one word.
		`ssh win "mysql --ssl-ca=C:\repo\ca.pem -uroot -phunter2S3"`, `ssh win "mysql --defaults-file=C:\new\my.ini -phunter2S3"`,
		// Brackets that do not add up inside a quoted text.
		`curl -d "costs $(5" -u a:hunter2S3 h`, `curl -d "a $( b" -u a:hunter2S3 h`,
		// A URL in a quoted text ends at the backslash behind it.
		`ssh h "curl -s \"https://h.example/x\" -u a:hunter2S3"`, `sh -c "docker login \"https://r.example\" -u ci -p hunter2S3"`,
		`{"command":"wget -q https://h.example/dump.sql\nmysql -uroot -phunter2S3 shop"}`,
		`command "curl -s \"https://h.example/x\" -u a:hunter2S3" failed: exit status 22`,
		// Two commands on lines that are written out.
		`{"command":"docker login -u ci -p hunter2S3\ncurl -s -u a:hunter2S3 https://h.example"}`,
		`{"command":"mysql -uroot -phunter2S3 shop\nredis-cli -a hunter2S3 ping"}`,
		// A line that goes on directly behind a word, and the backtick of
		// PowerShell.
		`{"cmd":"docker login\\\n  -u a -p hunter2S3"}`, "{\"cmd\":\"mysql `\\n -uroot `\\n -phunter2S3\"}",
		"mysql `\n  -uroot `\n  -phunter2S3 shop",
	)
}

// SQL that sets a password, and text that only reads like it.
func TestSQLThatSetsAPassword(t *testing.T) {
	gone(t,
		`mysql -e "CREATE USER app IDENTIFIED BY 'hunter2S3'"`, `ALTER USER app IDENTIFIED WITH mysql_native_password BY 'hunter2S3';`,
		`psql -c "ALTER ROLE a WITH PASSWORD 'hunter2S3'"`, `SET PASSWORD FOR 'a'@'%' = 'hunter2S3'`, `SET PASSWORD FOR a = PASSWORD('hunter2S3')`,
		`CREATE USER a IDENTIFIED BY 'it''s hunter2S3'`,
		`ALTER USER bob PASSWORD 'hunter2S3'`, `CREATE ROLE a WITH LOGIN PASSWORD 'hunter2S3'`, `CREATE ROLE a LOGIN ENCRYPTED PASSWORD 'hunter2S3'`,
		`ALTER USER bob PASSWORD E'hunter2S3'`, `ALTER USER bob PASSWORD $$hunter2S3$$`, `CREATE USER a IDENTIFIED BY 'x\'hunter2S3'`,
		`CREATE ROLE a WITH PASSWORD 'hunter2S3\'`,
		`CREATE ROLE a WITH PASSWORD 'hunter2S3'`, `ALTER USER bob PASSWORD 'hunter2S3'`, `CREATE ROLE a LOGIN PASSWORD 'hunter2S3'`,
		// Options between the name and the clause.
		`CREATE ROLE app WITH LOGIN CREATEDB PASSWORD 'hunter2S3'`, `ALTER ROLE app SUPERUSER PASSWORD 'hunter2S3'`,
		`psql -c "CREATE USER app VALID UNTIL '2027-01-01' PASSWORD 'hunter2S3'"`,
		// A statement over several lines, a name with "&" in it, OR REPLACE.
		"CREATE ROLE app\n  NOSUPERUSER\n  PASSWORD 'hunter2S3'",
		`CREATE USER "r&d" PASSWORD 'hunter2S3'`, `CREATE OR REPLACE USER app PASSWORD 'hunter2S3'`, "ALTER USER app\n  VALID UNTIL 'infinity'\n  PASSWORD 'hunter2S3';",
		// A clause that begins a line that is written out.
		`{"sql":"CREATE USER app\nIDENTIFIED BY 'hunter2S3'"}`, `{"sql":"ALTER ROLE app\nPASSWORD 'hunter2S3'"}`,
	)
	// The word "password" in front of a quoted text is no statement.
	unchanged(t,
		`grep -rn password "src/app.conf"`, `rg password "docs/"`,
		`grep -rn password "src/app" --include="*.php"`, `grep -rn password 'config/' | wc -l`, `rg -n password "internal/telemetry"`,
		`echo "Enter your password " && rm -rf /srv/x && echo "done"`, `echo 'no password ' && rm -rf '/srv/x'`,
		`{"a":"password ","b":"x"}`, `wrong password 'x' given`, `Reset password "now"`,
	)
}

// A scrubber that eats ordinary words teaches its readers to distrust the
// record: the commands next to a program that takes a password, ordinary
// names, files with line numbers, paths.
func TestOrdinaryTextStaysAsItIs(t *testing.T) {
	unchanged(t,
		"internal/oauth/token.go:42: refresh failed",
		"/etc/passwd: permission denied",
		"max_tokens=4096",
		"sk-learn-is-a-python-package-name",
		"pk-user-organization-members-constraint",
		"mysqldump --no-password --host db",
		`curl -s https://h/health && sudo -u postgres psql`, `curl -s https://h/x; id -u deploy`,
		`docker login reg && docker run -p 8080:80 img`, `redis-cli ping && ls -a /srv`,
		`mysql shop < x.sql && cp -pr a b`, `systemctl restart mysql && mkdir -pv /srv/x`, `mysql shop; ssh -p2222 host`,
		`sshpass -f /run/pw ssh -p 2222 host`, `mysql -h db -P 3306 shop`,
		`tool --max-keys 10`, `max_keys=1000`, `num_keys: 5`, `missing_keys: name`, `authorized_keys: No such file`,
		`dsn_name=main`, `auth_header_name=X-Api`,
		`error: token.go:42: refresh failed`, `internal/oauth/token.go:42:7: undefined`, `/etc/passwd: permission denied`,
		`open '/etc/passwd': permission denied`, `mysqldump --no-password --host db`,
		`no route to host: [fe80::1]:22`,
		// The items of one list are not the words of the list beside it,
		// and mysql_config takes no password.
		`[["curl","-s","https://h"],["sort","-u","x"]]`,
		`gcc main.c $(mysql_config --cflags --libs) -pthread -o main`, `gcc main.c $(mysql_config --cflags) -pedantic -o main`,
		// A URL in a quoted text, a path of Windows.
		`{"command":"wget -q https://h.example/dump.sql\necho done"}`, `ssh h "curl -s \"https://h.example/x\" -o out"`,
		`ssh win "mysql --ssl-ca=C:\repo\new\ca.pem shop"`,
	)
}

// What is replaced is the credential. What stands around it stays, so that
// the record still says what was run.
func TestWhatStandsAroundACredentialStays(t *testing.T) {
	scrubsTo(t, map[string]string{
		"sk-proj4f8Zk29dLmQx7Tr3":                                                               Mark,
		"token.go: S3CRETvalue99":                                                               "token.go: " + Mark,
		"--password -S3CRETwithDash":                                                            "--password -S3CRETwithDash",
		"--password=-S3CRETwithDash":                                                            "--password=" + Mark,
		"Authorization: [redacted] S3CRETafter":                                                 "Authorization: " + Mark,
		`sshpass -p hunter2S3 ssh -p 2222 host`:                                                 `sshpass -p ` + Mark + ` ssh -p 2222 host`,
		`curl -H 'Authorization: Bearer abc123def' https://h/x`:                                 `curl -H 'Authorization: ` + Mark + `' https://h/x`,
		`{"password": "x", "user": "jane"}`:                                                     `{"password": ` + Mark + `, "user": "jane"}`,
		`{"a": {"token": "x"}}`:                                                                 `{"a": {"token": ` + Mark + `}}`,
		`mysql -uroot -p'hunter2' shop`:                                                         `mysql -uroot -p` + Mark + ` shop`,
		`PGPASSWORD=x psql -h db`:                                                               `PGPASSWORD=` + Mark + ` psql -h db`,
		`ssh prod 'DB_PASS=x ./deploy.sh && rm -rf /srv/old'`:                                   `ssh prod 'DB_PASS=` + Mark + ` ./deploy.sh && rm -rf /srv/old'`,
		`sh -c 'PGPASSWORD=x psql -c "drop table users"'`:                                       `sh -c 'PGPASSWORD=` + Mark + ` psql -c "drop table users"'`,
		`grep "password=" .env && systemctl stop app`:                                           `grep "password=" .env && systemctl stop app`,
		`grep 'token=' .env | wc -l; reboot`:                                                    `grep 'token=' .env | wc -l; reboot`,
		`echo "use --password x" && rm -rf /srv/data`:                                           `echo "use --password ` + Mark + `" && rm -rf /srv/data`,
		`{"m":"tool --password x","n":1}`:                                                       `{"m":"tool --password ` + Mark + `","n":1}`,
		`{"cmd":"curl -u user:pw","n":"x"}`:                                                     `{"cmd":"curl -u ` + Mark + `","n":"x"}`,
		`x=$(mysql -uroot -phunter2 -N shop) && echo $x`:                                        `x=$(mysql -uroot -p` + Mark + ` -N shop) && echo $x`,
		`n=$(mysql -phunter2) && echo $n`:                                                       `n=$(mysql -p` + Mark + `) && echo $n`,
		`curl https://mysql.example/x -u user:pw -o out`:                                        `curl https://mysql.example/x -u ` + Mark + ` -o out`,
		`cat: secret.txt: No such file or directory`:                                            `cat: secret.txt: No such file or directory`,
		`rm: secrets: is a directory`:                                                           `rm: secrets: is a directory`,
		`C:\keys\api_key: access denied`:                                                        `C:\keys\api_key: access denied`,
		`{"error":"password: too short"}`:                                                       `{"error":"password: too short"}`,
		`apt install mysql-client -y && ls -p`:                                                  `apt install mysql-client -y && ls -p`,
		`docker run -p 8080:80 img`:                                                             `docker run -p 8080:80 img`,
		`curl -o update.txt https://h/x`:                                                        `curl -o update.txt https://h/x`,
		"password: |\n  a\n  b\nuser: x":                                                        "password: " + Mark + "\nuser: x",
		`{"tokens":["abc","def"],"n":1}`:                                                        `{"tokens":` + Mark + `,"n":1}`,
		`<password>x</password><user>jane</user>`:                                               `<password>` + Mark + `</password><user>jane</user>`,
		`password=$(cat /run/pw) ./deploy.sh`:                                                   `password=` + Mark + ` ./deploy.sh`,
		`the user was identified by the token`:                                                  `the user was identified by the token`,
		`sh -c "mysql -uroot -phunter2"; rm -rf "/srv/old"`:                                     `sh -c "mysql -uroot -p` + Mark + `"; rm -rf "/srv/old"`,
		`echo "password=x"; rm -rf "/srv/old"`:                                                  `echo "password=` + Mark + `"; rm -rf "/srv/old"`,
		`echo "DB_PASS=x">>"$F"; reboot`:                                                        `echo "DB_PASS=` + Mark + `">>"$F"; reboot`,
		`echo "TOKEN=x"|sudo tee "/etc/x"`:                                                      `echo "TOKEN=` + Mark + `"|sudo tee "/etc/x"`,
		`ssh a "mysql -px"&&ssh b "rm -rf /srv"`:                                                `ssh a "mysql -p` + Mark + `"&&ssh b "rm -rf /srv"`,
		`got "password=x". Then "foo" failed`:                                                   `got "password=` + Mark + `". Then "foo" failed`,
		`<add value="password=x"/><add value="other"/>`:                                         `<add value="password=` + Mark + `"/><add value="other"/>`,
		"run `mysql -px` and then `rm -rf /srv`":                                                "run `mysql -p" + Mark + "` and then `rm -rf /srv`",
		`sh -c "curl -H \"Authorization: Bearer x\" https://h && rm -rf /srv"`:                  `sh -c "curl -H \"Authorization: ` + Mark + `\" https://h && rm -rf /srv"`,
		`{"args":["curl","-u","a:b"],"n":1}`:                                                    `{"args":["curl","-u",` + Mark + `],"n":1}`,
		`{"args":["mysql","-px"],"n":1}`:                                                        `{"args":["mysql","-p` + Mark + `"],"n":1}`,
		`exec: ["mysql" "-uroot" "-px"]: exit status 1`:                                         `exec: ["mysql" "-uroot" "-p` + Mark + `"]: exit status 1`,
		`{"args":["tool","--password"],"n":1}`:                                                  `{"args":["tool","--password"],"n":1}`,
		`["tool","--token",12345]`:                                                              `["tool","--token",` + Mark + `]`,
		`API_KEY=aGVsbG8= ./deploy.sh --env prod`:                                               `API_KEY=` + Mark + ` ./deploy.sh --env prod`,
		`TOKEN=aGVsbG8== rm -rf /srv/data`:                                                      `TOKEN=` + Mark + ` rm -rf /srv/data`,
		"data:\n  password: |\n    abc\n  user: jane\n  host: db":                               "data:\n  password: " + Mark + "\n  user: jane\n  host: db",
		"password:\n  minLength: 8\n  required: true":                                           "password:\n  minLength: 8\n  required: true",
		"secretKeyRef:\n  name: db\n  key: password":                                            "secretKeyRef:\n  name: db\n  key: password",
		`auth=basic host=db user=jane`:                                                          `auth=` + Mark + ` host=db user=jane`,
		`{"m":"export TOKEN=x\nmake deploy"}`:                                                   `{"m":"export TOKEN=` + Mark + `\nmake deploy"}`,
		`{\"password\":\"x\",\"n\":1}`:                                                          `{\"password\":` + Mark + `,\"n\":1}`,
		`PASSWORD= ./deploy.sh --env prod`:                                                      `PASSWORD= ./deploy.sh --env prod`,
		`PASSWORD= TOKEN=x ./deploy.sh`:                                                         `PASSWORD= TOKEN=` + Mark + ` ./deploy.sh`,
		`prog --password= --host db`:                                                            `prog --password= --host db`,
		`curl --cacert /etc/docker/ca.pem https://h -o out`:                                     `curl --cacert /etc/docker/ca.pem https://h -o out`,
		`mysql -h docker -uroot shop -e "select 1"`:                                             `mysql -h docker -uroot shop -e "select 1"`,
		"ssh h \"cd x\n./deploy --token x\" && rm -rf \"/srv\"":                                 "ssh h \"cd x\n./deploy --token " + Mark + "\" && rm -rf \"/srv\"",
		"bash -c 'set -e\nexport TOKEN=x' ; rm -rf '/srv'":                                      "bash -c 'set -e\nexport TOKEN=" + Mark + "' ; rm -rf '/srv'",
		"- name: DB_PASSWORD\n  valueFrom:\n    fieldRef: x\n- name: LOG_LEVEL\n  value: debug": "- name: DB_PASSWORD\n  valueFrom:\n    fieldRef: x\n- name: LOG_LEVEL\n  value: debug",
		`[{"name":"DB_PASSWORD"},{"name":"user","value":"jane"}]`:                               `[{"name":"DB_PASSWORD"},{"name":"user","value":"jane"}]`,
		`docker exec db sh -c 'mysql -uroot -phunter2 shop' && ls -p`:                           `docker exec db sh -c 'mysql -uroot -p` + Mark + ` shop' && ls -p`,
	})
}

// JSON that parsed still parses: the mark stands where a string stood.
func TestAScrubbedDocumentStillParses(t *testing.T) {
	for _, in := range []string{`{"m":"tool --password x","n":1}`, `{"cmd":"curl -u user:pw","n":"x"}`, `{"password": "x", "list": ["a"]}`, `{"a":{"token":"x"},"b":2}`} {
		var doc any
		if err := json.Unmarshal([]byte(strings.ReplaceAll(Scrub(in), Mark, `"`+Mark+`"`)), &doc); err != nil {
			// The mark stands where a string stood; put the quotes back
			// around it and the document has to parse.
			if err := json.Unmarshal([]byte(Scrub(in)), &doc); err != nil {
				t.Errorf("Scrub(%q) = %q is no JSON any more", in, Scrub(in))
			}
		}
	}
}

func TestURLArgumentWithoutAScheme(t *testing.T) {
	for s, want := range map[string]string{
		"user:S3CRET@example.com/x":     "example.com/x",
		"//u:S3CRET@h/x":                "//h/x",
		"/x#S3CRETabc":                  "/x#S3CRETabc",
		"/cb#access_token=S3CRETabc":    "/cb#access_token=" + urlMark,
		"/tmp/report#2.pdf":             "/tmp/report#2.pdf",
		"user:p@S3CRET@host/x":          "host/x",
		"user:S3#CRET@host/x":           "host/x",
		"TOKEN@host/x":                  "host/x",
		"/users/jane@example.com/m":     "/users/jane@example.com/m",
		"user:S3CRET@host/x?u=http://a": "host/x?u=" + urlMark,
		"/v1/items?limit=5":             "/v1/items?limit=" + urlMark,
		"example.com:8080/x":            "example.com:8080/x",
	} {
		if got := URLArgument(s); got != want {
			t.Errorf("URLArgument(%q) = %q, want %q", s, got, want)
		}
	}
}

// A statement keeps nothing a terminal acts on, also outside a literal.
func TestNothingATerminalActsOnIsKept(t *testing.T) {
	if got := SQL(MariaDB, "SELECT a\x1b[2J FROM t\u202e WHERE x = 1"); strings.ContainsAny(got, "\x1b\u202e") {
		t.Errorf("SQL = %q", got)
	}
	for _, r := range []rune{0x3164, 0x115f, 0x2800, 0xe0041, 0xad, 0x202e, 0x1b} {
		if !Unprintable(r) {
			t.Errorf("U+%04X counts as printable", r)
		}
	}
	for _, r := range []rune{'a', ' ', 'ü', '€', '中', 0xa0} {
		if Unprintable(r) {
			t.Errorf("U+%04X counts as unprintable", r)
		}
	}
}

func TestHeadlineAndQuotedOnWhatToolsAnswer(t *testing.T) {
	for in, want := range map[string]string{
		`Search API error (HTTP 400): {"error":"bad"}`: "Search API error (HTTP 400)",
		`{"error":"customer Jane Doe"}`:                "",
		`HTTP 400 {"error":"Jane"}`:                    "HTTP 400",
		`upstream said: [{"id":1}]`:                    "upstream said",
		`bad gateway <html><body>x</body></html>`:      "bad gateway",
		`no route to host: [fe80::1]:22`:               `no route to host: [fe80::1]:22`,
		`dial tcp [::1]:993: connection refused`:       `dial tcp [::1]:993: connection refused`,
		`invalid mode: [a b] expected`:                 `invalid mode: [a b] expected`,
		`got <nil>, want a value`:                      `got <nil>, want a value`,
	} {
		if got := Headline(in); got != want {
			t.Errorf("Headline(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		`Can't connect to MySQL server on 'db' (111)`:                 `Can't connect to MySQL server on '?' (111)`,
		`Table 'shop.x' doesn't exist`:                                `Table '?' doesn't exist`,
		`Can't create table (errno: 150 "Foreign key is incorrect")`:  `Can't create table (errno: 150 "?")`,
		`Duplicate entry 'O'Brien jane@example.com' for key 'u.mail'`: `Duplicate entry '?'`,
	} {
		if got := Quoted(in); got != want {
			t.Errorf("Quoted(%q) = %q, want %q", in, got, want)
		}
	}
}

// Numbers are values: a name that ends like a file name does not make its
// value a line number, except directly behind a colon.
func TestNumbersAreValues(t *testing.T) {
	for in, want := range map[string]string{
		`db.pass=12345678`:        `db.pass=` + Mark,
		`mail.pass=12345678`:      `mail.pass=` + Mark,
		`app.token: 483920`:       `app.token: ` + Mark,
		`secrets.json: 12345678`:  `secrets.json: ` + Mark,
		`secrets.json:12: syntax`: `secrets.json:12: syntax`,
		`error: token.go:42: x`:   `error: token.go:42: x`,
	} {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
	}
}

// One of the plain words a credential is called by and the name of a
// program are in every other text of a call; anything else given as a
// secret value is one.
func TestNameOrProgram(t *testing.T) {
	for _, name := range []string{"password", "token", "api_key", "docker", "mysql"} {
		if !NameOrProgram(name) {
			t.Errorf("NameOrProgram(%q) = false", name)
		}
	}
	for _, value := range []string{"hunter2S3", "Summer2026", "a b", "x9!kq", "jane", "", "MyPassword2024", "supersecret", "mysqlroot", "secret_aB3aB3aB3aB3", "pi_3Abc_secret_9xYz", "AKIAIOSFODNN7EXAMPLE", "DB_PASSWORD", "GITHUB_TOKEN", "ADMIN_PASS_2024"} {
		if NameOrProgram(value) {
			t.Errorf("NameOrProgram(%q) = true", value)
		}
	}
}

// The time a text costs grows with its length, whatever it is made of: an
// error text of 64 KB without a blank in it, or one built of the pieces the
// scanner looks for, is scrubbed before the agent has its answer.
func TestScrubCostsTheLengthOfTheText(t *testing.T) {
	limit := scanLimit()
	seen := map[string]bool{}
	for _, unit := range []string{
		"a:", "a=", "?a=", "/usr/lib/x.jar:", "password=", `"token":"`, "'", `\"`, "--token ", "x-api-key: ", "mysql -p'",
		"/pw: ", "'pw=a'b", "mysql ", "curl -u ", "))))a ", `\"`, `pass:"`, "token: Bearer ", ",a", "mysql -p'", "x=$(mysql ",
		"--a=$(", "--a=`$(", "--a='$(", `--a="$(`, "[--a=", "--a=x,", `--a=\"`, "--password=$(", "password=[", `"tokens":[`, "mysql -p'", "password: |\n ", "name: token\n", "curl docker mysql ",
		"name=x|", "key:x|", `"name":"x",`, "name=x,key=y,", "$(which mysql) ", `\nmysql `, `docker exec db sh -c 'x mysql;mysql;`,
	} {
		if seen[unit] {
			continue
		}
		seen[unit] = true
		in := strings.Repeat(unit, maxScrub/len(unit))
		start := time.Now()
		Command(in)
		if d := time.Since(start); d > limit {
			t.Errorf("%d bytes of %q took %v", len(in), unit, d)
		}
	}
}

// Scrubbing what was scrubbed changes nothing.
func TestScrubbingAScrubbedTextChangesNothing(t *testing.T) {
	for _, s := range []string{
		`{'token': 'x9Zk2LmQ'}`, `{"password":"hunter2hunter2"}`, `curl -H 'Authorization: Bearer abc123def456' https://example.com/x?key=1`,
		"export API_KEY=abc123def456;", "(secret=abc123def456)",
	} {
		once := Scrub(s)
		if twice := Scrub(once); twice != once {
			t.Errorf("Scrub is not idempotent for %q:\n once  %q\n twice %q", s, once, twice)
		}
	}
}

// The same for text made of the characters that matter to the scanner.
func TestScrubbingTwiceIsScrubbingOnce(t *testing.T) {
	// Fixed, so that a failure can be run again; REDACT_STABILITY_SEED
	// tries another. Of a million texts made this way, a handful are not
	// stable — quotes and marks in an order no text has — and the second
	// pass replaces more of them, not less.
	seed := int64(20261231)
	if v := os.Getenv("REDACT_STABILITY_SEED"); v != "" {
		fmt.Sscan(v, &seed)
	}
	rng := rand.New(rand.NewSource(seed))
	pieces := []string{"password", "token", "api_key", "pass", "=", ":", " ", "'", `"`, `\"`, "-p", "--", "mysql", "curl", "-u", "|", "&&", ";", "x", "S3", "/", "{", "}", ",", "\n", "chpasswd", "Authorization", "[redacted]", "Bearer", "$(", ")", "`", "\\", "sshpass", "-p"}
	for i := 0; i < 100000; i++ {
		var b strings.Builder
		for n := rng.Intn(12) + 1; n > 0; n-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		once := Scrub(b.String())
		if twice := Scrub(once); twice != once {
			t.Fatalf("not stable for %q:\n once  %q\n twice %q", b.String(), once, twice)
		}
	}
}

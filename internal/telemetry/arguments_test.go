package telemetry

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/redact"
)

func summary(t *testing.T, mode string, args map[string]any, info ToolInfo) map[string]any {
	t.Helper()
	if err := SetArgumentsMode(mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	raw, _ := summarizeArguments(args, info)
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("summary is not a JSON object: %q (%v)", raw, err)
	}
	return out
}

func TestSummaryKeepsWhatSaysWhatTheCallWasAbout(t *testing.T) {
	got := summary(t, ArgumentsSummary, map[string]any{
		"issue":   "DEMO-42",
		"subject": "Offer for the spring campaign",
		"to":      []any{"jane@example.com", "joe@example.com"},
		"limit":   float64(50),
		"dry_run": true,
		"fields":  map[string]any{"State": "Open", "Assignee": "jane"},
		"nothing": nil,
	}, ToolInfo{})

	if got["issue"] != "DEMO-42" || got["subject"] != "Offer for the spring campaign" || got["limit"] != float64(50) || got["dry_run"] != true {
		t.Errorf("scalars = %v", got)
	}
	if to, _ := got["to"].([]any); len(to) != 2 || to[0] != "jane@example.com" {
		t.Errorf("list = %v", got["to"])
	}
	if fields, _ := got["fields"].(map[string]any); fields["State"] != "Open" {
		t.Errorf("object = %v", got["fields"])
	}
	if v, has := got["nothing"]; !has || v != nil {
		t.Errorf("null = %v", v)
	}
}

func TestSummaryNeverHoldsSecretsOrContent(t *testing.T) {
	long := strings.Repeat("Dear Jane, ", 40)
	args := map[string]any{
		// Secrets by name, at any depth, and as whole containers.
		"passphrase":  "correct horse",
		"api_key":     "AKIAIOSFODNN7EXAMPLE",
		"device_code": "GMMhmHCXhWEzkobqIHGG",
		"headers":     map[string]any{"Authorization": "Bearer abc.def.ghi", "X-Tenant": "office"},
		"secrets":     map[string]any{"STRIPE_KEY": "sk_live_abcdefghijklmnop"},
		"options":     map[string]any{"password": "hunter2", "retries": float64(3)},
		// Secrets by declaration.
		"value": "the-secret-of-secret-set",
		// Content by name, however short.
		"body":  "hi",
		"stdin": "sudo-password\n",
		"task":  "log in as admin with the password hunter2",
		// Content by shape: long, or more than one line.
		"remark": long,
		"note_x": "line one\nline two",
		// A credential inside an otherwise harmless value.
		"hint": "use Bearer abcdefghijklmnopqrstuv next time",
	}
	got := summary(t, ArgumentsSummary, args, ToolInfo{SecretArguments: []string{"value"}})
	raw, _ := json.Marshal(got)

	for _, leak := range []string{"correct horse", "AKIAIOSFODNN7EXAMPLE", "GMMhmHCXhWEzkobqIHGG", "abc.def.ghi", "office",
		"sk_live_abcdefghijklmnop", "hunter2", "the-secret-of-secret-set", "sudo-password", "Dear Jane", "line two", "abcdefghijklmnopqrstuv"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("summary holds %q: %s", leak, raw)
		}
	}
	for name, want := range map[string]any{
		"passphrase": redact.Mark, "api_key": redact.Mark, "device_code": redact.Mark, "headers": redact.Mark,
		"secrets": redact.Mark, "value": redact.Mark,
		"body": "(2 characters)", "stdin": "(14 characters)", "note_x": "(17 characters)",
	} {
		if got[name] != want {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
	if opts, _ := got["options"].(map[string]any); opts["password"] != redact.Mark || opts["retries"] != float64(3) {
		t.Errorf("nested = %v", got["options"])
	}
	if got["hint"] != "use Bearer "+redact.Mark+" next time" {
		t.Errorf("hint = %v", got["hint"])
	}
}

func TestSummaryOfURLsStatementsAndCommands(t *testing.T) {
	got := summary(t, ArgumentsSummary, map[string]any{
		"path":    "/v1/items?api_key=SECRET&q=jane",
		"url":     "https://user:pw@api.example.com/x?sig=abc#frag",
		"query":   "SELECT * FROM users WHERE mail = 'jane@example.com' AND id IN (1, 2) -- note",
		"command": "mysql -uroot -phunter2 shop",
		"args":    []any{"curl", "-H", "Authorization: Bearer abcdefghijklmnop", "https://example.com"},
	}, ToolInfo{})
	// A search phrase under the name "query" is a label, not a statement.
	if s := summary(t, ArgumentsSummary, map[string]any{"query": "invoices from 2026 for \"ACME\""}, ToolInfo{}); s["query"] != "invoices from 2026 for \"ACME\"" {
		t.Errorf("search phrase = %v", s["query"])
	}
	if s := summary(t, ArgumentsSummary, map[string]any{"path": "/services/T0001/B0002/abcdefghijklmnopqrstuvwxyz0123456789"}, ToolInfo{}); s["path"] != "/services/T0001/B0002/REDACTED" {
		t.Errorf("webhook path = %v", s["path"])
	}
	if got["path"] != "/v1/items?api_key=REDACTED&q=REDACTED" {
		t.Errorf("path = %v", got["path"])
	}
	if got["url"] != "https://api.example.com/x?sig=REDACTED" {
		t.Errorf("url = %v", got["url"])
	}
	if got["query"] != "SELECT * FROM users WHERE mail = ? AND id IN (?, ?)" {
		t.Errorf("query = %v", got["query"])
	}
	if s, _ := got["command"].(string); strings.Contains(s, "hunter2") || !strings.Contains(s, "shop") {
		t.Errorf("command = %v", got["command"])
	}
	raw, _ := json.Marshal(got["args"])
	if strings.Contains(string(raw), "abcdefghijklmnop") || !strings.Contains(string(raw), "example.com") {
		t.Errorf("args = %s", raw)
	}
}

// The journal is read as text: an ampersand in a URL stays an ampersand.
func TestSummaryIsNotEscapedForHTML(t *testing.T) {
	for _, mode := range []string{ArgumentsSummary, ArgumentsFull, ArgumentsNames} {
		if err := SetArgumentsMode(mode); err != nil {
			t.Fatal(err)
		}
		raw, _ := summarizeArguments(map[string]any{"path": "/items?a=1&b=2", "a<b>&c": "x"}, ToolInfo{})
		if strings.Contains(raw, `\u00`) || strings.HasSuffix(raw, "\n") {
			t.Errorf("%s: %q", mode, raw)
		}
	}
	SetArgumentsMode(ArgumentsSummary)
}

func TestSummaryIsBounded(t *testing.T) {
	wide := map[string]any{}
	for i := 0; i < 40; i++ {
		wide[strings.Repeat("k", 10)+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
	}
	list := make([]any, 500)
	for i := range list {
		list[i] = "item"
	}
	got := summary(t, ArgumentsSummary, map[string]any{"wide": wide, "list": list, "deep": map[string]any{
		"a": map[string]any{"b": map[string]any{"c": map[string]any{"d": "too deep"}}},
	}}, ToolInfo{})
	if w, _ := got["wide"].(map[string]any); len(w) != summaryItems+1 || w["…"] != "32 more" {
		t.Errorf("wide object kept %d entries: %v", len(w), w["…"])
	}
	if l, _ := got["list"].([]any); len(l) != summaryItems+1 || l[summaryItems] != "… 492 more" {
		t.Errorf("list kept %d items", len(l))
	}
	raw, _ := json.Marshal(got["deep"])
	if strings.Contains(string(raw), "too deep") {
		t.Errorf("followed past the depth limit: %s", raw)
	}

	// Many arguments: names and sizes, and a word about it.
	many := map[string]any{}
	for i := 0; i < 400; i++ {
		many["argument_"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('a'+i/676))] = strings.Repeat("y", 100)
	}
	if err := SetArgumentsMode(ArgumentsSummary); err != nil {
		t.Fatal(err)
	}
	out, _ := summarizeArguments(many, ToolInfo{})
	if len(out) > summaryTotal+512 || !strings.Contains(out, "reduced to their sizes") || !strings.Contains(out, "more not listed") {
		t.Errorf("summary of many arguments is %d bytes: %.200s", len(out), out)
	}
}

func TestNamesAndFullModes(t *testing.T) {
	args := map[string]any{"issue": "DEMO-42", "body": "the whole text", "password": "hunter2",
		"query": "SELECT 'x'", "headers": map[string]any{"Authorization": "Bearer abcdefghijkl"}}

	if err := SetArgumentsMode(ArgumentsNames); err != nil {
		t.Fatal(err)
	}
	if got, _ := summarizeArguments(args, ToolInfo{}); got != `["body","headers","issue","password","query"]` {
		t.Errorf("names = %s", got)
	}

	full := summary(t, ArgumentsFull, args, ToolInfo{})
	if full["body"] != "the whole text" || full["query"] != "SELECT 'x'" || full["issue"] != "DEMO-42" {
		t.Errorf("full mode lost content: %v", full)
	}
	if full["password"] != redact.Mark || full["headers"] != redact.Mark {
		t.Errorf("full mode kept a secret: %v", full)
	}

	if err := SetArgumentsMode("everything"); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if got, _ := summarizeArguments(nil, ToolInfo{}); got != "" {
		t.Errorf("no arguments = %q", got)
	}
	if got, _ := summarizeArguments(json.RawMessage(`{"a":1}`), ToolInfo{}); got != `{"a":1}` {
		t.Errorf("raw arguments = %q", got)
	}
}

// What the summary keeps of arguments in the shapes tools pass them in.
func TestSummaryOfArgumentsInOtherShapes(t *testing.T) {
	for name, c := range map[string]struct {
		args map[string]any
		info ToolInfo
		want string
		not  string
	}{
		"a number in a command list": {
			args: map[string]any{"args": []any{"mysql", "-P", float64(3306), "-pS3CRETcanary"}},
			want: "mysql -P 3306", not: "S3CRETcanary",
		},
		"a command under arguments": {
			args: map[string]any{"arguments": []any{"mysql", "-pS3CRETcanary"}},
			want: "mysql", not: "S3CRETcanary",
		},
		"a pair of name and value in capitals": {
			args: map[string]any{"vars": []any{map[string]any{"Name": "DB_PASSWORD", "Value": "S3CRETcanary"}}},
			want: "DB_PASSWORD", not: "S3CRETcanary",
		},
		"the statement of a hosted database": {
			args: map[string]any{"query": "SELECT * FROM t WHERE mail = 'S3CRETcanary'"},
			info: ToolInfo{Type: "supabase"},
			want: "SELECT", not: "S3CRETcanary",
		},
	} {
		got, _ := summarizeArguments(c.args, c.info)
		if !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("%s: %s", name, got)
		}
	}
	if !isDatabase("supabase", "project_sql_query") || isDatabase("supabase", "project_function_deploy") || !isDatabase("mariadb", "shop_query") {
		t.Error("isDatabase")
	}

	// The names of a call are as limited as its summary.
	if err := SetArgumentsMode(ArgumentsNames); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	many := map[string]any{}
	for i := 0; i < 20000; i++ {
		many[fmt.Sprintf("argument_number_%05d", i)] = i
	}
	got, _ := summarizeArguments(many, ToolInfo{})
	if len(got) > summaryTotal+64 || !strings.Contains(got, "more") {
		t.Errorf("names of %d bytes: …%s", len(got), got[max(len(got)-60, 0):])
	}
}

// An installation that has chosen nothing records what was called and
// nothing of what was said.
func TestTheDefaultRecordsNamesOnly(t *testing.T) {
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	if err := SetArgumentsMode(""); err != nil {
		t.Fatal(err)
	}
	if got := currentArgumentsMode(); got != ArgumentsNames {
		t.Fatalf("the mode of an installation that chose none is %q", got)
	}
	got, _ := summarizeArguments(map[string]any{"issue": "DEMO-42", "command": "cat /srv/CANARY"}, ToolInfo{})
	if strings.Contains(got, "DEMO-42") || strings.Contains(got, "CANARY") || !strings.Contains(got, "issue") {
		t.Errorf("arguments = %s", got)
	}
	if said("https://tracker.example/api/issues/DEMO-42") != "" || errorText("no such issue DEMO-42", false, nil) != "" {
		t.Error("the default keeps what an operation or an error said")
	}
	// A value that is no mode leaves the setting as it was.
	if err := SetArgumentsMode("everything"); err == nil || currentArgumentsMode() != ArgumentsNames {
		t.Errorf("after an unknown mode: %q, %v", currentArgumentsMode(), err)
	}
}

// The tests of this package look at what a call recorded and record in
// summary unless they say otherwise, whatever order they run in.
func init() { SetArgumentsMode(ArgumentsSummary) }

// A path or a URL of the plain shape is kept at the length a URL of a
// request is kept at: an API path is longer than a label and still says
// what the call was about.
func TestALongPathIsKeptAsAURL(t *testing.T) {
	if err := SetArgumentsMode(ArgumentsSummary); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/workspaces/demo/projects/dc09b138-8b0e-45f1-8c14-823f5a41743c/work-items/653d8bd2-169e-4fa3-a6f6-ca771c47f51c/?fields=sequence_id,state&token=S3CRET"
	if len(path) <= summaryString {
		t.Fatal("the path of this test is no longer than a label")
	}
	got, _ := summarizeArguments(map[string]any{"path": path, "note": strings.Repeat("x", len(path))}, ToolInfo{})
	if !strings.Contains(got, "/work-items/653d8bd2-169e-4fa3-a6f6-ca771c47f51c/") || strings.Contains(got, "S3CRET") || strings.Contains(got, "sequence_id") {
		t.Errorf("a long path: %s", got)
	}
	if !strings.Contains(got, fmt.Sprintf("(%d characters)", len(path))) {
		t.Errorf("a long text that is no URL is not recorded as its size: %s", got)
	}
	// Up to the length of a URL and not beyond.
	for n, kept := range map[int]bool{summaryURL: true, summaryURL + 1: false} {
		long := "/a/" + strings.Repeat("b", n-3)
		got, _ := summarizeArguments(map[string]any{"path": long}, ToolInfo{})
		if strings.Contains(got, "/a/bbb") != kept {
			t.Errorf("%d bytes of path, kept = %v: %.60s", n, !kept, got)
		}
	}
}

// Longer than a label, a text under a URL name is kept only in the shape
// the rules clean whole. What else such an argument can hold is recorded as
// its size, as any long text is.
func TestALongURLOfAnotherShapeIsItsSize(t *testing.T) {
	if err := SetArgumentsMode(ArgumentsSummary); err != nil {
		t.Fatal(err)
	}
	filler := strings.Repeat("a", 130)
	for name, value := range map[string]string{
		"a second URL inside the path":  "https://web.archive.org/web/20260102030405/https://deploy:hunter2S3@git.internal.example/platform/" + filler + "/README.md",
		"a data URL":                    "data:application/json;base64," + strings.Repeat("aHVudGVyMlMz", 14),
		"a query without its mark":      "account=jane&sig=0123456789abcdef0123456789abcdef&session=hunter2S3&filler=" + filler,
		"parameters behind a semicolon": "/app/" + filler + ";jsessionid=hunter2S30123456789abcdef0123456789/x",
		"a sentence":                    "my password is hunter2S3 and here are " + filler + " more characters",
		"a control character":           "/a/\x1b[2J" + filler,
		"a path of Windows":             `C:\Users\jane\hunter2S3\` + filler,
	} {
		for _, argument := range []string{"path", "url", "link", "file_url"} {
			got, _ := summarizeArguments(map[string]any{argument: value}, ToolInfo{})
			if strings.Contains(got, "hunter2S3") || strings.Contains(got, "aHVudGVy") || !strings.Contains(got, "characters)") {
				t.Errorf("%s under %q: %.120s", name, argument, got)
			}
		}
	}
}

// Many long URLs do not cost a call what else it says: when the summary
// does not fit with them at length, they are kept as short as any text, and
// only if it still does not fit does everything become a size.
func TestLongURLsGiveWayBeforeTheRest(t *testing.T) {
	if err := SetArgumentsMode(ArgumentsSummary); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"issue": "DEMO-42", "subject": "Quarterly report"}
	for i := 0; i < 24; i++ {
		args[fmt.Sprintf("file_%02d_url", i)] = fmt.Sprintf("https://files.example/exports/%02d/%s/report.pdf", i, strings.Repeat("d", 200))
	}
	got, _ := summarizeArguments(args, ToolInfo{})
	if !strings.Contains(got, "DEMO-42") || !strings.Contains(got, "Quarterly report") || len(got) > summaryTotal {
		t.Errorf("%d bytes: %.200s", len(got), got)
	}
}

// Full keeps what was passed up to its own limit: between the limit of a
// summary and that of this mode nothing is reduced, and beyond it the call
// is recorded as its summary.
func TestFullKeepsArgumentsUpToItsOwnLimit(t *testing.T) {
	t.Cleanup(func() { SetArgumentsMode(ArgumentsSummary) })
	if err := SetArgumentsMode(ArgumentsFull); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{summaryTotal + 200, fullTotal - 200} {
		body := strings.Repeat("lorem ipsum ", n/12)
		got, _ := summarizeArguments(map[string]any{"subject": "Quarterly report", "body": body}, ToolInfo{})
		if !strings.Contains(got, body) || !strings.Contains(got, "Quarterly report") {
			t.Errorf("a body of %d bytes in full mode: %.120s", len(body), got)
		}
	}
	body := strings.Repeat("lorem ipsum ", (fullTotal+1200)/12)
	got, _ := summarizeArguments(map[string]any{"subject": "Quarterly report", "body": body}, ToolInfo{})
	if strings.Contains(got, "lorem") || !strings.Contains(got, "Quarterly report") || !strings.Contains(got, "characters)") {
		t.Errorf("a body of %d bytes in full mode: %.120s", len(body), got)
	}
}

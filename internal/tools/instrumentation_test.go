package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every HTTP client a connection type builds has to be built on
// telemetry.Transport: a request through a bare client is a request no
// record shows. The rule is easy to break by copying an older type, so it is
// checked against the source.
func TestHTTPClientsAreInstrumented(t *testing.T) {
	// Clients that are allowed to be bare, each for its reason.
	bare := map[string]string{
		"config.go": "checkToken builds a client only to parse a service-account key; it sends nothing",
	}
	literal := regexp.MustCompile(`&?http\.Client\{`)

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var checked int
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(src)
		if !literal.MatchString(text) {
			continue
		}
		checked++
		if _, ok := bare[file]; ok {
			continue
		}
		if !strings.Contains(text, "telemetry.Transport(") {
			t.Errorf("%s builds an http.Client and never calls telemetry.Transport: its requests would be missing from the activity of a call (docs/observability.md, rules for code)", file)
		}
	}
	if checked < 15 {
		t.Fatalf("found only %d files that build an http.Client; the pattern no longer matches the code", checked)
	}
}

// The standard library logger is not used in this package: a line printed
// through it has no level, no component and no connection to the call it
// was written for.
func TestNoStandardLoggerInTools(t *testing.T) {
	call := regexp.MustCompile(`\blog\.(Printf|Println|Print|Fatalf|Fatal|Fatalln|Panicf)\(`)
	files, _ := filepath.Glob("*.go")
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if loc := call.FindIndex(src); loc != nil {
			line := 1 + strings.Count(string(src[:loc[0]]), "\n")
			t.Errorf("%s:%d logs through the standard library logger; use the component's logger (logging.For)", file, line)
		}
	}
}

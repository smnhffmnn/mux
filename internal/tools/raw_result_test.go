package tools

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// A pass-through answer that is cut says so in the result and in the record
// of the call.
func TestRawHTTPResult_CutIsRecorded(t *testing.T) {
	answer := func(body string) ToolDef {
		return ToolDef{
			Tool:   mcp.NewTool("raw"),
			Access: AccessRead,
			Handler: func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.com/x", nil)
				if err != nil {
					return nil, err
				}
				resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}
				return rawHTTPResult(resp, 16, "pass output_file")
			},
		}
	}

	res, rec := recordToolCall(t, answer(strings.Repeat("x", 17)), nil)
	if text := resultText(t, res); !strings.Contains(text, "[truncated at 16 bytes — pass output_file]") {
		t.Errorf("result = %q", text)
	}
	if rec.Result == nil || !rec.Result.Truncated {
		t.Errorf("result of the record = %+v, want it marked as truncated", rec.Result)
	}

	_, rec = recordToolCall(t, answer(strings.Repeat("x", 16)), nil)
	if rec.Result == nil || rec.Result.Truncated {
		t.Errorf("a body that fits: result of the record = %+v", rec.Result)
	}
}

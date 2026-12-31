package telemetry

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/journal"
)

// StartTest records spans into a journal in dir for the duration of a test
// and returns the store to read it back, and a function that restores the
// tracer that was in use before. Nothing is exported and no call is logged.
// Arguments are recorded in summary: a test looks at what a call recorded,
// and one that tests another mode sets it.
//
//	store, stop := telemetry.StartTest(t.TempDir())
//	defer stop()
//	res := telemetry.CallTool(ctx, "conn_tool", handler, args)
//	calls, _ := store.Query(activity.Filter{}, 10)
func StartTest(dir string) (*activity.Store, func()) {
	store, err := activity.Open(dir, journal.Options{})
	if err != nil {
		panic(err)
	}
	_ = SetArgumentsMode(ArgumentsSummary)
	p := newJournalProcessor(store)
	p.logCalls.Store(false)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(journalSampler{}),
		sdktrace.WithRawSpanLimits(spanLimits()),
		sdktrace.WithSpanProcessor(p),
	)
	previous := current.Load()
	tr := tp.Tracer(scopeName)
	current.Store(&tr)
	return store, func() {
		current.Store(previous)
		_ = tp.Shutdown(context.Background())
		_ = store.Close()
	}
}

// CallTool runs a handler the way the server does: through ToolMiddleware,
// under the given tool name, with the given arguments. For tests.
func CallTool(ctx context.Context, name string, handler server.ToolHandlerFunc, args map[string]any) (*mcp.CallToolResult, error) {
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	return ToolMiddleware()(handler)(ctx, req)
}

package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

// stdioDrain is how long the calls of a stdio instance get to finish after
// the instance was told to stop.
const stdioDrain = 3 * time.Second

// serveStdio serves MCP on stdin and stdout until the client closes stdin or
// the process is told to stop.
//
// The end of the input is not a reason to hurry: a client that sends a call
// and closes stdin — a script with a pipe — is waiting for the answer, and
// mcp-go returns once every call in progress has given one. That is what a
// stdio instance has always done.
//
// A signal is. The calls in progress get stdioDrain to end by themselves.
// Those that have not are recorded as interrupted — shutdown does that —
// and only then is the server told to stop: stopped first, each of them
// would end with "context canceled" and be recorded as a call that failed.
func serveStdio(s *server.MCPServer, running func() int, shutdown func()) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sig)

	done := make(chan error, 1)
	go func() {
		done <- server.NewStdioServer(s).Listen(ctx, os.Stdin, os.Stdout)
	}()

	select {
	case err := <-done:
		return ended(err)
	case <-sig:
	}
	deadline := time.After(stdioDrain)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for running() > 0 {
		select {
		case err := <-done:
			return ended(err)
		case <-deadline:
			logger.Warn("stopping with calls still running", "calls", running(), "waited", stdioDrain.String())
			// The journal first: what is still running is recorded as
			// interrupted before the cancellation makes it end as failed.
			shutdown()
			cancel()
			return nil
		case <-tick.C:
		}
	}
	// No call is running. One that ended a moment ago may still be writing
	// its answer: a call counts as ended before the answer is out. The
	// server writes it before it looks at the context, so it is told to
	// stop and given a moment to return.
	cancel()
	select {
	case <-done:
	case <-time.After(stdioAnswer):
		logger.Warn("stopping before the server has returned", "waited", stdioAnswer.String())
	}
	shutdown()
	return nil
}

// stdioAnswer is how long a stdio instance that was told to stop waits for
// the server to write the answers of the calls that have just ended.
const stdioAnswer = 2 * time.Second

// ended is the error of a server that has stopped: none when it was told to
// — a signal cancels its context, and that is not a failure.
func ended(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

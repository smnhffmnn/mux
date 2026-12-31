//go:build notray

package main

import (
	"context"
	"os"

	"github.com/mark3labs/mcp-go/server"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/vault"
)

func runDesktop(s *server.MCPServer, cfg *config.Config, tm *tunnelManager, _ *toolBook, ctx context.Context, cancel context.CancelFunc, _ *vault.Vault, _ *vault.WebAuthnServer, _ *vault.ApprovalQueue, _ *observability) {
	logger.Error("desktop mode is not available in this build, it was built with -tags notray")
	os.Exit(1)
}

//go:build !notray

package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/health"
	"github.com/smnhffmnn/mux/internal/logging"
	"github.com/smnhffmnn/mux/internal/tools"
	"github.com/smnhffmnn/mux/internal/vault"
)

func runDesktop(s *server.MCPServer, cfg *config.Config, tm *tunnelManager, book *toolBook, ctx context.Context, cancel context.CancelFunc, vlt *vault.Vault, waServer *vault.WebAuthnServer, approvalQueue *vault.ApprovalQueue, obs *observability) {
	logger.Info("serving desktop")
	app := NewApp(cfg, version, buildTime, cfg.Server.Port, s, tm, book)
	app.obs = obs

	// Register config management tools (with app as hot-reloader)
	tools.RegisterBuiltin(s, tools.NewConfigTools(cfg, app).Tools()...)

	var vh *vault.VaultHandlers
	if vlt != nil {
		vh = vault.NewVaultHandlers(vlt, waServer, approvalQueue)
		vaultLog.Debug("vault endpoints mounted", "path", "/vault/*")

		// Credential socket for git credential helper
		credSock := vault.NewCredentialSocket(vlt, gitHostsFromConfig(cfg))
		go func() {
			if err := credSock.Listen(); err != nil {
				vaultLog.Error("credential socket failed", logging.Err(err))
			}
		}()
		defer credSock.Close()
	}

	localRoutes := func(mux *http.ServeMux) {
		app.oauth.Routes(mux)
		obs.Mount(mux)
		if vh != nil {
			vh.Mount(mux)
			// The vault's SSH key endpoints are loopback-only (import reads
			// files, load injects keys into the agent) — this listener is
			// loopback, the same as in headless mode. They stay off tlsRoutes.
			vh.MountSSH(mux)
		}
	}
	var tlsRoutes func(*http.ServeMux)
	if vh != nil {
		tlsRoutes = func(mux *http.ServeMux) { vh.Mount(mux) }
	}
	hc := health.NewChecker(cfg, mcpToolRegistry{s}, tm, version, processStart)
	servers := startHTTPServer(s, cfg, hc, localRoutes, tlsRoutes)

	// Create Wails v3 application
	wailsApp := application.New(application.Options{
		Name: "mux",
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		Services: []application.Service{
			application.NewService(app),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		// Quitting from the menu, the Dock or with Cmd-Q ends the process
		// inside the toolkit: Run below does not return. This is the one
		// place such a quit passes through. The calls still running are
		// recorded as interrupted here, and what is queued for a collector
		// is sent.
		OnShutdown: func() { obs.Shutdown(serverShutdownTimeout) },
	})

	// Wire up event emission from App to Wails
	app.emitEvent = func(name string, data any) {
		wailsApp.Event.Emit(name, data)
	}
	go app.watchActivity(ctx.Done())

	// Signal handling (os.Interrupt + SIGTERM for consistency with headless)
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		logger.Info("shutting down")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		if err := servers.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown did not finish in time", logging.Err(err))
		}
		obs.Shutdown(serverShutdownTimeout)
		cancel()
		wailsApp.Quit()
	}()

	// Create the main window
	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:  "mux — MCP Unified Exchange",
		Width:  900,
		Height: 680,
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 50,
			Backdrop:                application.MacBackdropTranslucent,
		},
		URL: "/",
	})

	// Hide window on close (red button) instead of destroying it.
	// Wails' built-in ApplicationShouldHandleReopen handler shows it again on dock click.
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel()
		window.Hide()
	})

	// Start Wails app (blocks — owns main thread)
	err := wailsApp.Run()
	obs.Shutdown(serverShutdownTimeout)
	if err != nil {
		logger.Error("desktop app failed", logging.Err(err))
		os.Exit(1)
	}
}

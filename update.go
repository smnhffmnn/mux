//go:build !notray

package main

import (
	"runtime"

	"github.com/smnhffmnn/mux/internal/logging"
)

// updateLog is the logger of the self-update (App.SelfUpdate in app.go).
var updateLog = logging.For("update")

const updateBaseURL = "https://github.com/smnhffmnn/mux/releases/latest/download/"

// selfUpdateURL returns the download URL for the current platform, or "" if unsupported.
func selfUpdateURL() string {
	switch runtime.GOOS {
	case "windows":
		return updateBaseURL + "mux.exe"
	case "linux":
		return updateBaseURL + "mux-linux"
	default:
		// macOS: self-update inside .app bundle is unreliable (code signing, Gatekeeper)
		return ""
	}
}

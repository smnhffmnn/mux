package config

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// LogConfig is the [log] table: the diagnostic log and the limits of the
// files in the state directory. Empty fields take the defaults (info, text,
// 10 MB, four rotated generations). See docs/observability.md.
type LogConfig struct {
	// Level is the lowest level recorded: debug, info, warn or error.
	Level string `toml:"level,omitempty" json:"level,omitempty"`
	// Levels gives single components a level of their own, by component
	// name: [log.levels] wireguard = "debug".
	Levels map[string]string `toml:"levels,omitempty" json:"levels,omitempty"`
	// StderrFormat is how records are written to stderr: text or json.
	// The file is always JSON Lines.
	StderrFormat string `toml:"stderr_format,omitempty" json:"stderrFormat,omitempty"`
	// MaxSize is the size at which mux.log and activity.jsonl are rotated,
	// e.g. "10MB".
	MaxSize string `toml:"max_size,omitempty" json:"maxSize,omitempty"`
	// MaxFiles is how many rotated generations are kept per file.
	MaxFiles int `toml:"max_files,omitzero" json:"maxFiles,omitempty"`
}

// LogSettings returns the [log] section, or its zero value when the
// configuration has none. The section is a pointer in Config so that saving a
// configuration without one does not add an empty [log] to the file.
func (cfg *Config) LogSettings() LogConfig {
	if cfg == nil || cfg.Log == nil {
		return LogConfig{}
	}
	return *cfg.Log
}

// Environment variables that override [log]. They are read before the
// configuration file, so they also apply to a start that fails while
// loading it.
const (
	LogLevelEnv  = "MUX_LOG_LEVEL"
	LogFormatEnv = "MUX_LOG_FORMAT"
)

// EffectiveLevel returns the level name to use: the environment variable,
// else the configuration, else "".
func (l LogConfig) EffectiveLevel() string {
	if v := strings.TrimSpace(os.Getenv(LogLevelEnv)); v != "" {
		return v
	}
	return l.Level
}

// EffectiveStderrFormat returns the stderr format to use: the environment
// variable, else the configuration, else "".
func (l LogConfig) EffectiveStderrFormat() string {
	if v := strings.TrimSpace(os.Getenv(LogFormatEnv)); v != "" {
		return v
	}
	return l.StderrFormat
}

// EffectiveMaxSize parses max_size; zero means "use the default".
func (l LogConfig) EffectiveMaxSize() (int64, error) {
	n, err := ParseSize(l.MaxSize)
	if err != nil {
		return 0, fmt.Errorf("[log] max_size: %w", err)
	}
	return n, nil
}

// ActivityConfig is the [activity] table.
type ActivityConfig struct {
	// Arguments is how much of what an agent passes to a tool is recorded:
	// names (default), summary or full.
	Arguments string `toml:"arguments,omitempty" json:"arguments,omitempty"`
	// Log writes one line per tool call to the diagnostic log, next to
	// the record in the journal. Unset means on.
	Log *bool `toml:"log,omitempty" json:"log,omitempty"`
}

// LogCalls reports whether tool calls also get a line in the diagnostic log.
func (a ActivityConfig) LogCalls() bool { return a.Log == nil || *a.Log }

// TelemetryConfig is the [telemetry] table: export of activity and the
// diagnostic log to an OpenTelemetry collector. Without an endpoint — here or
// in MUX_TELEMETRY_ENDPOINT — nothing is exported.
type TelemetryConfig struct {
	// Endpoint is the base URL of an OTLP/HTTP collector, or "env" to take
	// endpoint and settings from the OTEL_EXPORTER_OTLP_* variables.
	Endpoint string `toml:"endpoint,omitempty" json:"endpoint,omitempty"`
	// Traces and Logs switch a signal off; unset means on.
	Traces *bool `toml:"traces,omitempty" json:"traces,omitempty"`
	Logs   *bool `toml:"logs,omitempty" json:"logs,omitempty"`
	// Content exports what otherwise stays in the journal on this machine:
	// tool arguments, SSH command lines, error texts, file paths.
	Content bool `toml:"content,omitempty" json:"content,omitempty"`
}

// TelemetryHeadersSecret is the key under which the headers of the collector
// are kept in the secret store, in the format of OTEL_EXPORTER_OTLP_HEADERS.
const TelemetryHeadersSecret = "telemetry-headers"

// loadedPath is the path of the configuration file the process loaded.
var loadedPath atomic.Value // string

// LoadedPath returns the path of the configuration file that was loaded, or
// "" before one was. Tools refuse it as they refuse the configuration
// directory: with --config it may lie anywhere.
func LoadedPath() string {
	p, _ := loadedPath.Load().(string)
	return p
}

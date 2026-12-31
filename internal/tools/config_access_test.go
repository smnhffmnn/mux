package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
)

func TestConfigTools_Access(t *testing.T) {
	ct := NewConfigTools(&config.Config{}, nil)
	requireAccess(t, ct.Tools(), "connection_add", "connection_delete", "tunnel_add", "tunnel_delete", "secret_set", "provisioning_set")
}

// What the provisioning endpoint delivers is not the agent's to delete.
func TestConfigTools_ProvisionedEntriesAreProtected(t *testing.T) {
	isolateConfigDir(t)
	ct := NewConfigTools(&config.Config{
		Connections: []config.Connection{{Name: "erp", Type: config.TypeHTTP, URL: "https://erp.example.com", Source: config.SourceProvisioning}},
		Tunnels:     []config.TunnelConfig{{Name: "office", Source: config.SourceProvisioning}},
	}, nil)

	res, rec := recordToolCall(t, toolNamed(t, ct.Tools(), "connection_delete"), map[string]any{"name": "erp"})
	requireRefused(t, res, rec, telemetry.RefusedProtected)
	res, rec = recordToolCall(t, toolNamed(t, ct.Tools(), "tunnel_delete"), map[string]any{"name": "office"})
	requireRefused(t, res, rec, telemetry.RefusedProtected)
	if len(ct.cfg.Connections) != 1 || len(ct.cfg.Tunnels) != 1 {
		t.Errorf("%d connections and %d tunnels left, want both kept", len(ct.cfg.Connections), len(ct.cfg.Tunnels))
	}

	// A name nobody knows is an error, not a refusal.
	res, rec = recordToolCall(t, toolNamed(t, ct.Tools(), "connection_delete"), map[string]any{"name": "nope"})
	if !res.IsError || rec.Outcome != activity.OutcomeError {
		t.Errorf("unknown connection: outcome %q, want an error", rec.Outcome)
	}
}

// sealedVault is a vault that is set up and locked.
type sealedVault struct{}

func (sealedVault) IsUnlocked() bool                 { return false }
func (sealedVault) GetSecret(string) (string, error) { return "", errors.New("vault is sealed") }
func (sealedVault) SetSecret(string, string) error   { return errors.New("vault is sealed") }
func (sealedVault) DeleteSecret(string) error        { return errors.New("vault is sealed") }

func TestConfigTools_LockedVaultRefusesConnectionDelete(t *testing.T) {
	isolateConfigDir(t)
	config.SetActiveVault(sealedVault{})
	t.Cleanup(func() { config.SetActiveVault(nil) })
	ct := NewConfigTools(&config.Config{
		Connections: []config.Connection{{Name: "api", Type: config.TypeHTTP, URL: "https://api.example.com"}},
	}, nil)

	res, rec := recordToolCall(t, toolNamed(t, ct.Tools(), "connection_delete"), map[string]any{"name": "api"})
	requireRefused(t, res, rec, telemetry.RefusedLocked)
	if len(ct.cfg.Connections) != 1 {
		t.Error("the connection was deleted although its secrets could not be")
	}
}

// secret_set is the one tool whose argument is a secret under a name that
// does not say so.
func TestConfigTools_SecretValueIsNotRecorded(t *testing.T) {
	isolateConfigDir(t)
	ct := NewConfigTools(&config.Config{}, nil)
	const value = "s3cr3t-value-of-the-database"

	res, rec := recordToolCall(t, toolNamed(t, ct.Tools(), "secret_set"), map[string]any{"key": "db-password", "value": value})
	if res.IsError || rec.Access != activity.AccessWrite {
		t.Fatalf("secret_set: %q, access %q", resultText(t, res), rec.Access)
	}
	if got, err := config.GetSecret("db-password"); err != nil || got != value {
		t.Errorf("stored secret = %q, %v", got, err)
	}
	if args := string(rec.Arguments); strings.Contains(args, value) || !strings.Contains(args, "db-password") {
		t.Errorf("arguments = %s, want the key and never the value", args)
	}
}

package tools

import (
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/activity"
	"github.com/smnhffmnn/mux/internal/config"
	"github.com/smnhffmnn/mux/internal/telemetry"
	"github.com/smnhffmnn/mux/internal/vault"
)

func TestVaultTools_Access(t *testing.T) {
	vt := NewVaultTools(vault.New(), &config.Config{})
	requireAccess(t, vt.Tools(), "vault_init", "vault_unlock", "vault_lock", "vault_migrate", "vault_ssh_load")
}

// A vault that is not unlocked turns the tools that need its secrets away,
// and the call is recorded as refused rather than failed.
func TestVaultTools_LockedVaultRefuses(t *testing.T) {
	vt := NewVaultTools(vault.New(), &config.Config{}) // never initialized, so not unlocked
	for _, name := range []string{"vault_migrate", "vault_ssh_load"} {
		res, rec := recordToolCall(t, toolNamed(t, vt.Tools(), name), nil)
		requireRefused(t, res, rec, telemetry.RefusedLocked)
		if text := resultText(t, res); !strings.Contains(text, "must be unlocked") {
			t.Errorf("%s: %q", name, text)
		}
	}
}

// The passphrase reaches the vault and nothing else.
func TestVaultTools_PassphraseIsNotRecorded(t *testing.T) {
	isolateConfigDir(t)
	vt := NewVaultTools(vault.New(), &config.Config{})
	const passphrase = "correct horse battery staple"
	// No vault exists: the unlock fails, and the record of the attempt is
	// what this is about.
	res, rec := recordToolCall(t, toolNamed(t, vt.Tools(), "vault_unlock"), map[string]any{"passphrase": passphrase})
	if !res.IsError || rec.Outcome != activity.OutcomeError || rec.Access != activity.AccessWrite {
		t.Errorf("vault_unlock: outcome %q, access %q", rec.Outcome, rec.Access)
	}
	if strings.Contains(string(rec.Arguments), "horse") || !strings.Contains(string(rec.Arguments), "passphrase") {
		t.Errorf("arguments = %s, want the name without the value", rec.Arguments)
	}
}

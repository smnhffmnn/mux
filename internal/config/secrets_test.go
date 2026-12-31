package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smnhffmnn/mux/internal/logging"
)

// fileStoreOnly points the secret stores at a temporary home and switches the
// keyring off, so a test never touches the developer's keychain.
func fileStoreOnly(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if got := Dir(); !strings.HasPrefix(got, home) {
		t.Skipf("Dir() = %q is outside the temporary home on this platform", got)
	}
	prev := skipKeyring.Load()
	skipKeyring.Store(true)
	t.Cleanup(func() { skipKeyring.Store(prev) })
}

// memoryVault is an unlocked vault that keeps its secrets in a map.
type memoryVault struct{ secrets map[string]string }

func (v *memoryVault) IsUnlocked() bool { return true }

func (v *memoryVault) GetSecret(key string) (string, error) {
	val, ok := v.secrets[key]
	if !ok {
		return "", errors.New("not found in vault")
	}
	return val, nil
}

func (v *memoryVault) SetSecret(key, value string) error {
	v.secrets[key] = value
	return nil
}

func (v *memoryVault) DeleteSecret(key string) error {
	if _, ok := v.secrets[key]; !ok {
		return errors.New("not found in vault")
	}
	delete(v.secrets, key)
	return nil
}

// secretRecords returns the records of the secret stores with the given
// message.
func secretRecords(entries []logging.Entry, message string) []logging.Entry {
	var out []logging.Entry
	for _, e := range entries {
		if e.Component == "secrets" && e.Message == message {
			out = append(out, e)
		}
	}
	return out
}

// assertNoValue fails when value appears anywhere in a record.
func assertNoValue(t *testing.T, entries []logging.Entry, value string) {
	t.Helper()
	for _, e := range entries {
		if strings.Contains(e.Message, value) {
			t.Errorf("record %q carries the secret in its message", e.Message)
		}
		for _, a := range e.Attrs {
			if strings.Contains(fmt.Sprint(a.Value), value) {
				t.Errorf("record %q carries the secret in attribute %s", e.Message, a.Key)
			}
		}
	}
}

func assertSecretRecord(t *testing.T, e logging.Entry, level slog.Level, key, store string) {
	t.Helper()
	if e.Level != level {
		t.Errorf("%q: level = %v, want %v", e.Message, e.Level, level)
	}
	if got, _ := e.Attr("key"); got != key {
		t.Errorf("%q: key = %v, want %q", e.Message, got, key)
	}
	if got, _ := e.Attr("store"); got != store {
		t.Errorf("%q: store = %v, want %q", e.Message, got, store)
	}
}

func TestSecretChangesAreLoggedWithoutTheValue(t *testing.T) {
	fileStoreOnly(t)
	entries, restore := logging.Capture()
	defer restore()

	const value = "s3cret-value"
	if err := setSecret("mail-password", value); err != nil {
		t.Fatal(err)
	}
	if got, err := getSecret("mail-password"); err != nil || got != value {
		t.Fatalf("getSecret() = %q, %v", got, err)
	}
	if err := deleteSecret("mail-password"); err != nil {
		t.Fatal(err)
	}
	// A key no store holds: nothing was deleted, so nothing is logged.
	if err := deleteSecret("mail-password"); err != nil {
		t.Fatal(err)
	}

	got := entries()
	stored := secretRecords(got, "secret stored")
	if len(stored) != 1 {
		t.Fatalf("%d records of a stored secret, want 1", len(stored))
	}
	assertSecretRecord(t, stored[0], slog.LevelInfo, "mail-password", "file")

	resolved := secretRecords(got, "secret resolved")
	if len(resolved) != 1 {
		t.Fatalf("%d records of a resolved secret, want 1", len(resolved))
	}
	assertSecretRecord(t, resolved[0], slog.LevelDebug, "mail-password", "file")

	deleted := secretRecords(got, "secret deleted")
	if len(deleted) != 1 {
		t.Fatalf("%d records of a deleted secret, want 1", len(deleted))
	}
	assertSecretRecord(t, deleted[0], slog.LevelInfo, "mail-password", "file")

	assertNoValue(t, got, value)
}

func TestSecretChangesNameTheVault(t *testing.T) {
	fileStoreOnly(t)
	SetActiveVault(&memoryVault{secrets: map[string]string{}})
	t.Cleanup(func() { SetActiveVault(nil) })

	for _, exclusive := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclusive=%v", exclusive), func(t *testing.T) {
			SetVaultExclusive(exclusive)
			t.Cleanup(func() { SetVaultExclusive(false) })
			entries, restore := logging.Capture()
			defer restore()

			const value = "s3cret-value"
			if err := setSecret("api-token", value); err != nil {
				t.Fatal(err)
			}
			// Outside exclusive mode the file holds a copy; either way one
			// write is one record, naming the store a lookup resolves from.
			if _, err := fileGet("api-token"); (err == nil) == exclusive {
				t.Errorf("copy in the file store: err = %v with exclusive = %v", err, exclusive)
			}
			if err := deleteSecret("api-token"); err != nil {
				t.Fatal(err)
			}

			got := entries()
			stored := secretRecords(got, "secret stored")
			if len(stored) != 1 {
				t.Fatalf("%d records of a stored secret, want 1", len(stored))
			}
			assertSecretRecord(t, stored[0], slog.LevelInfo, "api-token", "vault")
			deleted := secretRecords(got, "secret deleted")
			if len(deleted) != 1 {
				t.Fatalf("%d records of a deleted secret, want 1", len(deleted))
			}
			assertSecretRecord(t, deleted[0], slog.LevelInfo, "api-token", "vault")
			assertNoValue(t, got, value)
		})
	}
}

func TestUnreadableSecretsFileIsLoggedWithoutItsContent(t *testing.T) {
	fileStoreOnly(t)
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// An unquoted value is a parse error, and the parser quotes what it found.
	const value = "0x5ecret"
	content := "[secrets]\nmail-password = " + value + "\n"
	if err := os.WriteFile(secretsFilePath(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, restore := logging.Capture()
	defer restore()

	if _, err := fileGet("mail-password"); err == nil {
		t.Fatal("a secrets file that does not parse must not yield a secret")
	}

	got := secretRecords(entries(), "could not read the secrets file")
	if len(got) != 1 {
		t.Fatalf("%d records, want 1", len(got))
	}
	if got[0].Level != slog.LevelWarn {
		t.Errorf("level = %v, want warn", got[0].Level)
	}
	if path, _ := got[0].Attr("path"); path != secretsFilePath() {
		t.Errorf("path = %v, want %q", path, secretsFilePath())
	}
	if line, ok := got[0].Attr("line"); !ok || fmt.Sprint(line) != "2" {
		t.Errorf("line = %v (%v), want 2", line, ok)
	}
	assertNoValue(t, got, value)
	assertNoValue(t, got, "5ecret")
}

func TestSaveIsLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mux", ConfigFileName)
	cfg := &Config{path: path}
	entries, restore := logging.Capture()
	defer restore()

	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	var saved []logging.Entry
	for _, e := range entries() {
		if e.Component == "config" && e.Message == "configuration saved" {
			saved = append(saved, e)
		}
	}
	if len(saved) != 1 {
		t.Fatalf("%d records of a saved configuration, want 1", len(saved))
	}
	if saved[0].Level != slog.LevelInfo {
		t.Errorf("level = %v, want info", saved[0].Level)
	}
	if got, _ := saved[0].Attr("path"); got != path {
		t.Errorf("path = %v, want %q", got, path)
	}
}

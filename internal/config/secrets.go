package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/BurntSushi/toml"
	"github.com/zalando/go-keyring"

	"github.com/smnhffmnn/mux/internal/logging"
)

// secretsLog is the logger of the secret stores. A record names a secret by
// its key and never carries a value.
var secretsLog = logging.For("secrets")

// The stores a secret can live in, as the "store" attribute of a record names
// them. A lookup tries them in this order.
const (
	storeVault   = "vault"
	storeKeyring = "keyring"
	storeFile    = "file"
)

// SecretVault is the interface that the vault package satisfies.
// Defined here to avoid importing the vault package (which would create
// an upward dependency from config into a higher-level subsystem).
type SecretVault interface {
	IsUnlocked() bool
	GetSecret(key string) (string, error)
	SetSecret(key, value string) error
	DeleteSecret(key string) error
}

// secretsFile holds the TOML structure for file-based secret storage.
// Used as fallback when the OS keyring is unavailable (headless Linux, SSH, after reboot).
type secretsFile struct {
	Secrets map[string]string `toml:"secrets"`
}

var (
	fileStoreMu sync.Mutex
	skipKeyring atomic.Bool // set in headless mode or after first keyring failure

	// activeVault is set when the vault feature is enabled.
	// When set, getSecret/setSecret/deleteSecret try the vault first.
	activeVaultMu   sync.RWMutex
	activeVaultInst SecretVault

	// vaultExclusive, when true, skips keyring/file writes for secrets
	// that are successfully stored in the vault. Eliminates the plaintext
	// copy that otherwise undermines encryption at rest.
	vaultExclusive atomic.Bool
)

// SetActiveVault registers the vault for the secrets layer.
// When set, all secret operations try the vault first, then fall back
// to keyring/file for secrets not yet migrated.
func SetActiveVault(v SecretVault) {
	activeVaultMu.Lock()
	activeVaultInst = v
	activeVaultMu.Unlock()
}

// getActiveVault returns the current vault (or nil).
func getActiveVault() SecretVault {
	activeVaultMu.RLock()
	v := activeVaultInst
	activeVaultMu.RUnlock()
	return v
}

// SetVaultExclusive controls whether vault-stored secrets are also written
// to legacy stores (keyring/file). When true, a successful vault write
// skips the legacy stores — secrets exist only encrypted in the vault.
func SetVaultExclusive(exclusive bool) {
	vaultExclusive.Store(exclusive)
}

// secretsFilePath returns the path to secrets.toml inside the config directory.
func secretsFilePath() string {
	return filepath.Join(Dir(), "secrets.toml")
}

// getSecret reads a secret. Priority: vault (if enabled+unlocked) → keyring → file.
// In exclusive mode, refuses to read from plaintext stores when the vault is sealed.
func getSecret(key string) (string, error) {
	v := getActiveVault()
	exclusive := vaultExclusive.Load()

	// Try vault first
	if v != nil && v.IsUnlocked() {
		if val, err := v.GetSecret(key); err == nil {
			secretsLog.Debug("secret resolved", "key", key, "store", storeVault)
			return val, nil
		}
		// Secret not in vault — fall through to legacy stores only if not exclusive
	}

	// In exclusive mode, secrets must only come from the vault
	if exclusive {
		return "", fmt.Errorf("vault is sealed; call vault_unlock before accessing secrets (exclusive mode)")
	}

	if !skipKeyring.Load() {
		v, err := keyring.Get(ServiceName, key)
		if err == nil {
			secretsLog.Debug("secret resolved", "key", key, "store", storeKeyring)
			return v, nil
		}
		// "Not found" is not broken — the key just doesn't exist in keyring.
		// Only mark broken for systemic errors (no provider, D-Bus failure, etc.)
		if !isKeyNotFound(err) {
			secretsLog.Warn("keyring unavailable, using file fallback", logging.Err(err))
			skipKeyring.Store(true)
		}
	}

	// File fallback (also checked when key is not in keyring — it may have
	// been written during a previous session where keyring was broken)
	val, err := fileGet(key)
	if err == nil {
		secretsLog.Debug("secret resolved", "key", key, "store", storeFile, "path", secretsFilePath())
	}
	return val, err
}

// setSecret stores a secret. If vault is unlocked, writes to vault.
// In exclusive mode, refuses to write when the vault is sealed — never
// falls through to plaintext stores when the user opted for encryption only.
//
// A successful write is logged once, with the store a lookup will resolve the
// secret from: the vault, else the keyring, else the file.
func setSecret(key, value string) error {
	v := getActiveVault()
	exclusive := vaultExclusive.Load()

	// Write to vault if available and unlocked
	vaultOK := false
	if v != nil && v.IsUnlocked() {
		if err := v.SetSecret(key, value); err != nil {
			secretsLog.Warn("vault write failed, falling back to keyring or file", "key", key, logging.Err(err))
		} else {
			vaultOK = true
		}
	}

	// In exclusive mode, secrets must only exist in the vault
	if exclusive {
		if vaultOK {
			secretsLog.Info("secret stored", "key", key, "store", storeVault)
			return nil
		}
		// Vault is sealed or unavailable — refuse to write to plaintext stores
		if v != nil && v.IsUnlocked() {
			return fmt.Errorf("vault write failed; refusing to fall back to plaintext stores (exclusive mode)")
		}
		return fmt.Errorf("vault is sealed; call vault_unlock before storing secrets (exclusive mode)")
	}

	store := storeFile
	if !skipKeyring.Load() {
		err := keyring.Set(ServiceName, key, value)
		if err != nil && !isKeyNotFound(err) {
			secretsLog.Warn("keyring unavailable, using file fallback", logging.Err(err))
			skipKeyring.Store(true)
		}
		if err == nil {
			store = storeKeyring
		}
	}
	if vaultOK {
		store = storeVault
	}

	// Always write to file — ensures secrets survive keyring loss
	if err := fileSet(key, value); err != nil {
		return err
	}
	secretsLog.Info("secret stored", "key", key, "store", store)
	return nil
}

// deleteSecret removes a secret from vault, keyring, and file store.
//
// A successful delete is logged once, with the first store that held the
// secret; a key no store held is not logged.
func deleteSecret(key string) error {
	// removedFrom is the first store the secret was actually removed from.
	removedFrom := ""

	// Delete from vault if available
	if v := getActiveVault(); v != nil && v.IsUnlocked() {
		if err := v.DeleteSecret(key); err != nil {
			secretsLog.Warn("vault delete failed", "key", key, logging.Err(err))
		} else {
			removedFrom = storeVault
		}
	}

	// Try both legacy stores — secret might be in either or both.
	var keyringErr, fileErr error

	if !skipKeyring.Load() {
		keyringErr = keyring.Delete(ServiceName, key)
		if keyringErr != nil && !isKeyNotFound(keyringErr) {
			skipKeyring.Store(true)
		}
		if keyringErr == nil && removedFrom == "" {
			removedFrom = storeKeyring
		}
	}

	fileErr = fileDelete(key)
	if fileErr == nil && removedFrom == "" {
		removedFrom = storeFile
	}

	// Success if either succeeded (or key didn't exist)
	if keyringErr != nil && !isKeyNotFound(keyringErr) && fileErr != nil {
		return fmt.Errorf("delete from keyring: %w; delete from file: %v", keyringErr, fileErr)
	}
	if removedFrom != "" {
		secretsLog.Info("secret deleted", "key", key, "store", removedFrom)
	}
	return nil
}

// isKeyNotFound returns true if the error means "no such key" (not a systemic failure).
func isKeyNotFound(err error) bool {
	return err == keyring.ErrNotFound
}

// --- File-based store ---

func fileGet(key string) (string, error) {
	fileStoreMu.Lock()
	defer fileStoreMu.Unlock()

	sf := loadSecretsFile()
	v, ok := sf.Secrets[key]
	if !ok {
		return "", fmt.Errorf("secret %q not found", key)
	}
	return v, nil
}

func fileSet(key, value string) error {
	fileStoreMu.Lock()
	defer fileStoreMu.Unlock()

	sf := loadSecretsFile()
	sf.Secrets[key] = value
	return writeSecretsFile(sf)
}

func fileDelete(key string) error {
	fileStoreMu.Lock()
	defer fileStoreMu.Unlock()

	sf := loadSecretsFile()
	if _, ok := sf.Secrets[key]; !ok {
		return fmt.Errorf("secret %q not found", key)
	}
	delete(sf.Secrets, key)
	return writeSecretsFile(sf)
}

func loadSecretsFile() *secretsFile {
	sf := &secretsFile{Secrets: make(map[string]string)}
	path := secretsFilePath()
	if _, err := os.Stat(path); err != nil {
		return sf
	}
	if _, err := toml.DecodeFile(path, sf); err != nil {
		// A parse error quotes the text it stumbled over, and in this file
		// that text can be part of a secret: log where it is, not what it says.
		var parseErr toml.ParseError
		if errors.As(err, &parseErr) {
			secretsLog.Warn("could not read the secrets file", "path", path, "line", parseErr.Position.Line)
		} else {
			secretsLog.Warn("could not read the secrets file", "path", path, logging.Err(err))
		}
		return &secretsFile{Secrets: make(map[string]string)}
	}
	if sf.Secrets == nil {
		sf.Secrets = make(map[string]string)
	}
	return sf
}

func writeSecretsFile(sf *secretsFile) error {
	path := secretsFilePath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create secrets dir: %w", err)
	}

	// Write to temp file, then rename for atomicity
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create secrets file: %w", err)
	}

	encErr := toml.NewEncoder(f).Encode(sf)
	closeErr := f.Close()

	if encErr != nil {
		os.Remove(tmp)
		return fmt.Errorf("write secrets: %w", encErr)
	}
	if closeErr != nil {
		os.Remove(tmp)
		return fmt.Errorf("flush secrets file: %w", closeErr)
	}

	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename secrets file: %w", err)
	}

	return nil
}

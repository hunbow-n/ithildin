package vault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// ErrNoKey means the key store has no vault key yet.
var ErrNoKey = errors.New("vault key not found")

// KeyStore holds the vault data key.
type KeyStore interface {
	Get() ([]byte, error)
	Put([]byte) error
	Name() string
}

// Keychain stores the key as a generic password in the login Keychain,
// through /usr/bin/security. Items created by `security` are readable by
// it without a prompt, so rebuilding the ithil binary does not trigger
// Keychain dialogs.
type Keychain struct {
	Service, Account string
}

func DefaultKeyStore() KeyStore {
	if f := os.Getenv("ITHIL_KEY_FILE"); f != "" {
		return FileKey{Path: f}
	}
	return Keychain{Service: "Ithildin", Account: "vault-key"}
}

func (k Keychain) Name() string { return "the macOS Keychain (" + k.Service + ")" }

func (k Keychain) Get() ([]byte, error) {
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", k.Service, "-a", k.Account, "-w").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 44 {
			return nil, ErrNoKey
		}
		return nil, fmt.Errorf("read key from Keychain: %w", err)
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
}

func (k Keychain) Put(key []byte) error {
	// The value passes through argv once, at vault creation.
	cmd := exec.Command("/usr/bin/security", "add-generic-password", "-U", "-s", k.Service, "-a", k.Account,
		"-l", "Ithildin vault key", "-D", "application password", "-w", base64.StdEncoding.EncodeToString(key))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// FileKey keeps the key in a 0600 file. For tests and headless use.
type FileKey struct{ Path string }

func (f FileKey) Name() string { return f.Path }

func (f FileKey) Get() ([]byte, error) {
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoKey
	}
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
}

func (f FileKey) Put(key []byte) error {
	return os.WriteFile(f.Path, []byte(base64.StdEncoding.EncodeToString(key)), 0o600)
}

package tunlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

const InstalledCLI = "/usr/local/bin/tunlock"
const InstalledConfig = "/usr/local/etc/tunlock.conf"
const MaxConfigSize = 64 << 10

func ReadConfig(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("Tunlock configuration must be a regular file")
	}
	if info.Size() > MaxConfigSize {
		return "", errors.New("Tunlock configuration is larger than 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxConfigSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > MaxConfigSize {
		return "", errors.New("Tunlock configuration is larger than 64 KiB")
	}
	return string(data), nil
}

// StageConfig writes a private snapshot for the installed Tunlock parser.
func StageConfig(config string) (string, error) {
	if len(config) > MaxConfigSize {
		return "", errors.New("Tunlock configuration is larger than 64 KiB")
	}
	if strings.TrimSpace(config) == "" {
		return "", errors.New("Tunlock configuration is empty")
	}
	tmp, err := os.CreateTemp("", "ithil-tunlock-*.conf")
	if err != nil {
		return "", err
	}
	_, writeErr := io.WriteString(tmp, config)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

type EffectiveConfig string

// profileKeys are the settings that tie a Tunlock configuration to a Claude
// account: the route to the exit, the exit itself, and the protection around
// AI traffic. Anything else (LAN and AWDL exceptions, probes, locale, keys
// added by newer Tunlock releases) is a local preference and must not make
// the account look switched.
var profileKeys = map[string]bool{
	"UPSTREAM": true, "PROXY_HOST": true, "PROXY_PORT": true, "VPS_IP": true,
	"SSH_HOST": true, "SSH_PORT": true, "SSH_USER": true,
	"JUMP_HOST": true, "JUMP_PORT": true, "JUMP_USER": true,
	"ENTRY_HOST": true, "ENTRY_PORT": true, "SINGBOX_OUTBOUND": true,
	"EXPECTED_EGRESS": true, "EXPECTED_COUNTRY": true,
	"PF_ANCHOR": true, "AI_NETS": true, "BYPASS_DNS": true,
}

// SameProfile compares only profileKeys. The launch still pins the live
// config as a whole, so local settings take effect without a switch.
func (cfg EffectiveConfig) SameProfile(other EffectiveConfig) bool {
	identity := func(config EffectiveConfig) map[string]string {
		kept := map[string]string{}
		for _, line := range strings.Split(string(config), "\n") {
			key, value, _ := strings.Cut(line, "=")
			if profileKeys[key] {
				kept[key] = value
			}
		}
		return kept
	}
	a, b := identity(cfg), identity(other)
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if other, ok := b[key]; !ok || other != value {
			return false
		}
	}
	return true
}

// Command runs the Tunlock CLI against its installed configuration. A
// TUNLOCK_CONF inherited from an earlier `tunlock run` names a snapshot that
// is gone by now; with it every status and config call fails.
func Command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = InstalledEnv()
	return cmd
}

// InstalledEnv is this process's environment without TUNLOCK_CONF.
func InstalledEnv() []string {
	env := os.Environ()
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, "TUNLOCK_CONF=") {
			out = append(out, kv)
		}
	}
	return out
}

func ConfigValues(ctx context.Context, bin, path string) (EffectiveConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "config")
	cmd.Env = append(InstalledEnv(), "TUNLOCK_CONF="+path)
	data, err := cmd.Output()
	if err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) {
			if detail := strings.TrimSpace(string(status.Stderr)); detail != "" {
				return "", fmt.Errorf("invalid Tunlock configuration: %s", strings.ReplaceAll(detail, path, "config"))
			}
		}
		return "", fmt.Errorf("could not validate Tunlock configuration: %w", err)
	}
	s, _, _ := strings.Cut(string(data), "\nTUN_IFACE=")
	if !strings.Contains("\n"+s, "\nPF_ANCHOR=") {
		return "", errors.New("Tunlock did not return an effective configuration")
	}
	return EffectiveConfig(s), nil
}

func (cfg EffectiveConfig) Anchor() string {
	for _, line := range strings.Split(string(cfg), "\n") {
		if value, ok := strings.CutPrefix(line, "PF_ANCHOR="); ok {
			return value
		}
	}
	return ""
}

// ProfileConfig is the effective configuration a Claude profile names: a
// config file path, or the config text kept in the vault.
func ProfileConfig(ctx context.Context, bin, path, text string) (EffectiveConfig, error) {
	if path != "" {
		return ConfigValues(ctx, bin, path)
	}
	staged, err := StageConfig(text)
	if err != nil {
		return "", err
	}
	defer os.Remove(staged)
	return ConfigValues(ctx, bin, staged)
}

// StageInstalled snapshots the installed configuration for `tunlock run`,
// which binds a launch to the exact bytes it checked. It returns the
// snapshot path, which the caller removes once the command has started its
// work, the snapshot's sha256 (the hash the guard reports while it runs that
// configuration) and its effective values for the caller to match.
func StageInstalled(ctx context.Context, bin, installed string) (path, pin string, got EffectiveConfig, err error) {
	config, err := ReadConfig(installed)
	if err != nil {
		return "", "", "", err
	}
	if path, err = StageConfig(config); err != nil {
		return "", "", "", err
	}
	if got, err = ConfigValues(ctx, bin, path); err != nil {
		os.Remove(path)
		return "", "", "", err
	}
	sum := sha256.Sum256([]byte(config))
	return path, hex.EncodeToString(sum[:]), got, nil
}

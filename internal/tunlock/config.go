package tunlock

import (
	"context"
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

// SameProfile ignores locally edited route exceptions, but still matches the
// exit, firewall, AI ranges and DNS. The launch must pin the live config.
func (cfg EffectiveConfig) SameProfile(other EffectiveConfig) bool {
	withoutRoutes := func(config EffectiveConfig) string {
		var kept []string
		for _, line := range strings.Split(string(config), "\n") {
			if !strings.HasPrefix(line, "BYPASS_NETS=") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	return withoutRoutes(cfg) == withoutRoutes(other)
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

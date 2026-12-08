package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hunbow-n/ithildin/internal/vault"
)

const claudeShellMarker = "# Ithildin Claude profile"

func installClaudeShell() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	bin := filepath.Join(vault.Dir(), "bin", "ithil")
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("find installed Ithildin CLI for the Claude launcher: %w", err)
	}
	return installClaudeShellFor(home, os.Getenv("SHELL"), os.Getenv("ZDOTDIR"), os.Getenv("XDG_CONFIG_HOME"), bin)
}

func installClaudeShellFor(home, shell, zshDir, configDir, bin string) error {
	posix := "'" + strings.ReplaceAll(bin, "'", "'\"'\"'") + "'"
	block := "\n" + claudeShellMarker + "\nunalias claude 2>/dev/null || true\nclaude() {\n    " + posix + " claude launch \"$@\"\n}\n"
	var files []string
	switch filepath.Base(shell) {
	case ".", "", "zsh":
		if zshDir == "" {
			zshDir = home
		}
		files = []string{filepath.Join(zshDir, ".zshrc")}
	case "bash":
		login := filepath.Join(home, ".bash_profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			p := filepath.Join(home, name)
			if _, err := os.Stat(p); err == nil {
				login = p
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		files = []string{filepath.Join(home, ".bashrc"), login}
	case "fish":
		if configDir == "" {
			configDir = filepath.Join(home, ".config")
		}
		dir := filepath.Join(configDir, "fish", "conf.d")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		fish := "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(bin) + "'"
		block = "\n" + claudeShellMarker + "\nfunction claude\n    " + fish + " claude launch $argv\nend\n"
		files = []string{filepath.Join(dir, "ithildin-claude.fish")}
	default:
		fmt.Fprintln(os.Stderr, "To open the active account in this shell, use ithil claude launch.")
		return nil
	}
	for _, p := range files {
		if err := appendClaudeShellBlock(p, block); err != nil {
			return fmt.Errorf("set up the Claude launcher in %s: %w", p, err)
		}
	}
	return nil
}

func appendClaudeShellBlock(path, block string) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	data, err := io.ReadAll(f)
	if err != nil || strings.Contains(string(data), claudeShellMarker) {
		return err
	}
	_, err = io.WriteString(f, block)
	return err
}

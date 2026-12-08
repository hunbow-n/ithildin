package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeSessionBackupRestoresWithoutSettingsOrOverwrite(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "original")
	target := filepath.Join(dir, "target")
	project := filepath.Join(original, "-project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"chat.jsonl": "transcript", "settings.json": "settings"} {
		if err := os.WriteFile(filepath.Join(project, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	count, err := copyClaudeSessions(original, target)
	if err != nil || count != 1 {
		t.Fatalf("restore = %d, %v", count, err)
	}
	if _, err := os.Stat(filepath.Join(target, "-project", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("settings copied: %v", err)
	}
	if count, err := copyClaudeSessions(original, target); err != nil || count != 0 {
		t.Fatalf("repeat restore = %d, %v", count, err)
	}
	dest := filepath.Join(target, "-project", "chat.jsonl")
	if err := os.WriteFile(dest, []byte("newer transcript"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyClaudeSessions(original, target); err == nil {
		t.Fatal("restore accepted a conflicting transcript")
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "newer transcript" {
		t.Fatalf("existing transcript changed: %q, %v", got, err)
	}
}

func TestFindClaudeInstallsRecognizesBrewNpmAndNative(t *testing.T) {
	home := t.TempDir()
	brew := filepath.Join(home, "brew")
	if err := os.WriteFile(brew, []byte("#!/bin/sh\nprintf '%s\\n' claude claude-code@latest\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	nvm := filepath.Join(home, ".nvm", "versions", "node", "v23", "bin")
	real := filepath.Join(nvm, "..", "lib", "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nvm, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{real, filepath.Join(nvm, "npm")} {
		if err := os.WriteFile(path, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, filepath.Join(nvm, "claude")); err != nil {
		t.Fatal(err)
	}
	native := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(native, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(native, "claude"), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", native+string(os.PathListSeparator)+nvm)
	plan, err := findClaudeInstalls(home, brew)
	if err != nil || len(plan.commands) != 3 {
		t.Fatalf("install plan: %v, %v", plan.commands, err)
	}
	if got := strings.Join(plan.commands[2].Args, " "); !strings.HasSuffix(got, "uninstall -g @anthropic-ai/claude-code") {
		t.Fatalf("unexpected npm command: %s", got)
	}
}

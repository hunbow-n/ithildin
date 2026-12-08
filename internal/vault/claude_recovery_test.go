package vault

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLatestClaudeSessionBackup(t *testing.T) {
	dir := t.TempDir()
	if got, err := LatestClaudeSessionBackup(dir); err != nil || got != "" {
		t.Fatalf("first run: %q, %v", got, err)
	}

	reset := filepath.Join(dir, "claude-recovery", "reset-completed")
	projects := filepath.Join(reset, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := LatestClaudeSessionBackup(dir); err != nil || got != "" {
		t.Fatalf("unfinished backup: %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(reset, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LatestClaudeSessionBackup(dir); err != nil || got != projects {
		t.Fatalf("completed backup: %q, %v", got, err)
	}
}

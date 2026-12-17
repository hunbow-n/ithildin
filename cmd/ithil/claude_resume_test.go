package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResumeSessionID(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--resume", "abc-123"}, "abc-123"},
		{[]string{"--resume=abc_123"}, "abc_123"},
		{[]string{"-p", "hi", "-r", "abc"}, "abc"},
		{[]string{"--resume"}, ""},
		{[]string{"--resume", "../../etc/passwd"}, ""},
		{[]string{"--", "--resume", "abc"}, ""},
		{[]string{"--continue"}, ""},
	} {
		if got := resumeSessionID(tt.args); got != tt.want {
			t.Errorf("resumeSessionID(%q) = %q, want %q", tt.args, got, tt.want)
		}
	}
}

func TestBringClaudeSession(t *testing.T) {
	root := t.TempDir()
	active := filepath.Join(root, "usa", "config")
	other := filepath.Join(root, "niderland", "config")
	legacy := filepath.Join(root, "home", ".claude")
	write := func(path, body string, age time.Duration) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(other, "projects", "-repo", "s1.jsonl"), "newer", time.Minute)
	write(filepath.Join(legacy, "projects", "-repo", "s1.jsonl"), "older", time.Hour)
	sources := []string{active, other, legacy}

	from, err := bringClaudeSession(active, "s1", sources)
	if err != nil || from != filepath.Join(other, "projects", "-repo", "s1.jsonl") {
		t.Fatalf("bring: from %q, err %v", from, err)
	}
	if b, err := os.ReadFile(filepath.Join(active, "projects", "-repo", "s1.jsonl")); err != nil || string(b) != "newer" {
		t.Fatalf("copied transcript = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(other, "projects", "-repo", "s1.jsonl")); err != nil {
		t.Fatal("source transcript must stay")
	}

	// The active account already has it: nothing is copied or rewritten.
	write(filepath.Join(other, "projects", "-repo", "s1.jsonl"), "changed", 0)
	if from, err := bringClaudeSession(active, "s1", sources); err != nil || from != "" {
		t.Fatalf("second bring: from %q, err %v", from, err)
	}
	if b, _ := os.ReadFile(filepath.Join(active, "projects", "-repo", "s1.jsonl")); string(b) != "newer" {
		t.Fatalf("existing transcript rewritten: %q", b)
	}

	if from, err := bringClaudeSession(active, "missing", sources); err != nil || from != "" {
		t.Fatalf("missing: from %q, err %v", from, err)
	}

	// Symlinked transcripts in a source account are ignored.
	target := filepath.Join(root, "outside.jsonl")
	write(target, "secret", 0)
	link := filepath.Join(other, "projects", "-repo", "s2.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if from, err := bringClaudeSession(active, "s2", sources); err != nil || from != "" {
		t.Fatalf("symlink: from %q, err %v", from, err)
	}
}

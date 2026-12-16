package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/chats"
)

func TestSyncClaudeArchive(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		warnings  []string
		wantError string
	}{
		{
			name:     "unrelated OpenCode import failure",
			status:   http.StatusOK,
			warnings: []string{"opencode: sqlite3: SQL logic error: no such table: session_v2"},
		},
		{
			name:      "Claude import failure after OpenCode warning",
			status:    http.StatusOK,
			warnings:  []string{"opencode: no such table: session_v2", "claude profiles: permission denied"},
			wantError: "Claude chat archive: claude profiles: permission denied",
		},
		{
			name:      "archive unavailable",
			status:    http.StatusServiceUnavailable,
			wantError: "sync chat archive:",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/chats/sync" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tt.status)
				if err := json.NewEncoder(w).Encode(chats.Report{Errors: tt.warnings}); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()

			err := syncClaudeArchive(&client{base: srv.URL, http: srv.Client()})
			if tt.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Errorf("got error %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestClaudeProfileClearsOnlyItsCache(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	for _, name := range []string{"cache", "projects"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "fixture"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanClaudeCache(dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "projects", "fixture"), filepath.Join(filepath.Dir(dir), "cache-previous", "fixture")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(err) {
		t.Fatalf("cache still exists or stat failed: %v", err)
	}
	if err := cleanClaudeCache(dir); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeEnvironmentKeepsResumeArguments(t *testing.T) {
	args := claudeEnvironment("/path with spaces", "/usr/bin/claude", []string{"--resume", "chat-id"})
	want := []string{"BROWSER=/usr/bin/false", "CLAUDE_CONFIG_DIR=/path with spaces", "/usr/bin/claude", "--resume", "chat-id"}
	if !slices.Equal(args[len(args)-len(want):], want) {
		t.Fatalf("unexpected launcher arguments: %q", args)
	}
	if !slices.Contains(args, "TUNLOCK_CONF") {
		t.Fatalf("Claude would inherit the removed Tunlock snapshot: %q", args)
	}
}

func TestClaudeSessionsShareProfileButBlockSwitching(t *testing.T) {
	t.Setenv("ITHIL_HOME", t.TempDir())
	switchLock, err := lockClaudeMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	defer switchLock.Close()
	if competing, err := lockClaudeSession(); err == nil {
		competing.Close()
		t.Fatal("a session opened during a switch")
	}
	if err := writeActiveClaudeProfile("usa"); err != nil {
		t.Fatal(err)
	}
	if err := shareClaudeProfileLock(switchLock, "usa"); err != nil {
		t.Fatal(err)
	}
	secondSession, err := lockClaudeSession()
	if err != nil {
		t.Fatal(err)
	}
	defer secondSession.Close()
	if competing, err := lockClaudeMaintenance(); err == nil {
		competing.Close()
		t.Fatal("a switch started while sessions were running")
	}
}

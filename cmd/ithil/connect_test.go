package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestCheckLaunchdHome(t *testing.T) {
	t.Setenv("ITHIL_HOME", "")
	if err := checkLaunchdHome(); err != nil {
		t.Fatalf("default home: %v", err)
	}
	t.Setenv("ITHIL_HOME", vault.DefaultDir()+"/")
	if err := checkLaunchdHome(); err != nil {
		t.Fatalf("default home set explicitly: %v", err)
	}
	t.Setenv("ITHIL_HOME", t.TempDir())
	if err := checkLaunchdHome(); err == nil {
		t.Fatal("separate home must not touch launchd")
	}
}

func TestOpenCodeServersReadBothFilesAndSchemas(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"opencode.json": `{"mcp": {"servers": {
			"docs": {"type": "remote", "url": "https://docs.example/mcp", "headers": {"X-Key": "k"}},
			"ithildin": {"type": "remote", "url": "http://127.0.0.1:1/mcp"}}}}`,
		"opencode.jsonc": "{\n // legacy 1.x entries\n \"mcp\": {\n  \"notes\": {\"type\": \"local\", \"command\": [\"npx\", \"-y\", \"notes-mcp\"], \"environment\": {\"TOKEN\": \"t\"}, \"enabled\": false},\n },\n}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := opencodeServers(home)
	if err != nil {
		t.Fatal(err)
	}
	if d := got["docs"]; d.URL != "https://docs.example/mcp" || d.Headers["X-Key"] != "k" || d.Disabled {
		t.Fatalf("docs: %+v", d)
	}
	if n := got["notes"]; n.Command != "npx" || !slices.Equal(n.Args, []string{"-y", "notes-mcp"}) || n.Env["TOKEN"] != "t" || !n.Disabled {
		t.Fatalf("notes: %+v", n)
	}
	if len(got) != 3 { // ithildin is listed here and skipped by cmdImport
		t.Fatalf("servers: %+v", got)
	}
}

func TestAntigravityServersReadBothFilesAndSchemas(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, ".gemini", "antigravity", "mcp_config.json")
	current := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	for p, body := range map[string]string{
		legacy: `{"mcpServers":{
			"docs":{"url":"https://old.example/mcp"},
			"notes":{"command":"npx","args":["-y","notes-mcp"],"env":{"TOKEN":"t"},"disabled":true}
		}}`,
		current: `{"mcpServers":{
			"docs":{"serverUrl":"https://new.example/mcp","headers":{"X-Key":"k"}},
			"ithildin":{"serverUrl":"http://127.0.0.1:1/mcp"}
		}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := antigravityServers(home)
	if err != nil {
		t.Fatal(err)
	}
	if d := got["docs"]; d.URL != "https://new.example/mcp" || d.Headers["X-Key"] != "k" || d.Disabled {
		t.Fatalf("docs: %+v", d)
	}
	if n := got["notes"]; n.Command != "npx" || !slices.Equal(n.Args, []string{"-y", "notes-mcp"}) || n.Env["TOKEN"] != "t" || !n.Disabled {
		t.Fatalf("notes: %+v", n)
	}
	if len(got) != 3 { // ithildin is listed here and skipped by cmdImport
		t.Fatalf("servers: %+v", got)
	}
}

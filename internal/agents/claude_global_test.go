package agents

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

const proxySettings = `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:1/anthropic/` + tok + `"}}`

func TestTrimGlobalClaudeKeepsOnlyMCPServers(t *testing.T) {
	e := home(t)
	write(t, e.path(".claude.json"), `{"userID":"u","oauthAccount":{"emailAddress":"a@b"},"projects":{"/x":{}},
		"mcpServers":{"ithildin":{"type":"http","url":"http://127.0.0.1:1/mcp"},"other":{"url":"http://other.test"}}}`)
	write(t, e.path(".claude.json.ithildin.bak"), `{}`)
	write(t, e.path(".claude", "settings.json"), proxySettings)
	write(t, e.path(".claude", "backups", ".claude.json.backup.1"), `{}`)

	if err := e.TrimGlobalClaude(); err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal([]byte(read(t, e.path(".claude.json"))), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got["mcpServers"]) != 2 {
		t.Fatalf("want only both MCP servers, got %v", got)
	}
	for _, p := range []string{e.path(".claude.json.ithildin.bak"), e.path(".claude")} {
		if exists(p) {
			t.Errorf("%s should be removed", p)
		}
	}
}

func TestTrimGlobalClaudeWithoutMCPServersRemovesFile(t *testing.T) {
	e := home(t)
	write(t, e.path(".claude.json"), `{"userID":"u","mcpServers":{}}`)
	if err := e.TrimGlobalClaude(); err != nil {
		t.Fatal(err)
	}
	if exists(e.path(".claude.json")) {
		t.Fatal("a config without MCP servers must not remain")
	}
}

func TestTrimGlobalClaudeKeepsUserSettings(t *testing.T) {
	e := home(t)
	settings := e.path(".claude", "settings.json")
	write(t, settings, `{"model":"opus","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:1/anthropic/`+tok+`"}}`)
	rules := e.path(".claude", "CLAUDE.md")
	write(t, rules, "rules")

	if err := e.TrimGlobalClaude(); err != nil {
		t.Fatal(err)
	}
	if !exists(rules) || read(t, settings) == "" {
		t.Fatal("user's rules or settings were removed")
	}
	if s := read(t, settings); json.Valid([]byte(s)) && strings.Contains(s, ProxyMarker) {
		t.Fatal("stale Ithildin proxy left in user settings")
	}
}

func TestClaudeGlobalMCPWritesOnlyMCPAndNeverMasks(t *testing.T) {
	e := home(t)
	a := e.ClaudeGlobalMCP()
	if err := a.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if err := a.EnableMasking("http://127.0.0.1:1/anthropic/" + tok); err != nil {
		t.Fatal(err)
	}
	if err := e.TrimGlobalClaude(); err != nil {
		t.Fatal(err)
	}
	st := a.Status()
	if !st.MCP || st.MCPToken != tok || st.CanMask || st.Masking {
		t.Fatalf("unexpected status %+v", st)
	}
	if exists(e.path(".claude")) {
		t.Fatal("global ~/.claude was created")
	}
}

func TestTrimGlobalClaudeOnEmptyHome(t *testing.T) {
	if err := home(t).TrimGlobalClaude(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPServersSurviveAnUninstallerRemovingTheFile(t *testing.T) {
	e := home(t)
	write(t, e.path(".claude.json"), `{"userID":"u","mcpServers":{"ithildin":{"url":"http://127.0.0.1:1/mcp"},"other":{"url":"http://other.test"}}}`)
	servers, err := e.GlobalClaudeMCPServers()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.path(".claude.json")); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(e.TrimGlobalClaude(), e.RestoreGlobalClaudeMCP(servers)); err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal([]byte(read(t, e.path(".claude.json"))), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["mcpServers"]["ithildin"] == nil || got["mcpServers"]["other"] == nil {
		t.Fatalf("MCP servers were not restored: %v", got)
	}
}

func TestRestoreGlobalClaudeMCPKeepsNewerEntry(t *testing.T) {
	e := home(t)
	write(t, e.path(".claude.json"), `{"mcpServers":{"ithildin":{"url":"new"}}}`)
	if err := e.RestoreGlobalClaudeMCP(map[string]any{"ithildin": map[string]any{"url": "old"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, e.path(".claude.json")), `"new"`) {
		t.Fatal("restore replaced an entry the file still had")
	}
}

// Per-account Claude leaves no ~/.claude and may have no claude binary
// on the search path; ~/.claude.json alone still needs its MCP entry.
func TestClaudeGlobalMCPInstalledWithOnlyClaudeJSON(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !(Env{Home: home}).ClaudeGlobalMCP().Installed() {
		t.Fatal("global MCP config with only ~/.claude.json counts as not installed")
	}
}

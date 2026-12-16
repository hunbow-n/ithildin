package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestClaudeProfileManualCascade(t *testing.T) {
	if _, err := os.Stat(tunlock.InstalledCLI); err != nil {
		t.Skip("installed Tunlock parser is unavailable")
	}
	env := setup(t)
	input := vault.ClaudeProfile{
		Name: "work", Email: "test@example.com",
		TunlockConfigText: strings.Join([]string{
			"UPSTREAM=ssh", "VPS_IP=203.0.113.10", "SSH_USER=developer",
			`SSH_FORWARD="-D 127.0.0.1:1080"`, "JUMP_HOST=198.51.100.10",
			"JUMP_USER=relay", "EXPECTED_EGRESS=203.0.113.10", "TUN_ENGINE=sing-box",
			"TUN_ADDR=172.19.0.1",
		}, "\n"),
	}
	const path = "/api/claude-profiles"
	var saved vault.ClaudeProfile
	if status := env.api(t, http.MethodPut, path, input, &saved); status != http.StatusOK {
		t.Fatalf("save: HTTP %d", status)
	}
	if saved.TunlockConfigText != "" {
		t.Fatal("save response exposed configuration")
	}
	var listed []vault.ClaudeProfile
	if status := env.api(t, http.MethodGet, path, nil, &listed); status != http.StatusOK || len(listed) != 1 || listed[0].TunlockConfigText != "" {
		t.Fatalf("list: HTTP %d, count %d", status, len(listed))
	}
	if status := env.api(t, http.MethodGet, path+"/work", nil, &saved); status != http.StatusOK || saved.TunlockConfigText != input.TunlockConfigText {
		t.Fatalf("fetch saved config: HTTP %d, content equal %t", status, saved.TunlockConfigText == input.TunlockConfigText)
	}
	input.TunlockConfigText += "\nUNKNOWN_KEY=1"
	if status := env.api(t, http.MethodPut, path, input, nil); status != http.StatusBadRequest {
		t.Fatalf("invalid update: HTTP %d", status)
	}
}

func TestClaudeProfileListMarksActiveAccount(t *testing.T) {
	env := setup(t)
	if err := env.d.Store.Update(func(st *vault.State) error {
		st.ClaudeProfiles = map[string]vault.ClaudeProfile{
			"personal": {Name: "personal", Email: "personal@example.com"},
			"work":     {Name: "work", Email: "work@example.com"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, current := range []string{"", "work", "removed"} {
		if current != "" {
			path := filepath.Join(env.d.Dir, "claude-active-profile")
			if err := os.WriteFile(path, []byte(current+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var profiles []struct {
			Name   string `json:"name"`
			Active bool   `json:"active"`
		}
		if status := env.api(t, http.MethodGet, "/api/claude-profiles", nil, &profiles); status != http.StatusOK || len(profiles) != 2 {
			t.Fatalf("list profiles: HTTP %d, count %d", status, len(profiles))
		}
		for _, profile := range profiles {
			if profile.Active != (profile.Name == current) {
				t.Errorf("active file %q: profile %q has active=%t", current, profile.Name, profile.Active)
			}
		}
	}
}

func TestClaudeAccountTitleDoesNotBecomeAFilePath(t *testing.T) {
	if _, err := os.Stat(tunlock.InstalledCLI); err != nil {
		t.Skip("installed Tunlock parser is unavailable")
	}
	env := setup(t)
	input := vault.ClaudeProfile{
		DisplayName: "Нидерланды / работа", Email: "test@example.com",
		TunlockConfigText: "UPSTREAM=proxy\nPROXY_HOST=198.51.100.10\nPROXY_PORT=1080\nTUN_ADDR=172.19.0.1\n",
	}
	const path = "/api/claude-profiles"
	var saved vault.ClaudeProfile
	if status := env.api(t, http.MethodPut, path, input, &saved); status != http.StatusOK {
		t.Fatalf("save: HTTP %d", status)
	}
	if saved.DisplayName != input.DisplayName || !claudeProfileName.MatchString(saved.Name) {
		t.Fatalf("title did not stay separate from profile id: %+v", saved)
	}
	id := saved.Name
	if status := env.api(t, http.MethodPatch, path+"/"+id, map[string]string{"display_name": "Нидерланды, офис"}, &saved); status != http.StatusOK {
		t.Fatalf("rename: HTTP %d", status)
	}
	if saved.Name != id || saved.DisplayName != "Нидерланды, офис" {
		t.Fatalf("rename changed id or missed title: %+v", saved)
	}
}

func TestClaudeProfileIntegrationKeepsLoginAndConnectsMCP(t *testing.T) {
	env := setup(t)
	const name = "work"
	if err := env.d.Store.Update(func(st *vault.State) error {
		st.Settings.Integrations = map[string]bool{"claude": true}
		st.ClaudeProfiles = map[string]vault.ClaudeProfile{name: {Name: name, Email: "test@example.com"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := vault.ClaudeProfileDir(env.d.Dir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".claude.json")
	if err := os.WriteFile(path, []byte(`{"oauthAccount":{"emailAddress":"test@example.com"},"mcpServers":{"other":{"url":"http://other.test"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const endpoint = "/api/claude-profiles/work/integration"
	if status := env.api(t, http.MethodPost, endpoint, nil, nil); status != http.StatusNoContent {
		t.Fatalf("configure profile integration: HTTP %d", status)
	}
	agent := env.d.claudeProfileIntegration(name)
	first := agent.Status()
	if !first.MCP || !first.Masking {
		t.Fatal("missing MCP or masking")
	}
	if _, err := env.client(t, first.MCPToken).ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if status := env.api(t, http.MethodPost, endpoint, nil, nil); status != http.StatusNoContent {
		t.Fatalf("reconfigure profile integration: HTTP %d", status)
	}
	if agent.Status().MCPToken != first.MCPToken {
		t.Fatal("reconfiguration rotated an active token")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "test@example.com") || !strings.Contains(string(raw), "http://other.test") {
		t.Fatal("existing login or another MCP server was lost")
	}
	if err := env.d.Store.Update(func(st *vault.State) error {
		delete(st.Settings.Integrations, "claude")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.d.revokeClaudeProfileIntegrations()
	if _, err := env.d.Store.Authenticate(first.MCPToken); err == nil {
		t.Fatal("disabled token still authenticated")
	}
	if status := env.api(t, http.MethodPost, endpoint, nil, nil); status != http.StatusNoContent {
		t.Fatalf("disable profile integration: HTTP %d", status)
	}
	if st := agent.Status(); st.MCP || st.Masking {
		t.Fatal("disabled profile still contains Ithildin settings")
	}
}

func TestClaudeAccountRulesCopyOnlyOnRequest(t *testing.T) {
	env := setup(t)
	if err := env.d.Store.Update(func(s *vault.State) error {
		s.ClaudeProfiles = map[string]vault.ClaudeProfile{
			"old": {Name: "old", Email: "old@example.com"},
			"new": {Name: "new", Email: "new@example.com"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oldDir := vault.ClaudeProfileDir(env.d.Dir, "old")
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "CLAUDE.md"), []byte("rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	newRules := filepath.Join(vault.ClaudeProfileDir(env.d.Dir, "new"), "CLAUDE.md")

	var sources []struct {
		ID      string
		Summary vault.ClaudePortable
	}
	if status := env.api(t, http.MethodGet, "/api/claude-profiles/config/sources", nil, &sources); status != http.StatusOK || len(sources) != 2 {
		t.Fatalf("sources: HTTP %d %+v", status, sources)
	}
	if _, err := os.Stat(newRules); err == nil {
		t.Fatal("listing sources copied rules")
	}
	if status := env.api(t, http.MethodPost, "/api/claude-profiles/new/copy-config", map[string]string{"from": "new"}, nil); status != http.StatusBadRequest {
		t.Fatalf("copy into itself: HTTP %d", status)
	}
	if status := env.api(t, http.MethodPost, "/api/claude-profiles/new/copy-config", map[string]string{"from": "../old"}, nil); status != http.StatusBadRequest {
		t.Fatalf("path as source: HTTP %d", status)
	}
	var report vault.ClaudeCopyReport
	if status := env.api(t, http.MethodPost, "/api/claude-profiles/new/copy-config", map[string]string{"from": "old"}, &report); status != http.StatusOK || report.Copied != 1 {
		t.Fatalf("copy: HTTP %d %+v", status, report)
	}
	if b, err := os.ReadFile(newRules); err != nil || string(b) != "rules" {
		t.Fatalf("copied rules: %q %v", b, err)
	}
}

func TestClaudeIntegrationWithActiveAccountRemovesGlobalConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	env := setup(t)
	const name = "work"
	if err := env.d.Store.Update(func(st *vault.State) error {
		st.ClaudeProfiles = map[string]vault.ClaudeProfile{name: {Name: name, Email: "test@example.com"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vault.ClaudeProfileDir(env.d.Dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.d.Dir, "claude-active-profile"), []byte(name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(global, []byte(`{"userID":"u","projects":{"/x":{}},"mcpServers":{"other":{"url":"http://other.test"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := env.d.SetIntegration("claude", true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "claude" || !got.MCP || !got.Masking {
		t.Fatalf("active account not configured: %+v", got.Status)
	}
	if !claudeSwitchOn(env.d) {
		t.Fatal("the agents list shows Claude off while it is on")
	}
	var cfg map[string]map[string]any
	raw, err := os.ReadFile(global)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg) != 1 || cfg["mcpServers"]["other"] == nil || cfg["mcpServers"]["ithildin"] == nil {
		t.Fatalf("~/.claude.json must keep only its MCP servers, got %s", raw)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Fatal("integration recreated the global ~/.claude")
	}
	before := string(raw)
	env.d.keepGlobalClaudeMCP(true)
	if raw, _ := os.ReadFile(global); string(raw) != before {
		t.Fatal("repair rewrote a valid MCP connection")
	}

	if _, err := env.d.SetIntegration("claude", false); err != nil {
		t.Fatal(err)
	}
	if claudeSwitchOn(env.d) {
		t.Fatal("the agents list shows Claude on after it was turned off")
	}
	raw, _ = os.ReadFile(global)
	if strings.Contains(string(raw), "ithildin") || !strings.Contains(string(raw), "other.test") {
		t.Fatalf("turning off must drop only Ithildin's MCP entry, got %s", raw)
	}
}

// A Mac without Tunlock: an account with no configuration is saved without
// asking Tunlock anything and is listed as direct.
func TestClaudeProfileWithoutTunlock(t *testing.T) {
	env := setup(t)
	const path = "/api/claude-profiles"
	input := vault.ClaudeProfile{Name: "home", DisplayName: "Home", Email: "home@example.org"}
	if status := env.api(t, http.MethodPut, path, input, nil); status != http.StatusOK {
		t.Fatalf("save: HTTP %d", status)
	}
	var listed []struct {
		vault.ClaudeProfile
		Direct bool `json:"direct"`
	}
	if status := env.api(t, http.MethodGet, path, nil, &listed); status != http.StatusOK || len(listed) != 1 || !listed[0].Direct {
		t.Fatalf("list: HTTP %d %+v", status, listed)
	}
	var saved vault.ClaudeProfile
	if status := env.api(t, http.MethodGet, path+"/home", nil, &saved); status != http.StatusOK || !saved.Direct() {
		t.Fatalf("fetch: HTTP %d %+v", status, saved)
	}
}

func claudeSwitchOn(d *Daemon) bool {
	for _, it := range d.Integrations() {
		if it.Name == "claude" {
			return it.Enabled
		}
	}
	return false
}

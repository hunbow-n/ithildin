package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeStatusLineKeepsUserSettings(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	scripts := filepath.Join(dir, "Application Support", "claude-statusline")
	user := `{"theme":"auto","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`
	if err := os.WriteFile(settings, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InstallClaudeStatusLineScripts(scripts, true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(scripts, statusLineFile))
	if !strings.Contains(string(b), "LANG_RU=1") {
		t.Fatalf("language not set in script")
	}

	for i := 0; i < 2; i++ { // the second run must not add duplicates
		if err := SetClaudeStatusLine(settings, scripts, true); err != nil {
			t.Fatal(err)
		}
	}
	m, _ := readJSON(settings)
	sl, _ := m["statusLine"].(map[string]any)
	if cmd, _ := sl["command"].(string); !strings.Contains(cmd, "'"+filepath.Join(scripts, statusLineFile)+"'") {
		t.Fatalf("status line command = %q", cmd)
	}
	hooks := m["hooks"].(map[string]any)
	if n := len(hooks["Stop"].([]any)); n != 2 {
		t.Fatalf("Stop hooks = %d, want the user's and ours", n)
	}
	if len(hooks["PreToolUse"].([]any)) != 1 {
		t.Fatalf("PreToolUse hook duplicated")
	}

	if err := SetClaudeStatusLine(settings, scripts, false); err != nil {
		t.Fatal(err)
	}
	m, _ = readJSON(settings)
	if _, ok := m["statusLine"]; ok {
		t.Fatalf("status line left after turning off")
	}
	hooks = m["hooks"].(map[string]any)
	if len(hooks) != 1 || len(hooks["Stop"].([]any)) != 1 || m["theme"] != "auto" {
		t.Fatalf("user settings changed: %v", m)
	}
}

func TestClaudeStatusLineLeavesOwnStatusLine(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	own := `{"statusLine":{"type":"command","command":"~/my.sh"}}`
	if err := os.WriteFile(settings, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{true, false} {
		if err := SetClaudeStatusLine(settings, dir, on); err != nil {
			t.Fatal(err)
		}
		m, _ := readJSON(settings)
		if m["statusLine"].(map[string]any)["command"] != "~/my.sh" {
			t.Fatalf("user's status line replaced (on=%v)", on)
		}
	}
}

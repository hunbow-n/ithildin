package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstructionBlockChangesOnlyItself(t *testing.T) {
	home := t.TempDir()
	e := Env{Home: home}
	codex, qwen := filepath.Join(home, ".codex", "AGENTS.md"), filepath.Join(home, ".qwen", "QWEN.md")
	own := "# Mine\n\nKeep answers short.\n"
	write(t, codex, own)
	// Qwen has no instructions file yet: Ithildin creates it in ~/.qwen.
	if err := os.MkdirAll(filepath.Join(home, ".qwen"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target func() InstructionTarget
		path   string
		before string
	}{{e.CodexInstructions, codex, own}, {e.QwenInstructions, qwen, ""}} {
		for i := 0; i < 2; i++ { // connecting again must not add a second block
			if err := tc.target().Apply("Use git carefully.", true); err != nil {
				t.Fatal(err)
			}
		}
		got := read(t, tc.path)
		if strings.Count(got, blockBegin) != 1 || !strings.HasPrefix(got, tc.before) || !strings.Contains(got, "Use git carefully.") {
			t.Fatalf("%s after connect:\n%s", tc.path, got)
		}
		if !tc.target().Connected {
			t.Fatalf("%s not reported connected", tc.path)
		}
		if err := tc.target().Apply("Run the tests.", true); err != nil {
			t.Fatal(err)
		}
		if got := read(t, tc.path); strings.Contains(got, "git carefully") || !strings.Contains(got, "Run the tests.") {
			t.Fatalf("%s after update:\n%s", tc.path, got)
		}
		if err := tc.target().Apply("Run the tests.", false); err != nil {
			t.Fatal(err)
		}
		if got := read(t, tc.path); got != tc.before {
			t.Fatalf("%s after disconnect = %q, want %q", tc.path, got, tc.before)
		}
	}
}

func TestInstructionBlockKeepsSymlinkAndUserTextAround(t *testing.T) {
	home := t.TempDir()
	shared := filepath.Join(home, ".agents", "AGENTS.md")
	write(t, shared, "top\n")
	link := filepath.Join(home, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(link), 0o700)
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	e := Env{Home: home}
	if err := e.CodexInstructions().Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	if l, err := os.Lstat(link); err != nil || l.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced by a file")
	}
	// The user writes below Ithildin's block; disconnecting keeps both parts.
	write(t, shared, read(t, shared)+"\nbottom\n")
	if err := e.CodexInstructions().Apply("rules", false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, shared); got != "top\nbottom\n" {
		t.Fatalf("after disconnect = %q", got)
	}
}

func TestCodexBlockFollowsOverride(t *testing.T) {
	home := t.TempDir()
	e := Env{Home: home}
	main, over := filepath.Join(home, ".codex", "AGENTS.md"), filepath.Join(home, ".codex", "AGENTS.override.md")
	write(t, main, "main\n")
	if err := e.CodexInstructions().Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	// With an override Codex ignores AGENTS.md: the block moves.
	write(t, over, "override\n")
	if err := e.CodexInstructions().Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	if read(t, main) != "main\n" || !hasBlock(over) {
		t.Fatalf("main = %q, override = %q", read(t, main), read(t, over))
	}
}

func TestQwenBlockUsesConfiguredFileName(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, ".qwen", "settings.json"), `{"context":{"fileName":["AGENTS.md","QWEN.md"]}}`)
	if got := (Env{Home: home}).QwenInstructions().Target; got != filepath.Join(home, ".qwen", "AGENTS.md") {
		t.Fatalf("target = %s", got)
	}
	write(t, filepath.Join(home, ".qwen", "settings.json"), `{"context":{"fileName":"../x.md"}}`)
	if got := (Env{Home: home}).QwenInstructions().Target; got != filepath.Join(home, ".qwen", "QWEN.md") {
		t.Fatalf("unsafe name not refused: %s", got)
	}
}

func TestClaudeRulesFileIsIthildinsOnly(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "CLAUDE.md"), "mine\n")
	rules := filepath.Join(dir, claudeRulesFile)
	c := ClaudeInstructions(dir, "work")
	if err := c.Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, rules), "rules") || read(t, filepath.Join(dir, "CLAUDE.md")) != "mine\n" {
		t.Fatalf("rules file = %q", read(t, rules))
	}
	if !ClaudeInstructions(dir, "work").Connected {
		t.Fatal("not reported connected")
	}
	if err := c.Apply("rules", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rules); !os.IsNotExist(err) {
		t.Fatal("rules file left after disconnect")
	}
	// A user's file of the same name is never taken over or removed.
	write(t, rules, "user's\n")
	if err := c.Apply("rules", true); err == nil {
		t.Fatal("user's file overwritten")
	}
	if err := c.Apply("rules", false); err != nil || read(t, rules) != "user's\n" {
		t.Fatalf("user's file changed: %v", err)
	}
}

func TestClaudeSkipsRulesFileWhenCLAUDEmdCarriesBlock(t *testing.T) {
	home := t.TempDir()
	shared := filepath.Join(home, ".agents", "AGENTS.md")
	write(t, shared, "mine\n")
	for _, l := range []string{filepath.Join(home, ".claude", "CLAUDE.md"), filepath.Join(home, ".codex", "AGENTS.md")} {
		_ = os.MkdirAll(filepath.Dir(l), 0o700)
		if err := os.Symlink(shared, l); err != nil {
			t.Fatal(err)
		}
	}
	e := Env{Home: home}
	if err := e.CodexInstructions().Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	c := ClaudeInstructions(filepath.Join(home, ".claude"), "")
	if err := c.Apply("rules", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Target); !os.IsNotExist(err) {
		t.Fatal("Claude would read the rules twice")
	}
	ts := []InstructionTarget{e.CodexInstructions(), ClaudeInstructions(filepath.Join(home, ".claude"), "")}
	LinkShared(ts)
	if !ts[1].Connected || len(ts[0].Files) == 0 || strings.Join(ts[0].Files[0].Shared, ",") != "Claude Code" {
		t.Fatalf("shared file not reported: %+v", ts)
	}
}

func TestDeletedAgentFolderIsNotRecreated(t *testing.T) {
	home := t.TempDir()
	e := Env{Home: home}
	for _, tg := range []InstructionTarget{e.CodexInstructions(), e.QwenInstructions(), ClaudeInstructions(filepath.Join(home, ".claude"), "")} {
		if err := tg.Apply("rules", true); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{".codex", ".qwen", ".claude"} {
		if _, err := os.Stat(filepath.Join(home, d)); !os.IsNotExist(err) {
			t.Fatalf("%s recreated", d)
		}
	}
}

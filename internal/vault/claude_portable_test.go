package vault

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCopyClaudePortableKeepsTargetAndSecrets(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "CLAUDE.md"), "global rules")
	writeFile(t, filepath.Join(src, "skills", "pdf", "SKILL.md"), "skill")
	writeFile(t, filepath.Join(src, "projects", "-work", "memory", "MEMORY.md"), "index")
	writeFile(t, filepath.Join(src, "projects", "-work", "memory", "rule.md"), "new")
	writeFile(t, filepath.Join(src, "projects", "-work", "s1.jsonl"), "session")
	writeFile(t, filepath.Join(src, ".claude.json"), "oauth account")
	writeFile(t, filepath.Join(src, "settings.json"), "{}")
	if err := os.MkdirAll(filepath.Join(src, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(src, "rules", "link.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dst, "projects", "-work", "memory", "MEMORY.md"), "target's own index")

	sum, err := ClaudePortableSummary(src)
	if err != nil || !sum.Instructions || sum.Skills != 1 || sum.Memory != 2 || sum.Rules != 0 || sum.Chats != 1 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	defaults, err := ParseClaudeItems(nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := CopyClaudePortable(src, dst, defaults)
	if err != nil {
		t.Fatal(err)
	}
	if r.Copied != 3 || len(r.Kept) != 0 || len(r.Merged) != 1 || r.Merged[0] != filepath.Join("projects", "-work", "memory", "MEMORY.md") {
		t.Fatalf("report %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "projects", "-work", "memory", "MEMORY.md")); string(b) != "target's own index\nindex\n" {
		t.Fatalf("index not merged: %q", b)
	}
	for _, never := range []string{".claude.json", "settings.json", "projects/-work/s1.jsonl", "rules/link.md"} {
		if _, err := os.Lstat(filepath.Join(dst, never)); err == nil {
			t.Errorf("copied %s", never)
		}
	}
	r, err = CopyClaudePortable(src, dst, defaults)
	if err != nil || r.Copied != 0 || r.Unchanged != 4 || len(r.Merged) != 0 {
		t.Fatalf("second copy %+v %v", r, err)
	}
}

func TestLegacyClaudeConfigNeedsPortableData(t *testing.T) {
	dir := t.TempDir()
	if got := LegacyClaudeConfig(dir, "legacy"); got != "" {
		t.Fatalf("no recovery: %q", got)
	}
	writeFile(t, filepath.Join(dir, "claude-recovery", "global-1", "legacy-claude", "history.jsonl"), "x")
	if got := LegacyClaudeConfig(dir, "legacy"); got != "" {
		t.Fatalf("nothing portable: %q", got)
	}
	want := filepath.Join(dir, "claude-recovery", "reset-2", "legacy-claude")
	writeFile(t, filepath.Join(want, "CLAUDE.md"), "rules")
	if got := LegacyClaudeConfig(dir, "legacy"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// A later split saved an almost empty ~/.claude after the real one: both are
// offered, and plain "legacy" picks the fuller one, not the newer one.
func TestLegacyClaudeConfigsKeepsOlderFullBackup(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "claude-recovery", "reset-1", "legacy-claude")
	writeFile(t, filepath.Join(full, "CLAUDE.md"), "rules")
	writeFile(t, filepath.Join(full, "projects", "-w", "memory", "a.md"), "m")
	writeFile(t, filepath.Join(full, "skills", "x", "SKILL.md"), "s")
	thin := filepath.Join(dir, "claude-recovery", "global-2", "legacy-claude")
	writeFile(t, filepath.Join(thin, "skills", "x", "SKILL.md"), "s")
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(full, old, old); err != nil {
		t.Fatal(err)
	}

	all := LegacyClaudeConfigs(dir)
	if len(all) != 2 || all[0].Path != thin || all[1].Path != full || all[1].ID != "legacy-reset-1" ||
		!all[0].Redundant || all[1].Redundant {
		t.Fatalf("backups %+v", all)
	}
	if got := LegacyClaudeConfig(dir, "legacy"); got != full {
		t.Fatalf("legacy picked %q", got)
	}
	if got := LegacyClaudeConfig(dir, "legacy-global-2"); got != thin {
		t.Fatalf("by id %q", got)
	}
	if got := LegacyClaudeConfig(dir, "legacy-../x"); got != "" {
		t.Fatalf("unknown id resolved to %q", got)
	}
}

func TestCopyClaudePortableOnlyChosenParts(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "CLAUDE.md"), "global rules")
	writeFile(t, filepath.Join(src, "skills", "pdf", "SKILL.md"), "skill")
	writeFile(t, filepath.Join(src, "projects", "-work", "memory", "MEMORY.md"), "index")
	writeFile(t, filepath.Join(src, "projects", "-work", "s1.jsonl"), "session")
	writeFile(t, filepath.Join(src, "projects", "-work", "s1", "subagents", "a.jsonl"), "subagent")
	writeFile(t, filepath.Join(src, "history.jsonl"), "prompts")

	items, err := ParseClaudeItems([]string{"instructions", "chats"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := CopyClaudePortable(src, dst, items)
	if err != nil || r.Copied != 3 {
		t.Fatalf("report %+v %v", r, err)
	}
	for _, want := range []string{"CLAUDE.md", "projects/-work/s1.jsonl", "projects/-work/s1/subagents/a.jsonl"} {
		if _, err := os.Stat(filepath.Join(dst, want)); err != nil {
			t.Errorf("missing %s", want)
		}
	}
	for _, never := range []string{"skills", "projects/-work/memory", "history.jsonl"} {
		if _, err := os.Lstat(filepath.Join(dst, never)); err == nil {
			t.Errorf("copied %s", never)
		}
	}
	if _, err := ParseClaudeItems([]string{"settings"}); err == nil {
		t.Fatal("accepted an unknown part")
	}
}

func TestCopyClaudePortableMergesMemoryIndex(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	idx := filepath.Join("projects", "-w", "memory", "MEMORY.md")
	writeFile(t, filepath.Join(src, idx), "- [Port](port.md) — old wording\n- [Blog](blog.md) — channel\n\n")
	writeFile(t, filepath.Join(src, "projects", "-w", "memory", "blog.md"), "blog")
	writeFile(t, filepath.Join(src, "projects", "-w", "memory", "port.md"), "port")
	writeFile(t, filepath.Join(dst, idx), "- [Prod](prod.md) — ssh\n- [Port](port.md) — new wording")
	writeFile(t, filepath.Join(dst, "projects", "-w", "memory", "port.md"), "own port")
	writeFile(t, filepath.Join(dst, "rules", "a.md"), "own")
	writeFile(t, filepath.Join(src, "rules", "a.md"), "theirs")

	items, _ := ParseClaudeItems(nil)
	r, err := CopyClaudePortable(src, dst, items)
	if err != nil || r.Copied != 1 || len(r.Merged) != 1 || len(r.Kept) != 2 {
		t.Fatalf("report %+v %v", r, err)
	}
	want := "- [Prod](prod.md) — ssh\n- [Port](port.md) — new wording\n- [Blog](blog.md) — channel\n"
	if b, _ := os.ReadFile(filepath.Join(dst, idx)); string(b) != want {
		t.Fatalf("index %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "rules", "a.md")); string(b) != "own" {
		t.Fatalf("overwrote a rule: %q", b)
	}
	r, err = CopyClaudePortable(src, dst, items)
	if err != nil || len(r.Merged) != 0 || r.Copied != 0 {
		t.Fatalf("second copy %+v %v", r, err)
	}
}

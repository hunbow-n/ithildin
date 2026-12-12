package agents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Shared instructions: one set of rules Ithildin hands to the agents the
// user picks, through each agent's global instructions. Only Ithildin's part
// is ever written or removed: a file of its own among Claude's rules, a
// marked block in Codex's and Qwen's instructions file.

const (
	blockBegin = "<!-- ithildin:begin: shared instructions, edit them in Ithildin -->"
	blockEnd   = "<!-- ithildin:end -->"
	ownedHead  = "<!-- Written by Ithildin: shared instructions, edit them in Ithildin. -->"
	// ClaudeRulesFile is Ithildin's file in a Claude config directory.
	claudeRulesFile = "rules/ithildin.md"
)

var blockRe = regexp.MustCompile(`(?s)\n*<!-- ithildin:begin[^\n]*-->\n.*?<!-- ithildin:end -->\n*`)

// InstructionFile is one global instructions file or folder of an agent.
type InstructionFile struct {
	Kind   string   `json:"kind"` // instructions, rules, skills, commands, agents, output-styles, prompts
	Path   string   `json:"path"`
	Real   string   `json:"real,omitempty"`   // where a symlink leads
	Size   int64    `json:"size,omitempty"`   // bytes, for a file
	Count  int      `json:"count,omitempty"`  // entries, for a folder
	Shared []string `json:"shared,omitempty"` // other targets reading the same file
}

// InstructionTarget is one agent (or one Claude account): the global
// instructions it reads and where Ithildin's set goes.
type InstructionTarget struct {
	Agent     string            `json:"agent"` // claude, codex, qwen
	Title     string            `json:"title"`
	Account   string            `json:"account,omitempty"` // Claude account
	Files     []InstructionFile `json:"files"`
	Target    string            `json:"target"`
	Connected bool              `json:"connected"`

	home    string   // the agent's config folder; never created by Ithildin
	owned   bool     // Target is a whole file of Ithildin's, not a block
	carrier string   // Claude's CLAUDE.md: a block there already reaches Claude
	others  []string // files that must not keep a block
}

// ClaudeInstructions describes a Claude config directory: ~/.claude or an
// account's. Ithildin's set goes into rules/ithildin.md, so CLAUDE.md stays
// the user's own.
func ClaudeInstructions(dir, account string) InstructionTarget {
	t := InstructionTarget{Agent: "claude", Title: "Claude Code", Account: account,
		Target: filepath.Join(dir, claudeRulesFile), home: dir, owned: true, carrier: filepath.Join(dir, "CLAUDE.md")}
	t.Files = files(
		"instructions", t.carrier,
		"rules", filepath.Join(dir, "rules"),
		"skills", filepath.Join(dir, "skills"),
		"commands", filepath.Join(dir, "commands"),
		"agents", filepath.Join(dir, "agents"),
		"output-styles", filepath.Join(dir, "output-styles"),
	)
	b, _ := os.ReadFile(t.Target)
	t.Connected = strings.HasPrefix(string(b), ownedHead) || hasBlock(t.carrier)
	return t
}

// CodexInstructions describes ~/.codex. Codex reads AGENTS.override.md
// instead of AGENTS.md when the override has text, so the block goes there.
func (e Env) CodexInstructions() InstructionTarget {
	over, main := e.path(".codex", "AGENTS.override.md"), e.path(".codex", "AGENTS.md")
	t := InstructionTarget{Agent: "codex", Title: "Codex", Target: main, home: e.path(".codex"), others: []string{over}}
	if b, _ := os.ReadFile(over); strings.TrimSpace(blockRe.ReplaceAllString(string(b), "")) != "" {
		t.Target, t.others = over, []string{main}
	}
	t.Files = files(
		"instructions", over,
		"instructions", main,
		"prompts", e.path(".codex", "prompts"),
		"skills", e.path(".codex", "skills"),
		"skills", e.path(".agents", "skills"),
	)
	t.Connected = hasBlock(t.Target)
	return t
}

// QwenInstructions describes ~/.qwen; settings may rename QWEN.md.
func (e Env) QwenInstructions() InstructionTarget {
	t := InstructionTarget{Agent: "qwen", Title: "Qwen Code", Target: e.path(".qwen", e.qwenContextFile()), home: e.path(".qwen")}
	t.Files = files(
		"instructions", t.Target,
		"commands", e.path(".qwen", "commands"),
		"skills", e.path(".qwen", "skills"),
		"skills", e.path(".agents", "skills"),
	)
	t.Connected = hasBlock(t.Target)
	return t
}

// qwenContextFile reads context.fileName (a name or a list of names; the
// first one is used) from ~/.qwen/settings.json.
func (e Env) qwenContextFile() string {
	m, _ := readJSON(e.path(".qwen", "settings.json"))
	ctx, _ := m["context"].(map[string]any)
	name, _ := ctx["fileName"].(string)
	if list, ok := ctx["fileName"].([]any); ok && len(list) > 0 {
		name, _ = list[0].(string)
	}
	if name == "" || name != filepath.Base(name) || name == ".." {
		return "QWEN.md"
	}
	return name
}

// Apply writes Ithildin's part with text, or removes it when on is false or
// text is empty. Everything else in the files is kept.
func (t InstructionTarget) Apply(text string, on bool) error {
	// A config folder the user deleted stays deleted, and holds no block.
	if _, err := os.Stat(t.home); err != nil {
		return nil
	}
	text = strings.TrimSpace(text)
	on = on && text != ""
	var errs []error
	for _, p := range t.others {
		errs = append(errs, setBlock(p, "", false))
	}
	if !t.owned {
		return errors.Join(append(errs, setBlock(t.Target, text, on))...)
	}
	// CLAUDE.md shared with another agent (a symlink) already carries the
	// block; a rules file as well would give Claude the rules twice.
	if hasBlock(t.carrier) {
		on = false
	}
	return errors.Join(append(errs, setOwned(t.Target, text, on))...)
}

// LinkShared notes instructions files that several targets read through
// symlinks, so the user sees where one edit lands in several agents.
func LinkShared(ts []InstructionTarget) {
	readers := map[string][]string{}
	label := func(t InstructionTarget) string {
		if t.Account != "" {
			return t.Title + " (" + t.Account + ")"
		}
		return t.Title
	}
	for _, t := range ts {
		for _, f := range t.Files {
			if f.Kind == "instructions" {
				real := realPath(f.Path)
				readers[real] = append(readers[real], label(t))
			}
		}
	}
	for i := range ts {
		for j, f := range ts[i].Files {
			if f.Kind != "instructions" {
				continue
			}
			for _, l := range readers[realPath(f.Path)] {
				if l != label(ts[i]) {
					ts[i].Files[j].Shared = append(ts[i].Files[j].Shared, l)
				}
			}
		}
	}
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// files lists the existing ones among kind/path pairs.
func files(kv ...string) []InstructionFile {
	out := []InstructionFile{}
	for i := 0; i+1 < len(kv); i += 2 {
		kind, p := kv[i], kv[i+1]
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		f := InstructionFile{Kind: kind, Path: p}
		if l, err := os.Lstat(p); err == nil && l.Mode()&os.ModeSymlink != 0 {
			f.Real = realPath(p)
		}
		if st.IsDir() {
			es, _ := os.ReadDir(p)
			for _, e := range es {
				if !strings.HasPrefix(e.Name(), ".") {
					f.Count++
				}
			}
		} else {
			f.Size = st.Size()
		}
		out = append(out, f)
	}
	return out
}

func hasBlock(p string) bool {
	b, _ := os.ReadFile(p)
	return blockRe.Match(b)
}

// setBlock puts text between Ithildin's markers at the end of p, or takes
// the block out. A symlinked file is written where the link leads.
func setBlock(p, text string, on bool) error {
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s := string(b)
	if loc := blockRe.FindStringIndex(s); loc != nil {
		s = strings.TrimRight(blockRe.ReplaceAllString(s, "\n"), "\n")
		if loc[0] == 0 {
			s = strings.TrimLeft(s, "\n")
		}
		if s != "" {
			s += "\n"
		}
	} else if !on {
		return nil
	}
	if on {
		if s != "" {
			s += "\n"
		}
		s += blockBegin + "\n" + text + "\n" + blockEnd + "\n"
	}
	if s == string(b) {
		return nil
	}
	backup(p)
	return writeFile(p, []byte(s))
}

// setOwned writes or removes a file that is entirely Ithildin's. A file
// of the same name without Ithildin's header is the user's and stays.
func setOwned(p, text string, on bool) error {
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	exists, ours := err == nil, strings.HasPrefix(string(b), ownedHead)
	switch {
	case exists && !ours && on:
		return fmt.Errorf("%s was not written by Ithildin; rename it to connect the shared instructions", p)
	case exists && !ours:
		return nil
	case !on && ours:
		return os.Remove(p)
	case !on:
		return nil
	}
	want := ownedHead + "\n\n" + text + "\n"
	if string(b) == want {
		return nil
	}
	return writeFile(p, []byte(want))
}

// WithoutBlock is s without Ithildin's block: the agent's own text.
func WithoutBlock(s string) string { return blockRe.ReplaceAllString(s, "\n") }

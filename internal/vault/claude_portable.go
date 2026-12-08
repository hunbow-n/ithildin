package vault

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// What a user may carry from one Claude config directory to another, each
// part on its own. Never login state, settings, caches or prompt history.
const (
	ClaudeItemInstructions = "instructions" // global CLAUDE.md
	ClaudeItemRules        = "rules"
	ClaudeItemMemory       = "memory" // projects/*/memory
	ClaudeItemSkills       = "skills"
	ClaudeItemAgents       = "agents"
	ClaudeItemCommands     = "commands"
	ClaudeItemOutputStyles = "output-styles"
	ClaudeItemChats        = "chats" // session transcripts under projects/*
)

// ClaudeItems lists every portable part in display order.
var ClaudeItems = []string{
	ClaudeItemInstructions, ClaudeItemRules, ClaudeItemMemory, ClaudeItemSkills,
	ClaudeItemAgents, ClaudeItemCommands, ClaudeItemOutputStyles, ClaudeItemChats,
}

// ClaudeDefaultItems is what a copy takes when no parts are named: all but chats.
var ClaudeDefaultItems = []string{
	ClaudeItemInstructions, ClaudeItemRules, ClaudeItemMemory, ClaudeItemSkills,
	ClaudeItemAgents, ClaudeItemCommands, ClaudeItemOutputStyles,
}

const claudeInstructions = "CLAUDE.md"

// ParseClaudeItems checks the named parts; none means ClaudeDefaultItems.
func ParseClaudeItems(names []string) (map[string]bool, error) {
	if len(names) == 0 {
		names = ClaudeDefaultItems
	}
	set := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if !slices.Contains(ClaudeItems, n) {
			return nil, fmt.Errorf("unknown part %q; use %s", n, strings.Join(ClaudeItems, ", "))
		}
		set[n] = true
	}
	return set, nil
}

// ClaudePortable counts the portable files in one Claude config directory.
type ClaudePortable struct {
	Instructions bool `json:"instructions"`
	Rules        int  `json:"rules"`
	Skills       int  `json:"skills"`
	Agents       int  `json:"agents"`
	Commands     int  `json:"commands"`
	OutputStyles int  `json:"output_styles"`
	Memory       int  `json:"memory"`
	// Session transcripts, counted per session.
	Chats int `json:"chats"`
}

// Empty reports whether there is nothing to carry over.
func (p ClaudePortable) Empty() bool {
	return !p.Instructions && p.Rules+p.Skills+p.Agents+p.Commands+p.OutputStyles+p.Memory+p.Chats == 0
}

// claudeItemOf names the part a file (relative to the config dir) belongs to,
// or "" when it is not portable.
func claudeItemOf(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	switch {
	case rel == claudeInstructions:
		return ClaudeItemInstructions
	case len(parts) < 2:
		return ""
	case parts[0] == "projects" && len(parts) >= 3 && parts[2] == "memory":
		return ClaudeItemMemory
	case parts[0] == "projects" && len(parts) >= 3:
		return ClaudeItemChats
	case slices.Contains([]string{ClaudeItemRules, ClaudeItemSkills, ClaudeItemAgents, ClaudeItemCommands, ClaudeItemOutputStyles}, parts[0]):
		return parts[0]
	}
	return ""
}

// walkClaudePortable calls fn for every regular file in dir that belongs to
// one of items. Symlinks are skipped: a link could point anywhere on the disk.
func walkClaudePortable(dir string, items map[string]bool, fn func(rel, item string) error) error {
	roots := []string{claudeInstructions, "projects"}
	roots = append(roots, ClaudeItemRules, ClaudeItemSkills, ClaudeItemAgents, ClaudeItemCommands, ClaudeItemOutputStyles)
	for _, root := range roots {
		start := filepath.Join(dir, root)
		info, err := os.Lstat(start)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			if item := claudeItemOf(root); items[item] {
				if err := fn(root, item); err != nil {
					return err
				}
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			if d.IsDir() {
				// projects/<p>/memory and projects/<p>/<session> are skipped whole
				// when their part is not wanted.
				parts := strings.Split(filepath.ToSlash(rel), "/")
				if root == "projects" && len(parts) == 3 && !items[claudeItemOf(rel+"/x")] {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			if item := claudeItemOf(rel); items[item] {
				return fn(rel, item)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ClaudePortableSummary counts what dir holds. A missing dir is empty.
func ClaudePortableSummary(dir string) (ClaudePortable, error) {
	var p ClaudePortable
	all := map[string]bool{}
	for _, i := range ClaudeItems {
		all[i] = true
	}
	err := walkClaudePortable(dir, all, func(rel, item string) error {
		switch item {
		case ClaudeItemInstructions:
			p.Instructions = true
		case ClaudeItemRules:
			p.Rules++
		case ClaudeItemSkills:
			if filepath.Base(rel) == "SKILL.md" {
				p.Skills++
			}
		case ClaudeItemAgents:
			p.Agents++
		case ClaudeItemCommands:
			p.Commands++
		case ClaudeItemOutputStyles:
			p.OutputStyles++
		case ClaudeItemMemory:
			p.Memory++
		case ClaudeItemChats:
			if parts := strings.Split(filepath.ToSlash(rel), "/"); len(parts) == 3 && strings.HasSuffix(rel, ".jsonl") {
				p.Chats++
			}
		}
		return nil
	})
	return p, err
}

// ClaudeCopyReport is what CopyClaudePortable did.
type ClaudeCopyReport struct {
	Copied int `json:"copied"`
	// Same content already there.
	Unchanged int `json:"unchanged"`
	// A different file of the same name was kept as it is.
	Kept []string `json:"kept,omitempty"`
	// Memory indexes (MEMORY.md) both sides had: the missing lines were added.
	Merged []string `json:"merged,omitempty"`
}

var memoryLink = regexp.MustCompile(`\]\(([^)]+)\)`)

// isMemoryIndex reports whether rel is a project's memory index.
func isMemoryIndex(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	return len(parts) == 4 && parts[0] == "projects" && parts[2] == "memory" && parts[3] == "MEMORY.md"
}

// mergeMemoryIndex returns the lines of src that old lacks, matched by the
// note they link to (or by the whole line when there is no link).
func mergeMemoryIndex(old, src []byte) []string {
	key := func(line string) string {
		if m := memoryLink.FindStringSubmatch(line); m != nil {
			return m[1]
		}
		return line
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(old), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			have[key(line)] = true
		}
	}
	var add []string
	for _, line := range strings.Split(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || have[key(trimmed)] {
			continue
		}
		have[key(trimmed)] = true
		add = append(add, strings.TrimRight(line, " \t\r"))
	}
	return add
}

// CopyClaudePortable copies the chosen parts from src into dst. It never
// overwrites: a file dst already has stays, and is listed when it differs.
func CopyClaudePortable(src, dst string, items map[string]bool) (ClaudeCopyReport, error) {
	var r ClaudeCopyReport
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return r, err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return r, err
	}
	defer root.Close()
	err = walkClaudePortable(src, items, func(rel, _ string) error {
		data, err := os.ReadFile(filepath.Join(src, rel))
		if err != nil {
			return err
		}
		if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return err
		}
		f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			old, readErr := root.ReadFile(rel)
			switch {
			case readErr == nil && bytes.Equal(old, data):
				r.Unchanged++
			case readErr == nil && isMemoryIndex(rel):
				// The notes are copied next to it; without their index lines
				// Claude would never load them.
				add := mergeMemoryIndex(old, data)
				if len(add) == 0 {
					r.Unchanged++
					return nil
				}
				text := strings.Join(add, "\n") + "\n"
				if len(old) > 0 && old[len(old)-1] != '\n' {
					text = "\n" + text
				}
				f, err := root.OpenFile(rel, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					return err
				}
				_, writeErr := f.WriteString(text)
				if err := errors.Join(writeErr, f.Close()); err != nil {
					return err
				}
				r.Merged = append(r.Merged, rel)
			default:
				r.Kept = append(r.Kept, rel)
			}
			return nil
		}
		if err != nil {
			return err
		}
		_, writeErr := io.Copy(f, bytes.NewReader(data))
		if err := errors.Join(writeErr, f.Close()); err != nil {
			_ = root.Remove(rel)
			return err
		}
		r.Copied++
		return nil
	})
	return r, err
}

// LegacyClaude is one ~/.claude that Ithildin moved aside when accounts were
// split. There may be several: a later split can save an almost empty one.
type LegacyClaude struct {
	// "legacy-" plus the recovery folder name; safe to pass back from a client.
	ID      string
	Path    string
	Saved   time.Time
	Summary ClaudePortable
	// Another backup has at least as much of every part: not worth offering.
	// It is still reachable by ID.
	Redundant bool
}

// coveredBy reports whether o has at least as much of every part as l, and more in all.
func (l LegacyClaude) coveredBy(o LegacyClaude) bool {
	a, b := l.Summary, o.Summary
	return (!a.Instructions || b.Instructions) && a.Rules <= b.Rules && a.Skills <= b.Skills &&
		a.Agents <= b.Agents && a.Commands <= b.Commands && a.OutputStyles <= b.OutputStyles &&
		a.Memory <= b.Memory && a.Chats <= b.Chats && l.files() < o.files()
}

func (l LegacyClaude) files() int {
	p := l.Summary
	n := p.Rules + p.Skills + p.Agents + p.Commands + p.OutputStyles + p.Memory + p.Chats
	if p.Instructions {
		n++
	}
	return n
}

// LegacyClaudeConfigs lists the saved ~/.claude folders that hold anything
// portable, newest first.
func LegacyClaudeConfigs(dir string) []LegacyClaude {
	matches, _ := filepath.Glob(filepath.Join(dir, "claude-recovery", "*", "legacy-claude"))
	var out []LegacyClaude
	for _, m := range matches {
		info, err := os.Lstat(m)
		if err != nil || !info.IsDir() {
			continue
		}
		p, err := ClaudePortableSummary(m)
		if err != nil || p.Empty() {
			continue
		}
		out = append(out, LegacyClaude{
			ID: "legacy-" + filepath.Base(filepath.Dir(m)), Path: m, Saved: info.ModTime(), Summary: p,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Saved.After(out[j].Saved) })
	for i := range out {
		for j := range out {
			if i != j && out[i].coveredBy(out[j]) {
				out[i].Redundant = true
			}
		}
	}
	return out
}

// LegacyClaudeConfig resolves a saved ~/.claude by its ID. Plain "legacy"
// means the fullest one, not the newest: a later split may have saved an
// almost empty folder over the real one. "" when nothing matches.
func LegacyClaudeConfig(dir, id string) string {
	var best LegacyClaude
	for _, l := range LegacyClaudeConfigs(dir) {
		if l.ID == id {
			return l.Path
		}
		if id == "legacy" && l.files() > best.files() {
			best = l
		}
	}
	return best.Path
}

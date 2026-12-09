package agents

import (
	"bytes"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The Claude Code status line Ithildin can install in every account:
// model, effort, working or waiting, what is left of the 5-hour and weekly
// limits, tokens and context use.

//go:embed statusline/statusline.sh
var statusLineScript []byte

//go:embed statusline/state.sh
var statusLineStateScript []byte

const (
	statusLineFile = "statusline.sh"
	statusLineHook = "state.sh"
)

// statusLineHooks: hook event → state the hook records.
var statusLineHooks = []struct{ event, state string }{
	{"UserPromptSubmit", "working"},
	{"PreToolUse", "working"},
	{"Notification", "waiting"},
	{"Stop", "waiting"},
}

// InstallClaudeStatusLineScripts writes the scripts into dir, in Russian
// when ru is set. Unchanged files are left alone.
func InstallClaudeStatusLineScripts(dir string, ru bool) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lang := []byte("0")
	if ru {
		lang = []byte("1")
	}
	files := map[string][]byte{
		statusLineFile: bytes.ReplaceAll(statusLineScript, []byte("__ITHIL_RU__"), lang),
		statusLineHook: statusLineStateScript,
	}
	for name, data := range files {
		p := filepath.Join(dir, name)
		if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, data) {
			continue
		}
		tmp := p + ".tmp"
		if err := os.WriteFile(tmp, data, 0o700); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
	}
	return nil
}

// SystemLanguageRussian reports whether the Mac's first preferred language
// is Russian, as the app decides it.
func SystemLanguageRussian() bool {
	out, err := exec.Command("/usr/bin/defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.Trim(strings.TrimSpace(line), `",()`)
		if line != "" {
			return strings.HasPrefix(line, "ru")
		}
	}
	return false
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// SetClaudeStatusLine adds or removes Ithildin's status line and its hooks
// in a Claude Code settings.json. A status line the user set up themselves
// is kept, and so are their own hooks.
func SetClaudeStatusLine(settings, scripts string, on bool) error {
	m, err := readJSON(settings)
	if err != nil {
		return err
	}
	script := filepath.Join(scripts, statusLineFile)
	hook := filepath.Join(scripts, statusLineHook)
	ours := func(cmd any, path string) bool {
		s, _ := cmd.(string)
		return strings.Contains(s, path)
	}
	changed := false

	cur, _ := m["statusLine"].(map[string]any)
	switch {
	case on && cur == nil:
		m["statusLine"] = map[string]any{"type": "command", "command": shellQuote(script), "padding": 0}
		changed = true
	case !on && cur != nil && ours(cur["command"], script):
		delete(m, "statusLine")
		changed = true
	}

	hooks, _ := m["hooks"].(map[string]any)
	for _, h := range statusLineHooks {
		groups, _ := hooks[h.event].([]any)
		kept, found := groups[:0:0], false
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			list, _ := gm["hooks"].([]any)
			mine := false
			for _, e := range list {
				em, _ := e.(map[string]any)
				mine = mine || ours(em["command"], hook)
			}
			if mine {
				found = true
				if !on {
					changed = true
					continue
				}
			}
			kept = append(kept, g)
		}
		if on && !found {
			group := map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": shellQuote(hook) + " " + h.state,
			}}}
			if h.event == "PreToolUse" {
				group["matcher"] = "*"
			}
			kept = append(kept, group)
			changed = true
		}
		if len(kept) == 0 {
			delete(hooks, h.event)
			continue
		}
		if hooks == nil {
			hooks = map[string]any{}
		}
		hooks[h.event] = kept
	}
	if len(hooks) == 0 {
		delete(m, "hooks")
	} else {
		m["hooks"] = hooks
	}
	if !changed {
		return nil
	}
	backup(settings)
	return writeJSON(settings, m)
}

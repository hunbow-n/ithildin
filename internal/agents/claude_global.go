package agents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ClaudeGlobalMCP keeps only Ithildin's MCP entry in ~/.claude.json once
// Claude runs per account. It writes the file directly: `claude mcp add`
// would fill it with a fresh login state again. It never masks traffic.
func (e Env) ClaudeGlobalMCP() Agent {
	return &claude{e: e, mcpOnly: true}
}

// TrimGlobalClaude reduces the global Claude Code config to its MCP
// servers once Claude runs per account: ~/.claude.json keeps only
// "mcpServers" (and is removed when there are none), and in ~/.claude only
// what Ithildin itself wrote is removed (its proxy entry, a settings.json
// left empty, its backups). A directory left empty is removed too.
func (e Env) TrimGlobalClaude() error {
	errs := []error{trimToMCPServers(e.path(".claude.json"))}
	for _, name := range []string{".claude.json.ithildin.bak", ".claude.json.ithildin.tmp"} {
		errs = append(errs, removeIfExists(e.path(name)))
	}
	dir := e.path(".claude")
	// No account reads this proxy entry, and its token is not kept valid.
	settings := filepath.Join(dir, "settings.json")
	errs = append(errs, (&claude{e: e}).DisableMasking())
	if emptyJSON(settings) {
		errs = append(errs, removeIfExists(settings))
		errs = append(errs, removeIfExists(settings+".ithildin.bak"))
	}
	// Claude Code's own copies of ~/.claude.json hold the old login state.
	backups := filepath.Join(dir, "backups")
	stale, _ := filepath.Glob(filepath.Join(backups, ".claude.json.backup.*"))
	for _, p := range stale {
		errs = append(errs, removeIfExists(p))
	}
	_ = os.Remove(backups)
	_ = os.Remove(dir)
	return errors.Join(errs...)
}

// GlobalClaudeMCPServers reads the MCP servers of ~/.claude.json; nil
// when there is no file or no servers.
func (e Env) GlobalClaudeMCPServers() (map[string]any, error) {
	m, err := readJSON(e.path(".claude.json"))
	if err != nil {
		return nil, fmt.Errorf("read MCP servers from ~/.claude.json: %w", err)
	}
	servers, _ := m["mcpServers"].(map[string]any)
	return servers, nil
}

// RestoreGlobalClaudeMCP writes back any of servers that ~/.claude.json
// lost, for example to an uninstaller. Servers it still has are kept as
// they are.
func (e Env) RestoreGlobalClaudeMCP(servers map[string]any) error {
	if len(servers) == 0 {
		return nil
	}
	p := e.path(".claude.json")
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	current, _ := m["mcpServers"].(map[string]any)
	if current == nil {
		current = map[string]any{}
	}
	changed := false
	for name, entry := range servers {
		if _, ok := current[name]; !ok {
			current[name], changed = entry, true
		}
	}
	if !changed {
		return nil
	}
	m["mcpServers"] = current
	return writeJSON(p, m)
}

func trimToMCPServers(p string) error {
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	servers, _ := m["mcpServers"].(map[string]any)
	if len(servers) == 0 {
		return removeIfExists(p)
	}
	if len(m) == 1 {
		return nil
	}
	return writeJSON(p, map[string]any{"mcpServers": servers})
}

// emptyJSON reports whether p exists and holds an empty JSON object.
func emptyJSON(p string) bool {
	if _, err := os.Lstat(p); err != nil {
		return false
	}
	m, err := readJSON(p)
	return err == nil && len(m) == 0
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

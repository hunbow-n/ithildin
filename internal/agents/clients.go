package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// --- Claude Code -------------------------------------------------------------

type claude struct {
	e            Env
	profile, dir string
	// mcpOnly: the global config of a machine with per-account Claude.
	mcpOnly bool
}

// ClaudeProfile configures only Ithildin's entries in a Claude Code profile.
func (e Env) ClaudeProfile(name, dir string) Agent {
	return &claude{e: e, profile: name, dir: dir}
}

func (c *claude) Name() string {
	if c.profile != "" {
		return "ccp-" + c.profile
	}
	return "claude"
}
func (c *claude) Title() string { return "Claude Code" }
func (c *claude) Installed() bool {
	dir := c.dir
	switch {
	case c.mcpOnly:
		// Per-account Claude leaves no ~/.claude, only ~/.claude.json.
		dir = c.e.path(".claude.json")
	case dir == "":
		dir = c.e.path(".claude")
	}
	_, err := os.Stat(dir)
	return err == nil || c.e.look("claude") != ""
}

func (c *claude) settings() string {
	if c.dir != "" {
		return filepath.Join(c.dir, "settings.json")
	}
	return c.e.path(".claude", "settings.json")
}

func (c *claude) mcpConfig() string {
	if c.dir != "" {
		return filepath.Join(c.dir, ".claude.json")
	}
	return c.e.path(".claude.json")
}

func (c *claude) Status() Status {
	s := Status{Name: c.Name(), Title: c.Title(), Installed: c.Installed(), CanMask: !c.mcpOnly, Archive: true}
	s.MCP, s.MCPToken = mcpEntryJSON(c.mcpConfig())
	if m, err := readJSON(c.settings()); err == nil {
		if env, ok := m["env"].(map[string]any); ok {
			if u, _ := env["ANTHROPIC_BASE_URL"].(string); strings.Contains(u, ProxyMarker) {
				s.Masking, s.MaskingToken = true, proxyToken(u)
			}
		}
	}
	return s
}

func (c *claude) EnableMCP(url, token string) error {
	if c.dir != "" || c.mcpOnly {
		return c.setProfileMCP(map[string]any{
			"type": "http", "url": url,
			"headers": map[string]string{"Authorization": "Bearer " + token},
		})
	}
	_ = c.e.run("claude", "mcp", "remove", "ithildin", "-s", "user")
	return c.e.run("claude", "mcp", "add", "--transport", "http", "--scope", "user", "ithildin", url,
		"--header", "Authorization: Bearer "+token)
}

func (c *claude) DisableMCP() error {
	if c.dir != "" || c.mcpOnly {
		return c.setProfileMCP(nil)
	}
	if ok, _ := mcpEntryJSON(c.mcpConfig()); !ok {
		return nil
	}
	return c.e.run("claude", "mcp", "remove", "ithildin", "-s", "user")
}

func (c *claude) setProfileMCP(entry map[string]any) error {
	path := c.mcpConfig()
	cfg, err := readJSON(path)
	if err != nil {
		return err
	}
	servers, _ := cfg["mcpServers"].(map[string]any)
	if entry == nil {
		if _, ok := servers["ithildin"]; !ok {
			return nil
		}
		delete(servers, "ithildin")
	} else {
		if servers == nil {
			servers = map[string]any{}
			cfg["mcpServers"] = servers
		}
		servers["ithildin"] = entry
	}
	backup(path)
	return writeJSON(path, cfg)
}

// EnableMasking sets env.ANTHROPIC_BASE_URL in ~/.claude/settings.json, so
// every Claude Code session (CLI, IDE, desktop) sends model traffic
// through Ithildin. Other settings are kept.
func (c *claude) EnableMasking(base string) error {
	if c.mcpOnly {
		return nil
	}
	p := c.settings()
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	backup(p)
	env, _ := m["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	if cur, _ := env["ANTHROPIC_BASE_URL"].(string); cur != "" && !strings.Contains(cur, ProxyMarker) {
		return fmt.Errorf("ANTHROPIC_BASE_URL is already set to %s in %s; remove it first", cur, p)
	}
	env["ANTHROPIC_BASE_URL"] = base
	m["env"] = env
	return writeJSON(p, m)
}

func (c *claude) DisableMasking() error {
	p := c.settings()
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	env, _ := m["env"].(map[string]any)
	if u, _ := env["ANTHROPIC_BASE_URL"].(string); !strings.Contains(u, ProxyMarker) {
		return nil
	}
	delete(env, "ANTHROPIC_BASE_URL")
	if len(env) == 0 {
		delete(m, "env")
	}
	return writeJSON(p, m)
}

// --- Qwen Code -----------------------------------------------------------------

type qwen struct{ e Env }

func (q *qwen) Name() string  { return "qwen" }
func (q *qwen) Title() string { return "Qwen Code" }
func (q *qwen) Installed() bool {
	_, err := os.Stat(q.e.path(".qwen"))
	return err == nil || q.e.look("qwen") != ""
}

func (q *qwen) Status() Status {
	s := Status{Name: q.Name(), Title: q.Title(), Installed: q.Installed(), Archive: true,
		MaskingNote: "Qwen's model traffic is not masked yet"}
	s.MCP, s.MCPToken = mcpEntryJSON(q.e.path(".qwen", "settings.json"))
	return s
}

func (q *qwen) EnableMCP(url, token string) error {
	_ = q.e.run("qwen", "mcp", "remove", "ithildin", "--scope", "user")
	return q.e.run("qwen", "mcp", "add", "--scope", "user", "--transport", "http", "ithildin", url,
		"-H", "Authorization: Bearer "+token)
}

func (q *qwen) DisableMCP() error {
	if ok, _ := mcpEntryJSON(q.e.path(".qwen", "settings.json")); !ok {
		return nil
	}
	return q.e.run("qwen", "mcp", "remove", "ithildin", "--scope", "user")
}

func (q *qwen) EnableMasking(string) error { return fmt.Errorf("not supported yet") }
func (q *qwen) DisableMasking() error      { return nil }

// --- Codex -----------------------------------------------------------------------

type codex struct{ e Env }

func (c *codex) Name() string  { return "codex" }
func (c *codex) Title() string { return "Codex" }
func (c *codex) Installed() bool {
	_, err := os.Stat(c.e.path(".codex"))
	return err == nil || c.e.look("codex") != ""
}

func (c *codex) config() string { return c.e.path(".codex", "config.toml") }

var codexSection = regexp.MustCompile(`(?ms)^\[mcp_servers\.ithildin\]\n(?:[^\[].*\n?|\n)*`)

func (c *codex) Status() Status {
	s := Status{Name: c.Name(), Title: c.Title(), Installed: c.Installed(), Archive: true,
		MaskingNote: "Codex's model traffic is not masked yet"}
	b, _ := os.ReadFile(c.config())
	if loc := codexSection.FindIndex(b); loc != nil {
		s.MCP, s.MCPToken = true, tokenIn(string(b[loc[0]:loc[1]]))
	}
	return s
}

func (c *codex) EnableMCP(url, token string) error {
	p := c.config()
	old, _ := os.ReadFile(p)
	backup(p)
	section := fmt.Sprintf("[mcp_servers.ithildin]\nurl = %q\nhttp_headers = { Authorization = %q }\n", url, "Bearer "+token)
	s := string(old)
	if loc := codexSection.FindStringIndex(s); loc != nil {
		s = s[:loc[0]] + section + "\n" + strings.TrimLeft(s[loc[1]:], "\n")
	} else {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		s += "\n" + section
	}
	if err := os.MkdirAll(c.e.path(".codex"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(s), 0o600)
}

func (c *codex) DisableMCP() error {
	p := c.config()
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	loc := codexSection.FindIndex(b)
	if loc == nil {
		return nil
	}
	out := append(append([]byte{}, b[:loc[0]]...), b[loc[1]:]...)
	return os.WriteFile(p, out, 0o600)
}

func (c *codex) EnableMasking(string) error { return fmt.Errorf("not supported yet") }
func (c *codex) DisableMasking() error      { return nil }

// --- Cursor ------------------------------------------------------------------------

type cursor struct{ e Env }

func (c *cursor) Name() string  { return "cursor" }
func (c *cursor) Title() string { return "Cursor" }
func (c *cursor) Installed() bool {
	if _, err := os.Stat("/Applications/Cursor.app"); err == nil {
		return true
	}
	_, err := os.Stat(c.e.path(".cursor"))
	return err == nil
}

func (c *cursor) file() string { return c.e.path(".cursor", "mcp.json") }

func (c *cursor) Status() Status {
	s := Status{Name: c.Name(), Title: c.Title(), Installed: c.Installed(),
		MaskingNote: "Cursor's model traffic goes through Cursor's servers and cannot be masked locally"}
	s.MCP, s.MCPToken = mcpEntryJSON(c.file())
	return s
}

func (c *cursor) EnableMCP(url, token string) error {
	p := c.file()
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	backup(p)
	servers, _ := m["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["ithildin"] = map[string]any{"url": url, "headers": map[string]string{"Authorization": "Bearer " + token}}
	m["mcpServers"] = servers
	return writeJSON(p, m)
}

func (c *cursor) DisableMCP() error {
	p := c.file()
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	servers, _ := m["mcpServers"].(map[string]any)
	if _, ok := servers["ithildin"]; !ok {
		return nil
	}
	delete(servers, "ithildin")
	return writeJSON(p, m)
}

func (c *cursor) EnableMasking(string) error { return fmt.Errorf("not supported") }
func (c *cursor) DisableMasking() error      { return nil }

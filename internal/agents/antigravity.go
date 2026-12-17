package agents

import (
	"encoding/json"
	"fmt"
	"os"
)

// Antigravity stores global MCP config in ~/.gemini/config/mcp_config.json
// (and older desktop builds used ~/.gemini/antigravity/mcp_config.json).
// ~/.gemini itself is shared with Gemini CLI, so detection checks only
// Antigravity-specific paths and binaries.

var antigravityAppPath = "/Applications/Antigravity.app"

type antigravity struct{ e Env }

func (a *antigravity) Name() string  { return "antigravity" }
func (a *antigravity) Title() string { return "Antigravity" }

func (a *antigravity) config() string { return a.e.path(".gemini", "config", "mcp_config.json") }
func (a *antigravity) legacyConfig() string {
	return a.e.path(".gemini", "antigravity", "mcp_config.json")
}

func (a *antigravity) Installed() bool {
	if a.e.look("agy") != "" {
		return true
	}
	for _, p := range []string{
		antigravityAppPath,
		a.e.path(".gemini", "antigravity-cli"),
		a.e.path(".gemini", "antigravity"),
		a.config(),
	} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// configs returns existing MCP config files in precedence order:
// ~/.gemini/config/mcp_config.json first, legacy ~/.gemini/antigravity/mcp_config.json second.
func (a *antigravity) configs() []string {
	var out []string
	for _, p := range []string{a.config(), a.legacyConfig()} {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func (a *antigravity) Status() Status {
	s := Status{
		Name:        a.Name(),
		Title:       a.Title(),
		Installed:   a.Installed(),
		Archive:     true,
		MaskingNote: "Antigravity's model traffic is not masked yet: the masking proxy speaks only the Anthropic API",
	}
	for _, p := range a.configs() {
		if ok, tok := antigravityMCPEntry(p); ok {
			s.MCP, s.MCPToken = true, tok
			return s
		}
	}
	return s
}

func antigravityMCPEntry(p string) (bool, string) {
	m, err := readJSON(p)
	if err != nil {
		return false, ""
	}
	servers, _ := m["mcpServers"].(map[string]any)
	e, ok := servers["ithildin"]
	if !ok {
		return false, ""
	}
	if obj, ok := e.(map[string]any); ok {
		if disabled, _ := obj["disabled"].(bool); disabled {
			return false, ""
		}
	}
	b, _ := json.Marshal(e)
	return true, tokenIn(string(b))
}

func (a *antigravity) targetConfig() string {
	if _, err := os.Stat(a.config()); err == nil {
		return a.config()
	}
	if a.e.look("agy") == "" {
		if _, err := os.Stat(a.legacyConfig()); err == nil {
			return a.legacyConfig()
		}
	}
	return a.config()
}

func (a *antigravity) EnableMCP(url, token string) error {
	p := a.targetConfig()
	m, err := readJSON(p)
	if err != nil {
		return err
	}
	servers, _ := m["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["ithildin"] = map[string]any{
		"disabled":  false,
		"serverUrl": url,
		"headers":   map[string]string{"Authorization": "Bearer " + token},
	}
	m["mcpServers"] = servers
	backup(p)
	return writeJSON(p, m)
}

func (a *antigravity) DisableMCP() error {
	for _, p := range a.configs() {
		m, err := readJSON(p)
		if err != nil {
			return err
		}
		servers, _ := m["mcpServers"].(map[string]any)
		if _, ok := servers["ithildin"]; !ok {
			continue
		}
		delete(servers, "ithildin")
		backup(p)
		if err := writeJSON(p, m); err != nil {
			return err
		}
	}
	return nil
}

func (a *antigravity) EnableMasking(string) error { return fmt.Errorf("not supported yet") }
func (a *antigravity) DisableMasking() error      { return nil }

// Package agents connects AI agents installed on this Mac to Ithildin:
// their MCP config points at the Ithildin endpoint, and, where the agent
// allows it, their model traffic goes through the masking proxy.
//
// Every change keeps a copy of the original file (<file>.ithildin.bak,
// written once) and touches only Ithildin's own entries.
package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Status is what Ithildin knows about one agent.
type Status struct {
	Name         string `json:"name"`
	Title        string `json:"title"`
	Installed    bool   `json:"installed"`
	MCP          bool   `json:"mcp"`      // Ithildin entry present
	MCPToken     string `json:"-"`        // token found in the entry
	Masking      bool   `json:"masking"`  // model traffic routed through Ithildin
	MaskingToken string `json:"-"`        // proxy token found in the config
	CanMask      bool   `json:"can_mask"` // Ithildin can mask this agent's traffic
	MaskingNote  string `json:"masking_note,omitempty"`
	Archive      bool   `json:"archive"`         // history is imported into the chat archive
	Error        string `json:"error,omitempty"` // last problem
}

// Agent is one supported client.
type Agent interface {
	Name() string
	Title() string
	Installed() bool
	Status() Status
	EnableMCP(url, token string) error
	DisableMCP() error
	// EnableMasking points model traffic at base (a proxy URL with token).
	EnableMasking(base string) error
	DisableMasking() error
}

// Env holds paths, so tests can run against a fake home.
type Env struct {
	Home string
}

func (e Env) path(parts ...string) string {
	return filepath.Join(append([]string{e.Home}, parts...)...)
}

// All returns the supported agents.
func (e Env) All() []Agent {
	return []Agent{&claude{e: e}, &codex{e}, &qwen{e}, &opencode{e}, &dsh{e}, &antigravity{e}, &cursor{e}}
}

// Get returns one agent by name.
func (e Env) Get(name string) (Agent, error) {
	for _, a := range e.All() {
		if a.Name() == name {
			return a, nil
		}
	}
	return nil, fmt.Errorf("unknown agent %q", name)
}

// searchPath is PATH for agent CLIs: launchd gives the daemon a minimal
// one, while claude and qwen live in nvm or ~/.local/bin.
func (e Env) searchPath() string {
	dirs := []string{e.path(".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin"}
	if vs, err := os.ReadDir(e.path(".nvm", "versions", "node")); err == nil {
		names := make([]string, 0, len(vs))
		for _, v := range vs {
			names = append(names, v.Name())
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		for _, n := range names {
			dirs = append(dirs, e.path(".nvm", "versions", "node", n, "bin"))
		}
	}
	return strings.Join(append(dirs, "/usr/bin", "/bin", "/usr/sbin", "/sbin"), ":")
}

func (e Env) look(name string) string {
	for _, d := range strings.Split(e.searchPath(), ":") {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// run runs an agent CLI with the search PATH.
func (e Env) run(name string, args ...string) error {
	exe := e.look(name)
	if exe == "" {
		return fmt.Errorf("%s not found", name)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), "PATH="+e.searchPath(), "HOME="+e.Home)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

// backup copies a config file once, before Ithildin first changes it.
func backup(p string) {
	bak := p + ".ithildin.bak"
	if _, err := os.Stat(bak); err == nil {
		return
	}
	if b, err := os.ReadFile(p); err == nil {
		_ = os.WriteFile(bak, b, 0o600)
	}
}

func readJSON(p string) (map[string]any, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if len(bytes.TrimSpace(b)) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %v", p, err)
	}
	return m, nil
}

func writeJSON(p string, m map[string]any) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(p, append(b, '\n'))
}

// writeFile replaces p atomically, keeping its permissions. A symlink is
// kept: the file it leads to is replaced instead.
func writeFile(p string, b []byte) error {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(p); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := p + ".ithildin.tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

var bearerRe = regexp.MustCompile(`Bearer\s+(ith_[a-f0-9]{48})`)

// tokenIn extracts an Ithildin agent token from a JSON or TOML snippet.
func tokenIn(s string) string {
	if m := bearerRe.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// mcpEntryJSON reads mcpServers.ithildin from a JSON config.
func mcpEntryJSON(p string) (bool, string) {
	m, err := readJSON(p)
	if err != nil {
		return false, ""
	}
	servers, _ := m["mcpServers"].(map[string]any)
	e, ok := servers["ithildin"]
	if !ok {
		return false, ""
	}
	b, _ := json.Marshal(e)
	return true, tokenIn(string(b))
}

// ProxyMarker identifies Ithildin proxy URLs in agent configs.
const ProxyMarker = "/anthropic/ith_"

var proxyTokenRe = regexp.MustCompile(`/(?:anthropic|openai)/(ith_[a-f0-9]{48})`)

func proxyToken(url string) string {
	if m := proxyTokenRe.FindStringSubmatch(url); m != nil {
		return m[1]
	}
	return ""
}

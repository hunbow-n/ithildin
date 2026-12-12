package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tok = "ith_0123456789abcdef0123456789abcdef0123456789abcdef"

func home(t *testing.T) Env {
	t.Helper()
	return Env{Home: t.TempDir()}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func TestCodexMCPKeepsTheRestOfConfig(t *testing.T) {
	e := home(t)
	p := e.path(".codex", "config.toml")
	orig := "model = \"gpt-x\"\n\n[mcp_servers.sentry]\ncommand = \"npx\"\n\n[profiles.fast]\nmodel = \"y\"\n"
	write(t, p, orig)
	c := &codex{e}
	if err := c.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if !st.MCP || st.MCPToken != tok {
		t.Fatalf("status %+v", st)
	}
	// Re-enable replaces the section instead of adding another one.
	_ = c.EnableMCP("http://127.0.0.1:1/mcp", strings.Replace(tok, "0123", "9999", 1))
	got := read(t, p)
	if strings.Count(got, "[mcp_servers.ithildin]") != 1 || !strings.Contains(got, "[profiles.fast]") || !strings.Contains(got, "[mcp_servers.sentry]") {
		t.Fatalf("config damaged:\n%s", got)
	}
	if read(t, p+".ithildin.bak") != orig {
		t.Fatal("backup missing")
	}
	if err := c.DisableMCP(); err != nil {
		t.Fatal(err)
	}
	got = read(t, p)
	if strings.Contains(got, "ithildin") || !strings.Contains(got, "[profiles.fast]\nmodel = \"y\"") || !strings.Contains(got, "model = \"gpt-x\"") {
		t.Fatalf("disable damaged config:\n%s", got)
	}
}

func TestClaudeMaskingEnvRoundTrip(t *testing.T) {
	e := home(t)
	p := e.path(".claude", "settings.json")
	write(t, p, `{"theme":"dark","env":{"FOO":"1"},"permissions":{"allow":["Bash(ls)"]}}`)
	c := &claude{e: e}
	base := "http://127.0.0.1:47390/anthropic/" + tok
	if err := c.EnableMasking(base); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if !st.Masking || st.MaskingToken != tok {
		t.Fatalf("status %+v", st)
	}
	got := read(t, p)
	if !strings.Contains(got, `"FOO": "1"`) || !strings.Contains(got, `"theme": "dark"`) || !strings.Contains(got, "Bash(ls)") {
		t.Fatalf("settings damaged: %s", got)
	}
	if err := c.DisableMasking(); err != nil {
		t.Fatal(err)
	}
	got = read(t, p)
	if strings.Contains(got, "ANTHROPIC_BASE_URL") || !strings.Contains(got, `"FOO": "1"`) {
		t.Fatalf("disable: %s", got)
	}
	// A user's own base URL is never overwritten.
	write(t, p, `{"env":{"ANTHROPIC_BASE_URL":"https://corp-gateway.example"}}`)
	if err := c.EnableMasking(base); err == nil {
		t.Fatal("overwrote a custom ANTHROPIC_BASE_URL")
	}
	// No settings file yet: created with just the env.
	os.Remove(p)
	if err := c.EnableMasking(base); err != nil || !c.Status().Masking {
		t.Fatalf("fresh settings: %v", err)
	}
}

func TestCursorMCP(t *testing.T) {
	e := home(t)
	p := e.path(".cursor", "mcp.json")
	write(t, p, `{"mcpServers":{"other":{"url":"http://x"}}}`)
	c := &cursor{e}
	if err := c.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if st := c.Status(); !st.MCP || st.MCPToken != tok {
		t.Fatalf("%+v", st)
	}
	_ = c.DisableMCP()
	got := read(t, p)
	if strings.Contains(got, "ithildin") || !strings.Contains(got, "other") {
		t.Fatalf("%s", got)
	}
}

func TestStatusReadsClaudeJSON(t *testing.T) {
	e := home(t)
	write(t, e.path(".claude.json"), `{"mcpServers":{"ithildin":{"type":"http","url":"http://127.0.0.1:47390/mcp","headers":{"Authorization":"Bearer `+tok+`"}}}}`)
	_ = os.MkdirAll(e.path(".claude"), 0o700)
	st := (&claude{e: e}).Status()
	if !st.Installed || !st.MCP || st.MCPToken != tok || !st.CanMask {
		t.Fatalf("%+v", st)
	}
}

func TestOpenCodeMCPKeepsCommentsAndTheRestOfConfig(t *testing.T) {
	e := home(t)
	p := e.path(".config", "opencode", "opencode.jsonc")
	orig := "{\n  // my provider\n  \"provider\": {\"x\": {\"options\": {\"baseURL\": \"http://h\"}}}, /* keep */\n" +
		"  \"mcp\": {\n    \"servers\": {\n      \"sentry\": {\"type\": \"remote\", \"url\": \"http://s\"},\n    },\n    \"ithildin\": {\"type\": \"remote\", \"url\": \"http://old\"},\n  },\n}\n"
	write(t, p, orig)
	o := &opencode{e}
	if st := o.Status(); !st.MCP {
		t.Fatalf("1.x entry not seen: %+v", st)
	}
	if err := o.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if err := o.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	got := read(t, p)
	if st := o.Status(); !st.MCP || st.MCPToken != tok || st.CanMask || !st.Archive {
		t.Fatalf("status %+v", st)
	}
	if strings.Count(got, "ithildin") != 1 || strings.Contains(got, "http://old") ||
		!strings.Contains(got, "// my provider") || !strings.Contains(got, "/* keep */") || !strings.Contains(got, `"sentry"`) {
		t.Fatalf("config damaged:\n%s", got)
	}
	if read(t, p+".ithildin.bak") != orig {
		t.Fatal("backup missing")
	}
	if err := o.DisableMCP(); err != nil {
		t.Fatal(err)
	}
	// Disabling leaves the file as it was, without the old 1.x entry.
	want := strings.Replace(orig, "\n    \"ithildin\": {\"type\": \"remote\", \"url\": \"http://old\"},", "", 1)
	if got := read(t, p); got != want {
		t.Fatalf("disable damaged config:\n%s\nwant:\n%s", got, want)
	}
}

func TestOpenCodeMCPCreatesConfig(t *testing.T) {
	e := home(t)
	o := &opencode{e}
	if err := o.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if st := o.Status(); !st.MCP || st.MCPToken != tok {
		t.Fatalf("status %+v\n%s", st, read(t, e.path(".config", "opencode", "opencode.json")))
	}
}

func TestWriteKeepsSymlinkedConfig(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "dotfiles", "mcp.json"), filepath.Join(dir, "mcp.json")
	write(t, real, `{"a":1}`)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(link, map[string]any{"a": 2}); err != nil {
		t.Fatal(err)
	}
	if l, err := os.Lstat(link); err != nil || l.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced by a file")
	}
	if !strings.Contains(read(t, real), `"a": 2`) {
		t.Fatalf("target = %q", read(t, real))
	}
}

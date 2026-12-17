package agents

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityMCPRoundTrip(t *testing.T) {
	oldApp := antigravityAppPath
	antigravityAppPath = filepath.Join(t.TempDir(), "missing.app")
	t.Cleanup(func() { antigravityAppPath = oldApp })

	e := home(t)
	// Gemini CLI's ~/.gemini/settings.json alone must not detect Antigravity.
	write(t, e.path(".gemini", "settings.json"), `{"mcpServers":{"other":{"httpUrl":"http://x"}}}`)
	a := &antigravity{e}
	if a.Installed() {
		t.Fatal("detected Antigravity from Gemini CLI's ~/.gemini/settings.json alone")
	}

	p := e.path(".gemini", "config", "mcp_config.json")
	orig := "{\n  \"otherKey\": true,\n  \"mcpServers\": {\n    \"sentry\": {\n      \"serverUrl\": \"http://sentry.example/mcp\"\n    }\n  }\n}\n"
	write(t, p, orig)
	if !a.Installed() {
		t.Fatal("expected Antigravity to be detected via ~/.gemini/config/mcp_config.json")
	}

	if err := a.EnableMCP("http://127.0.0.1:47390/mcp", tok); err != nil {
		t.Fatal(err)
	}
	st := a.Status()
	if !st.MCP || st.MCPToken != tok || st.CanMask || !st.Archive || st.MaskingNote == "" {
		t.Fatalf("status = %+v", st)
	}
	got := read(t, p)
	if !strings.Contains(got, `"serverUrl": "http://127.0.0.1:47390/mcp"`) ||
		!strings.Contains(got, `"otherKey": true`) ||
		!strings.Contains(got, `"sentry"`) {
		t.Fatalf("config damaged:\n%s", got)
	}
	if read(t, p+".ithildin.bak") != orig {
		t.Fatal("backup missing or wrong")
	}

	if err := a.DisableMCP(); err != nil {
		t.Fatal(err)
	}
	if st := a.Status(); st.MCP {
		t.Fatalf("still enabled after DisableMCP: %+v", st)
	}
	got = read(t, p)
	if strings.Contains(got, "ithildin") || !strings.Contains(got, `"otherKey": true`) || !strings.Contains(got, `"sentry"`) {
		t.Fatalf("disable damaged config:\n%s", got)
	}
}

func TestAntigravityLegacyConfigAndDisabledEntry(t *testing.T) {
	oldApp := antigravityAppPath
	antigravityAppPath = filepath.Join(t.TempDir(), "missing.app")
	t.Cleanup(func() { antigravityAppPath = oldApp })

	e := home(t)
	legacy := e.path(".gemini", "antigravity", "mcp_config.json")
	write(t, legacy, `{"mcpServers":{"ithildin":{"disabled":true,"serverUrl":"http://127.0.0.1:1/mcp","headers":{"Authorization":"Bearer `+tok+`"}}}}`)
	a := &antigravity{e}
	if !a.Installed() {
		t.Fatal("expected Installed via legacy dir")
	}
	// Disabled entry should not report MCP=true.
	if st := a.Status(); st.MCP {
		t.Fatalf("disabled entry reported MCP=true: %+v", st)
	}
	// Enabling without agy CLI updates the legacy config in place.
	if err := a.EnableMCP("http://127.0.0.1:47390/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if st := a.Status(); !st.MCP || st.MCPToken != tok {
		t.Fatalf("status after enable: %+v", st)
	}
	if _, err := os.Stat(e.path(".gemini", "config", "mcp_config.json")); err == nil {
		t.Fatal("should not create new config when only legacy exists and agy is absent")
	}
	if err := a.DisableMCP(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, legacy), "ithildin") {
		t.Fatalf("legacy entry not removed:\n%s", read(t, legacy))
	}
}

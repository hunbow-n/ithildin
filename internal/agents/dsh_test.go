package agents

import (
	"strings"
	"testing"
)

// A made-up home patch shaped like real ones: comments, two insert lists,
// a stdio and an HTTP row, a !!js value and a switch for another row.
const dshPatch = `# My patches.
# Tokens live here, keep it private.
- insert:
    - id: mcp-notes
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: notes
        transport: stdio
        command: npx
        args: ['-y', 'notes-mcp']
        env:
          NOTES_TOKEN: secret-notes
    # The wiki needs a header.
    - id: mcp-wiki
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: wiki
        transport: streamable-http
        url: https://wiki.example.test/mcp
        headers:
          Authorization: 'Bearer wiki-token'

# Evaluated by dsh at startup.
- insert:
    - id: mcp-calendar
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: calendar
        transport: streamable-http
        url: https://calendar.example.test/mcp
        headers:
          Authorization: !!js '` + "`Bearer ${process.env.CAL}`" + `'
- id: mcp-wiki
  disabled: true
`

func TestDSHMCPAppendsAndCutsOnlyItsBlock(t *testing.T) {
	e := home(t)
	p := e.path(".dsh", "cordis.patch.yml")
	write(t, p, dshPatch)
	d := &dsh{e}
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	got := read(t, p)
	if !strings.HasPrefix(got, dshPatch) {
		t.Fatalf("existing config changed:\n%s", got)
	}
	if st := d.Status(); !st.MCP || st.MCPToken != tok || st.CanMask || st.Error != "" {
		t.Fatalf("status %+v", st)
	}
	// Re-enable replaces the block instead of adding another one.
	if err := d.EnableMCP("http://127.0.0.1:2/mcp", tok); err != nil {
		t.Fatal(err)
	}
	got = read(t, p)
	if strings.Count(got, "id: ithildin") != 1 || !strings.Contains(got, "url: 'http://127.0.0.1:2/mcp'") {
		t.Fatalf("re-enable:\n%s", got)
	}
	if read(t, p+".ithildin.bak") != dshPatch {
		t.Fatal("backup missing")
	}
	if err := d.DisableMCP(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != dshPatch {
		t.Fatalf("disable left a different file:\n%s", got)
	}
	if d.Status().MCP {
		t.Fatal("still on")
	}
}

func TestDSHMCPReplacesTemplateEmptyList(t *testing.T) {
	e := home(t)
	p := e.path(".dsh", "cordis.patch.yml")
	tmpl := "# Your patch layer.\n[]\n"
	write(t, p, tmpl)
	d := &dsh{e}
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	got := read(t, p)
	if strings.Contains(got, "[]") || !strings.HasPrefix(got, "# Your patch layer.\n"+dshBlockBegin) {
		t.Fatalf("enable:\n%s", got)
	}
	if st := d.Status(); !st.MCP || st.MCPToken != tok {
		t.Fatalf("status %+v", st)
	}
}

func TestDSHMCPCreatesConfigAndRefusesForeignEntries(t *testing.T) {
	e := home(t)
	d := &dsh{e}
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err != nil {
		t.Fatal(err)
	}
	if st := d.Status(); !st.MCP || st.MCPToken != tok {
		t.Fatalf("status %+v\n%s", st, read(t, e.path(".dsh", "cordis.patch.yml")))
	}

	p := e.path(".dsh", "cordis.patch.yml")
	foreign := "- insert:\n    - id: mine\n      name: '@deepseek-ai/dsh-mcp-client'\n      config:\n        serverName: ithildin\n        command: x\n"
	write(t, p, foreign)
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err == nil {
		t.Fatal("added a second ithildin server")
	}
	if err := d.DisableMCP(); err == nil || read(t, p) != foreign {
		t.Fatal("removed or ignored a server Ithildin did not add")
	}
	write(t, p, "[{id: a}]\n")
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err == nil {
		t.Fatal("edited a flow list")
	}
	indented := "  - id: a\n    disabled: true\n"
	write(t, p, indented)
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err == nil || read(t, p) != indented {
		t.Fatal("wrote a list dsh cannot load")
	}
	write(t, p, "a: 1\n")
	if err := d.EnableMCP("http://127.0.0.1:1/mcp", tok); err == nil {
		t.Fatal("edited a non-list file")
	}
}

func TestDSHServersMergeLayers(t *testing.T) {
	e := home(t)
	write(t, e.path(".dsh", "cordis.patch.yml"), dshPatch+"- id: mcp-search\n  disabled: false\n")
	write(t, e.path(".dsh", "profiles", "web", "cordis.patch.yml"), `- insert:
    - id: mcp-search
      name: '@deepseek-ai/dsh-mcp-client'
      disabled: true
      config:
        serverName: search
        transport: streamable-http
        url: https://search.example.test/mcp
- id: mcp
  config:
    servers:
      drive:
        transport: stdio
        command: drive-mcp
        env:
          DRIVE_TOKEN: '${credential:DRIVE}'
        enabled: false
`)
	got, err := DSHServers(e.Home)
	if err != nil {
		t.Fatal(err)
	}
	notes := got["notes"]
	if notes.Command != "npx" || strings.Join(notes.Args, " ") != "-y notes-mcp" || notes.Env["NOTES_TOKEN"] != "secret-notes" || notes.Disabled || notes.Unresolved {
		t.Fatalf("notes %+v", notes)
	}
	if w := got["wiki"]; w.URL != "https://wiki.example.test/mcp" || w.Headers["Authorization"] != "Bearer wiki-token" || !w.Disabled {
		t.Fatalf("wiki %+v", w)
	}
	if !got["calendar"].Unresolved {
		t.Fatalf("calendar %+v", got["calendar"])
	}
	if s := got["search"]; s.URL == "" || s.Disabled { // the home layer switches it back on
		t.Fatalf("search %+v", s)
	}
	if dr := got["drive"]; dr.Command != "drive-mcp" || !dr.Disabled || !dr.Unresolved {
		t.Fatalf("drive %+v", dr)
	}
	if len(got) != 5 {
		t.Fatalf("servers %+v", got)
	}
}

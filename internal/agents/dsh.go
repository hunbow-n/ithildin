package agents

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// DeepSeek Harness (dsh) composes its config from YAML patch layers. The
// home-level $DSH_HOME/cordis.patch.yml applies last, to every profile, so
// Ithildin keeps its MCP row there. The file is the user's own and full of
// comments: Ithildin appends one marked block and later cuts exactly that
// block, leaving every other byte as it was. YAML is parsed only to read.
//
// shortcut: uses ~/.dsh, not $DSH_HOME (the launchd daemon does not see the
// user's shell environment); read DSH_HOME once someone relocates it.

const (
	dshClient     = "@deepseek-ai/dsh-mcp-client"
	dshBlockBegin = "# ithildin: begin (managed by Ithildin, removed when it is turned off)"
	dshBlockEnd   = "# ithildin: end"
)

type dsh struct{ e Env }

func (d *dsh) Name() string  { return "dsh" }
func (d *dsh) Title() string { return "DeepSeek Harness" }
func (d *dsh) Installed() bool {
	for _, p := range []string{d.dir(), "/Applications/DeepSeek Harness.app", d.e.path("Applications", "DeepSeek Harness.app")} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return d.e.look("dsh") != ""
}

func (d *dsh) dir() string   { return d.e.path(".dsh") }
func (d *dsh) patch() string { return filepath.Join(d.dir(), "cordis.patch.yml") }

func (d *dsh) Status() Status {
	s := Status{Name: d.Name(), Title: d.Title(), Installed: d.Installed(), Archive: true,
		MaskingNote: "DeepSeek Harness's model traffic is not masked yet: the masking proxy speaks only the Anthropic API"}
	l, err := readDSHPatch(d.patch())
	if err != nil {
		s.Error = err.Error()
		return s
	}
	if srv, ok := l.servers["ithildin"]; ok {
		s.MCP, s.MCPToken = true, tokenIn(srv.Headers["Authorization"])
	}
	return s
}

func (d *dsh) EnableMCP(url, token string) error {
	p := d.patch()
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	rest, _ := cutDSHBlock(b)
	root, err := parseDSHRoot(rest)
	if err != nil {
		return fmt.Errorf("%s: %v", p, err)
	}
	if _, ok := dshLayerOf(root).servers["ithildin"]; ok {
		return fmt.Errorf("%s already has an MCP server named ithildin that Ithildin did not add; remove it first", p)
	}
	block := strings.Join([]string{
		dshBlockBegin,
		"- insert:",
		"    - id: ithildin",
		"      name: '" + dshClient + "'",
		"      config:",
		"        serverName: ithildin",
		"        transport: streamable-http",
		"        url: " + yamlQuote(url),
		"        headers:",
		"          Authorization: " + yamlQuote("Bearer "+token),
		dshBlockEnd,
		"",
	}, "\n")
	var out []byte
	switch {
	case root == nil: // no items yet: comments only, or nothing
		out = appendBlock(rest, block)
	case root.Style&yaml.FlowStyle != 0 && len(root.Content) == 0: // the template's "[]"
		lines := strings.SplitAfter(string(rest), "\n")
		i := root.Line - 1
		if i >= len(lines) || strings.TrimSpace(lines[i]) != "[]" {
			return fmt.Errorf("%s: cannot place the Ithildin entry next to %q; add it by hand", p, strings.TrimSpace(lines[min(i, len(lines)-1)]))
		}
		lines[i] = block
		out = []byte(strings.Join(lines, ""))
	case root.Style&yaml.FlowStyle != 0:
		return fmt.Errorf("%s is a one-line [...] list; rewrite it as a block list to let Ithildin add its entry", p)
	default:
		out = appendBlock(rest, block)
	}
	// A layout the text edit did not foresee (say, an indented root list)
	// must not leave dsh with a config it cannot load.
	if r, err := parseDSHRoot(out); err != nil || dshLayerOf(r).servers["ithildin"].URL != url {
		return fmt.Errorf("%s: cannot add the Ithildin entry to this layout; add it by hand", p)
	}
	if len(b) > 0 {
		backup(p)
	}
	return writeFile(p, out)
}

func (d *dsh) DisableMCP() error {
	p := d.patch()
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	rest, found := cutDSHBlock(b)
	if !found {
		if l, _ := readDSHPatch(p); l.servers["ithildin"].Name != "" {
			return fmt.Errorf("%s has an ithildin MCP server that Ithildin did not add; remove it by hand", p)
		}
		return nil
	}
	backup(p)
	return writeFile(p, rest)
}

func (d *dsh) EnableMasking(string) error { return fmt.Errorf("not supported yet") }
func (d *dsh) DisableMasking() error      { return nil }

// appendBlock adds block after the existing text, separated by a blank line.
func appendBlock(b []byte, block string) []byte {
	if len(bytes.TrimSpace(b)) == 0 {
		return []byte(block)
	}
	out := bytes.Clone(b)
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	return append(append(out, '\n'), block...)
}

// cutDSHBlock removes Ithildin's marked block and the blank line that
// appendBlock put before it.
func cutDSHBlock(b []byte) ([]byte, bool) {
	s := string(b)
	i := strings.Index(s, dshBlockBegin+"\n")
	if i < 0 || (i > 0 && s[i-1] != '\n') {
		return b, false
	}
	j := strings.Index(s[i:], "\n"+dshBlockEnd)
	if j < 0 {
		return b, false
	}
	end := i + j + len("\n"+dshBlockEnd)
	if end < len(s) && s[end] == '\n' {
		end++
	}
	start := i
	if strings.HasSuffix(s[:start], "\n\n") {
		start--
	}
	return []byte(s[:start] + s[end:]), true
}

// yamlQuote writes s as a single-quoted YAML scalar.
func yamlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// DSHServer is one MCP server found in a dsh patch layer.
type DSHServer struct {
	Name     string
	Command  string
	Args     []string
	Env      map[string]string
	URL      string
	Headers  map[string]string
	Disabled bool
	// Unresolved names values Ithildin cannot copy: `!!js` expressions or
	// ${credential:...} templates that dsh resolves at runtime.
	Unresolved bool
}

// DSHServers reads the MCP servers of every dsh patch layer: profile
// patches first, then the home-level one, so later layers win.
func DSHServers(home string) (map[string]DSHServer, error) {
	dir := filepath.Join(home, ".dsh")
	files, _ := filepath.Glob(filepath.Join(dir, "profiles", "*", "cordis.patch.yml"))
	sort.Strings(files)
	files = append(files, filepath.Join(dir, "cordis.patch.yml"))
	out, ids := map[string]DSHServer{}, map[string]string{}
	found := false
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			continue
		}
		found = true
		l, err := readDSHPatch(f)
		if err != nil {
			return nil, err
		}
		for n, s := range l.servers {
			out[n] = s
		}
		for id, n := range l.ids {
			ids[id] = n
		}
		for id, off := range l.off { // switches may target rows of earlier layers
			if s, ok := out[ids[id]]; ok {
				s.Disabled = off
				out[ids[id]] = s
			}
		}
	}
	if !found {
		return nil, errors.New("no DeepSeek Harness config in ~/.dsh")
	}
	return out, nil
}

// dshLayer is what one patch file says about MCP servers.
type dshLayer struct {
	servers map[string]DSHServer // by server name
	ids     map[string]string    // row id -> server name
	off     map[string]bool      // `- id: X` + `disabled:` switches, by row id
}

func readDSHPatch(p string) (dshLayer, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return dshLayerOf(nil), nil
	}
	if err != nil {
		return dshLayer{}, err
	}
	root, err := parseDSHRoot(b)
	if err != nil {
		return dshLayer{}, fmt.Errorf("%s: %v", p, err)
	}
	return dshLayerOf(root), nil
}

// parseDSHRoot returns the top-level list of a patch file; nil when the
// file has no items yet.
func parseDSHRoot(b []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("not valid YAML: %v", err)
	}
	if len(doc.Content) == 0 {
		return nil, nil
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.ShortTag() == "!!null" {
		return nil, nil
	}
	if root.Kind != yaml.SequenceNode {
		return nil, errors.New("not a YAML list of patch entries")
	}
	return root, nil
}

// dshLayerOf collects dsh-mcp-client rows (from insert lists and from
// rows themselves), the Settings servers of the `mcp` manager entry, and
// `disabled` switches that target rows by id.
func dshLayerOf(root *yaml.Node) dshLayer {
	l := dshLayer{servers: map[string]DSHServer{}, ids: map[string]string{}, off: map[string]bool{}}
	if root == nil {
		return l
	}
	row := func(n *yaml.Node) {
		id, name, cfg := scalar(get(n, "id")), scalar(get(n, "name")), get(n, "config")
		switch {
		case name == dshClient && cfg != nil:
			s := dshServer(cfg)
			s.Disabled = scalar(get(n, "disabled")) == "true"
			if s.Name != "" {
				l.servers[s.Name] = s
				l.ids[id] = s.Name
			}
		case id == "mcp" && cfg != nil: // Settings servers of the MCP manager
			servers := get(cfg, "servers")
			if servers == nil || servers.Kind != yaml.MappingNode {
				return
			}
			for i := 0; i+1 < len(servers.Content); i += 2 {
				s := dshServer(servers.Content[i+1])
				s.Name = servers.Content[i].Value
				s.Disabled = scalar(get(servers.Content[i+1], "enabled")) == "false"
				l.servers[s.Name] = s
			}
		case id != "" && name == "" && get(n, "disabled") != nil:
			l.off[id] = scalar(get(n, "disabled")) == "true"
		}
	}
	for _, item := range root.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		if ins := get(item, "insert"); ins != nil && ins.Kind == yaml.SequenceNode {
			for _, r := range ins.Content {
				row(r)
			}
			continue
		}
		row(item)
	}
	for id, off := range l.off { // switches for rows of this same layer
		if s, ok := l.servers[l.ids[id]]; ok {
			s.Disabled = off
			l.servers[l.ids[id]] = s
		}
	}
	return l
}

func dshServer(cfg *yaml.Node) DSHServer {
	s := DSHServer{Name: scalar(get(cfg, "serverName"))}
	check := func(n *yaml.Node) string {
		v := scalar(n)
		if n != nil && (!plainTag(n) || strings.Contains(v, "${credential:")) {
			s.Unresolved = true
		}
		return v
	}
	s.Command, s.URL = check(get(cfg, "command")), check(get(cfg, "url"))
	if a := get(cfg, "args"); a != nil {
		if a.Kind != yaml.SequenceNode {
			s.Unresolved = true
		}
		for _, n := range a.Content {
			s.Args = append(s.Args, check(n))
		}
	}
	strMap := func(n *yaml.Node) map[string]string {
		if n == nil {
			return nil
		}
		if n.Kind != yaml.MappingNode {
			s.Unresolved = true
			return nil
		}
		m := map[string]string{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			m[n.Content[i].Value] = check(n.Content[i+1])
		}
		return m
	}
	s.Env, s.Headers = strMap(get(cfg, "env")), strMap(get(cfg, "headers"))
	return s
}

// get returns the value of key in a mapping node.
func get(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

// plainTag reports a scalar of a standard type, not a `!!js` expression.
func plainTag(n *yaml.Node) bool {
	if n.Kind != yaml.ScalarNode {
		return false
	}
	switch n.ShortTag() {
	case "!!str", "!!int", "!!float", "!!bool", "!!null":
		return true
	}
	return false
}

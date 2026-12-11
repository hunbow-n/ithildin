package agents

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/tailscale/hujson"
)

// OpenCode keeps its config in ~/.config/opencode/opencode.json or
// opencode.jsonc (JSON with comments). OpenCode has no `mcp remove`, so
// Ithildin edits the file itself through hujson, which keeps comments and
// formatting of everything it does not touch.

// OpenCode 2.x reads MCP servers from mcp.servers; 1.x read mcp.<name>.
// Ithildin writes the 2.x form and clears both.
var opencodeEntries = []string{"/mcp/servers/ithildin", "/mcp/ithildin"}

type opencode struct{ e Env }

func (o *opencode) Name() string  { return "opencode" }
func (o *opencode) Title() string { return "OpenCode" }
func (o *opencode) Installed() bool {
	_, err := os.Stat(o.dir())
	return err == nil || o.e.look("opencode") != ""
}

func (o *opencode) dir() string { return o.e.path(".config", "opencode") }

// configs returns the config files that exist. OpenCode merges both;
// `opencode mcp add` writes to opencode.json, so it comes first.
func (o *opencode) configs() []string {
	var out []string
	for _, n := range []string{"opencode.json", "opencode.jsonc"} {
		if _, err := os.Stat(filepath.Join(o.dir(), n)); err == nil {
			out = append(out, filepath.Join(o.dir(), n))
		}
	}
	return out
}

func (o *opencode) Status() Status {
	s := Status{Name: o.Name(), Title: o.Title(), Installed: o.Installed(), Archive: true,
		MaskingNote: "OpenCode's model traffic is not masked yet: the masking proxy speaks only the Anthropic API"}
	for _, p := range o.configs() {
		v, err := readJSONC(p)
		if err != nil {
			continue
		}
		for _, ptr := range opencodeEntries {
			if e := v.Find(ptr); e != nil {
				s.MCP, s.MCPToken = true, tokenIn(string(e.Pack()))
				return s
			}
		}
	}
	return s
}

func (o *opencode) EnableMCP(url, token string) error {
	p := filepath.Join(o.dir(), "opencode.json")
	if cs := o.configs(); len(cs) > 0 {
		p = cs[0]
	}
	v, err := readJSONC(p)
	if err != nil {
		return err
	}
	entry := map[string]any{"type": "remote", "url": url, "headers": map[string]string{"Authorization": "Bearer " + token}}
	if string(v.Pack()) == "{}\n" { // nothing to keep: a plain new file
		return writeJSON(p, map[string]any{"mcp": map[string]any{"servers": map[string]any{"ithildin": entry}}})
	}
	// Drop entries first, so a 1.x entry is not left next to the 2.x one.
	removeMember(&v, "mcp", "ithildin")
	removeMember(&v, "mcp", "servers", "ithildin")
	mcp, err := childObject(v.Value.(*hujson.Object), "mcp")
	if err != nil {
		return fmt.Errorf("%s: %v", p, err)
	}
	servers, err := childObject(mcp, "servers")
	if err != nil {
		return fmt.Errorf("%s: %v", p, err)
	}
	b, _ := json.Marshal(entry)
	val, err := hujson.Parse(b)
	if err != nil {
		return err
	}
	addMember(servers, "ithildin", val)
	backup(p)
	return writeFile(p, v.Pack())
}

func (o *opencode) DisableMCP() error {
	for _, p := range o.configs() {
		v, err := readJSONC(p)
		if err != nil {
			return err
		}
		a, b := removeMember(&v, "mcp", "servers", "ithildin"), removeMember(&v, "mcp", "ithildin")
		if !a && !b {
			continue
		}
		backup(p)
		if err := writeFile(p, v.Pack()); err != nil {
			return err
		}
	}
	return nil
}

func (o *opencode) EnableMasking(string) error { return fmt.Errorf("not supported yet") }
func (o *opencode) DisableMasking() error      { return nil }

// readJSONC parses a JSON-with-comments file; a missing or empty file is {}.
func readJSONC(p string) (hujson.Value, error) {
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return hujson.Value{}, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		b = []byte("{}\n")
	}
	v, err := hujson.Parse(b)
	if err != nil {
		return v, fmt.Errorf("%s is not valid JSON: %v", p, err)
	}
	if v.Value.Kind() != '{' {
		return v, fmt.Errorf("%s is not a JSON object", p)
	}
	return v, nil
}

// hujson.Patch drops trailing commas of the objects it touches, so
// Ithildin edits the syntax tree itself and copies the neighbours' layout.

func memberIndex(o *hujson.Object, name string) int {
	for i, m := range o.Members {
		if lit, ok := m.Name.Value.(hujson.Literal); ok && lit.String() == name {
			return i
		}
	}
	return -1
}

// childObject returns the object member name, adding an empty one if missing.
func childObject(o *hujson.Object, name string) (*hujson.Object, error) {
	if i := memberIndex(o, name); i >= 0 {
		obj, ok := o.Members[i].Value.Value.(*hujson.Object)
		if !ok {
			return nil, fmt.Errorf("%q is not an object", name)
		}
		return obj, nil
	}
	obj := &hujson.Object{}
	addMember(o, name, hujson.Value{Value: obj})
	return obj, nil
}

// addMember appends a member laid out like the current last one.
func addMember(o *hujson.Object, name string, val hujson.Value) {
	m := hujson.ObjectMember{Name: hujson.Value{Value: hujson.String(name)}, Value: val}
	if n := len(o.Members); n > 0 {
		last := o.Members[n-1]
		m.Name.BeforeExtra = bytes.Clone(last.Name.BeforeExtra)
		m.Value.BeforeExtra = bytes.Clone(last.Value.BeforeExtra)
		if last.Value.AfterExtra != nil { // a trailing comma stays at the end
			m.Value.AfterExtra = hujson.Extra{}
		}
	}
	o.Members = append(o.Members, m)
}

// removeMember deletes the member at path; it reports whether it was there.
func removeMember(v *hujson.Value, path ...string) bool {
	o, _ := v.Value.(*hujson.Object)
	for _, name := range path[:len(path)-1] {
		if o == nil {
			return false
		}
		i := memberIndex(o, name)
		if i < 0 {
			return false
		}
		o, _ = o.Members[i].Value.Value.(*hujson.Object)
	}
	if o == nil {
		return false
	}
	i := memberIndex(o, path[len(path)-1])
	if i < 0 {
		return false
	}
	removed, wasLast := o.Members[i], i == len(o.Members)-1
	o.Members = slices.Delete(o.Members, i, i+1)
	if wasLast && i > 0 {
		// The last value's AfterExtra decides the trailing comma; keep it as it was.
		prev := &o.Members[i-1].Value
		switch {
		case removed.Value.AfterExtra == nil:
			prev.AfterExtra = nil
		case prev.AfterExtra == nil:
			prev.AfterExtra = hujson.Extra{}
		}
	}
	return true
}

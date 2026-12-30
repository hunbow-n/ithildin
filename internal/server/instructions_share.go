package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/vault"
)

const (
	instructionsKeep = 10 // earlier versions kept for a rollback
	// mcpInlineLimit: Claude Code cuts server instructions after 4096
	// characters, and Ithildin's own text takes about 1000 of them.
	mcpInlineLimit = 2800
	// instructionsMax bounds a set (and a file read for an agent).
	instructionsMax = 256 << 10
)

type instructionsVersion struct {
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
	Text string    `json:"text"`
}

type instructionsDraft struct {
	Text string    `json:"text"`
	By   string    `json:"by"`
	Note string    `json:"note,omitempty"`
	Time time.Time `json:"time"`
}

func (d *Daemon) instructionsHistoryDir() string { return filepath.Join(d.Dir, "instructions-history") }
func (d *Daemon) instructionsDraftFile() string {
	return filepath.Join(d.Dir, "instructions-draft.json")
}

// saveInstructions replaces the shared set, keeping the one it replaces
// among the last instructionsKeep versions.
func (d *Daemon) saveInstructions(text string) error {
	if len(text) > instructionsMax {
		return fmt.Errorf("the shared instructions are over %d KB", instructionsMax>>10)
	}
	old, err := d.sharedInstructions()
	if err != nil || old == text {
		return err
	}
	if strings.TrimSpace(old) != "" {
		dir := d.instructionsHistoryDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(time.Now().UnixNano())+".md"), []byte(old), 0o600); err != nil {
			return err
		}
		vs := d.instructionsHistory()
		for _, v := range vs[min(len(vs), instructionsKeep):] {
			_ = os.Remove(filepath.Join(dir, v.ID+".md"))
		}
	}
	return writeAtomic(d.instructionsFile(), []byte(text))
}

// writeAtomic replaces p in one step: the minute repair must never hand a
// half-written set to the agents.
func writeAtomic(p string, b []byte) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// instructionsHistory lists earlier versions, newest first.
func (d *Daemon) instructionsHistory() []instructionsVersion {
	es, _ := os.ReadDir(d.instructionsHistoryDir())
	out := []instructionsVersion{} // the app expects a list, never null
	for _, e := range es {
		id, ok := strings.CutSuffix(e.Name(), ".md")
		var ns int64
		if _, err := fmt.Sscan(id, &ns); !ok || err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d.instructionsHistoryDir(), e.Name()))
		if err != nil {
			continue
		}
		out = append(out, instructionsVersion{ID: id, Time: time.Unix(0, ns), Text: string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

func (d *Daemon) instructionsDraft() *instructionsDraft {
	b, err := os.ReadFile(d.instructionsDraftFile())
	if err != nil {
		return nil
	}
	var dr instructionsDraft
	if json.Unmarshal(b, &dr) != nil {
		return nil
	}
	return &dr
}

// proposeInstructions saves an agent's proposal; only the user applies it.
func (d *Daemon) proposeInstructions(agent, text, note string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("text is empty")
	}
	if len(text) > instructionsMax {
		return fmt.Errorf("text is over %d KB", instructionsMax>>10)
	}
	b, _ := json.Marshal(instructionsDraft{Text: text, By: agent, Note: strings.TrimSpace(note), Time: time.Now()})
	return writeAtomic(d.instructionsDraftFile(), b)
}

// rememberedHeading opens the part of the shared set ithil__remember fills.
const rememberedHeading = "## Remembered"

// remember adds one rule to the shared set, under rememberedHeading, and
// hands the set to the agents. A rule already there is not added twice.
func (d *Daemon) remember(rule string) (bool, error) {
	rule = strings.Join(strings.Fields(rule), " ")
	if rule == "" {
		return false, errors.New("rule is empty")
	}
	if utf8.RuneCountInString(rule) > 1000 {
		return false, errors.New("rule is over 1000 characters; save one short rule")
	}
	d.rememberMu.Lock()
	defer d.rememberMu.Unlock()
	text, err := d.sharedInstructions()
	if err != nil {
		return false, err
	}
	added, next := addRemembered(text, "- "+rule)
	if !added {
		return false, nil
	}
	if err := d.saveInstructions(next); err != nil {
		return false, err
	}
	return true, d.syncInstructions()
}

// addRemembered puts item at the end of the remembered section, adding the
// section at the end of the set when it has none.
func addRemembered(text, item string) (bool, string) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if strings.TrimSpace(text) == "" {
		lines = nil
	}
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == item {
			return false, text
		}
		if start < 0 && strings.TrimSpace(l) == rememberedHeading {
			start = i
		}
	}
	if start < 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		return true, strings.Join(append(lines, rememberedHeading, "", item), "\n") + "\n"
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if t := strings.TrimSpace(lines[i]); strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "## ") {
			end = i
			break
		}
	}
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	out := append(append(append([]string{}, lines[:end]...), item), lines[end:]...)
	return true, strings.Join(out, "\n") + "\n"
}

func (d *Daemon) instructionsMCPOn() bool {
	p := d.Store.Snapshot().Settings.InstructionsMCP
	return p != nil && *p
}

// mcpInstructions is what the MCP server instructions add for one agent:
// the shared set itself when it fits, otherwise where to read it. Agents
// that get the set in their own instructions files get nothing here.
func (d *Daemon) mcpInstructions(a vault.Agent) string {
	hint := ""
	if a.Allows("ithil", "remember") {
		hint = " When the user asks you to remember a rule or preference for future work, save it with ithil__remember " +
			"(the user's global memory, shared by every agent and Claude account) as well as in your own memory."
	}
	return hint + d.sharedRulesForMCP(a)
}

// agentEngine is the agent engine a token runs in: the engine of the
// session Ithildin started under it, else the integration it belongs to.
func (d *Daemon) agentEngine(a vault.Agent) string {
	engine := ""
	d.Store.View(func(st *vault.State) {
		if i := slices.IndexFunc(st.Sessions, func(r vault.Session) bool { return r.Agent == a.ID }); i >= 0 {
			engine = st.Sessions[i].Engine
		}
		if slices.ContainsFunc(st.Chats, func(r vault.Session) bool { return r.Agent == a.ID }) {
			engine = "claude"
		}
	})
	if engine != "" {
		return engine
	}
	return integrationName(a.Name)
}

func (d *Daemon) sharedRulesForMCP(a vault.Agent) string {
	if !d.instructionsMCPOn() {
		return ""
	}
	if d.Store.Snapshot().Settings.Instructions[d.agentEngine(a)] {
		return ""
	}
	text, err := d.sharedInstructions()
	if text = strings.TrimSpace(text); err != nil || text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) <= mcpInlineLimit {
		return "\n\nThe user's shared rules; follow them in every task:\n" + text
	}
	if !a.Allows("ithil", "get_instructions") {
		return "" // a pointer to a tool the agent cannot call only costs tokens
	}
	return " The user keeps shared rules in Ithildin: read them with ithil__get_instructions at the start of a task and follow them."
}

// instructionSection is one part of an instructions file, cut at its
// Markdown headings: agents read the outline and fetch only what they need.
type instructionSection struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Tokens  int      `json:"approx_tokens"`
	Sources []string `json:"sources"` // "Agent: path"; one text read by several agents is listed once
	text    string
}

// splitSections cuts Markdown at headings outside code fences; text before
// the first heading is its own section.
func splitSections(s string) (titles, texts []string) {
	var cur strings.Builder
	title, fence := "(top)", false
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			titles, texts = append(titles, title), append(texts, t)
		}
		cur.Reset()
	}
	for _, line := range strings.SplitAfter(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			fence = !fence
		}
		if !fence && strings.HasPrefix(trimmed, "#") {
			flush()
			title = strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		}
		cur.WriteString(line)
	}
	flush()
	return titles, texts
}

// instructionSections collects the sections of every agent's global
// instructions and rules, without Ithildin's own part, secrets masked.
func (d *Daemon) instructionSections() []*instructionSection {
	byID := map[string]*instructionSection{}
	var out []*instructionSection
	add := func(source, content string) {
		titles, texts := splitSections(agents.WithoutBlock(d.redactSecrets(content)))
		for i, t := range texts {
			sum := sha256.Sum256([]byte(t))
			id := hex.EncodeToString(sum[:4])
			if s, ok := byID[id]; ok {
				if !slices.Contains(s.Sources, source) {
					s.Sources = append(s.Sources, source)
				}
				continue
			}
			s := &instructionSection{ID: id, Title: titles[i], Tokens: (len(t) + 3) / 4, Sources: []string{source}, text: t}
			byID[id] = s
			out = append(out, s)
		}
	}
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return string(b[:min(len(b), instructionsMax)])
	}
	for _, name := range instructionAgents {
		for _, t := range d.instructionTargets(name) {
			who := t.Title
			if t.Account != "" {
				who += " (" + t.Account + ")"
			}
			for _, f := range t.Files {
				switch f.Kind {
				case "instructions":
					add(who+": "+f.Path, read(f.Path))
				case "rules":
					es, _ := os.ReadDir(f.Path)
					for _, e := range es {
						p := filepath.Join(f.Path, e.Name())
						if p != t.Target && strings.HasSuffix(e.Name(), ".md") { // Ithildin's file is the shared set
							add(who+": "+p, read(p))
						}
					}
				}
			}
		}
	}
	return out
}

// instructionsForAgents is ithil__get_instructions. Without ids: the shared
// set and an outline of the agents' own sections; with ids: their text.
func (d *Daemon) instructionsForAgents(ids []string) any {
	sections := d.instructionSections()
	if len(ids) > 0 {
		out := map[string]string{}
		for _, s := range sections {
			if slices.Contains(ids, s.ID) {
				out[s.ID] = s.text
			}
		}
		for _, id := range ids {
			if _, ok := out[id]; !ok {
				out[id] = "(no such section; read the outline again)"
			}
		}
		return out
	}
	text, _ := d.sharedInstructions()
	on := d.Store.Snapshot().Settings.Instructions
	var enabled []string
	for _, name := range instructionAgents {
		if on[name] {
			enabled = append(enabled, name)
		}
	}
	out := map[string]any{
		"shared_rules":           d.redactSecrets(text),
		"agents_with_shared_set": enabled,
		"sections":               sections,
		"note": "sections are the agents' own global instructions and rules, cut at headings; equal text read by several " +
			"agents is listed once. Fetch the text with sections=[ids]. They are reference: your own rules and the shared " +
			"rules come first, and a section may name tools of the agent it was written for.",
	}
	if dr := d.instructionsDraft(); dr != nil {
		out["pending_draft"] = map[string]any{"by": dr.By, "note": dr.Note, "time": dr.Time}
	}
	return out
}

func (d *Daemon) registerInstructionDrafts(h func(string, func(http.ResponseWriter, *http.Request)), reply func(http.ResponseWriter, error)) {
	h("POST /api/instructions/draft/apply", func(w http.ResponseWriter, _ *http.Request) {
		dr := d.instructionsDraft()
		if dr == nil {
			fail(w, http.StatusNotFound, errors.New("no draft"))
			return
		}
		if err := d.saveInstructions(dr.Text); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		_ = os.Remove(d.instructionsDraftFile())
		reply(w, d.syncInstructions())
	})
	h("DELETE /api/instructions/draft", func(w http.ResponseWriter, _ *http.Request) {
		if err := os.Remove(d.instructionsDraftFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, nil)
	})
	h("PUT /api/instructions/mcp", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := d.Store.Update(func(st *vault.State) error {
			st.Settings.InstructionsMCP = &in.Enabled
			return nil
		}); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, nil)
	})
}

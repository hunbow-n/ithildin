package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Agents that can get the shared instructions. Codex and Qwen go first:
// Claude leaves out its own file when a block in a shared CLAUDE.md
// already reaches it.
var instructionAgents = []string{"codex", "qwen", "claude"}

type instructionAgent struct {
	Name      string                     `json:"name"`
	Title     string                     `json:"title"`
	Installed bool                       `json:"installed"`
	Enabled   bool                       `json:"enabled"`
	Targets   []agents.InstructionTarget `json:"targets"`
}

type instructionsView struct {
	Text    string                `json:"text"`
	Agents  []instructionAgent    `json:"agents"`
	MCP     bool                  `json:"mcp"` // also served to agents over MCP
	Draft   *instructionsDraft    `json:"draft,omitempty"`
	History []instructionsVersion `json:"history"`
	Error   string                `json:"error,omitempty"`
}

func (d *Daemon) instructionsFile() string { return filepath.Join(d.Dir, "instructions.md") }

func (d *Daemon) sharedInstructions() (string, error) {
	b, err := os.ReadFile(d.instructionsFile())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

// instructionTargets lists where an agent reads global instructions. With
// Claude accounts ~/.claude is retired, so every account is a target.
func (d *Daemon) instructionTargets(name string) []agents.InstructionTarget {
	env := d.agentEnv()
	switch name {
	case "codex":
		return []agents.InstructionTarget{env.CodexInstructions()}
	case "qwen":
		return []agents.InstructionTarget{env.QwenInstructions()}
	}
	profiles := d.Store.Snapshot().ClaudeProfiles
	if len(profiles) == 0 {
		return []agents.InstructionTarget{agents.ClaudeInstructions(filepath.Join(env.Home, ".claude"), "")}
	}
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []agents.InstructionTarget
	for _, n := range names {
		title := profiles[n].DisplayName
		if title == "" {
			title = n
		}
		out = append(out, agents.ClaudeInstructions(vault.ClaudeProfileDir(d.Dir, n), title))
	}
	return out
}

// instructionAgentInstalled: Claude accounts count, they leave no ~/.claude.
func (d *Daemon) instructionAgentInstalled(name string) bool {
	a, _ := d.agentEnv().Get(name)
	return a.Installed() || name == "claude" && len(d.Store.Snapshot().ClaudeProfiles) > 0
}

func (d *Daemon) instructionsView() instructionsView {
	text, err := d.sharedInstructions()
	v := instructionsView{Text: text, MCP: d.instructionsMCPOn(), Draft: d.instructionsDraft(), History: d.instructionsHistory()}
	if err != nil {
		v.Error = err.Error()
	}
	on := d.Store.Snapshot().Settings.Instructions
	var all []agents.InstructionTarget
	for _, name := range instructionAgents {
		a, _ := d.agentEnv().Get(name)
		v.Agents = append(v.Agents, instructionAgent{Name: name, Title: a.Title(), Installed: d.instructionAgentInstalled(name),
			Enabled: on[name], Targets: d.instructionTargets(name)})
		all = append(all, v.Agents[len(v.Agents)-1].Targets...)
	}
	agents.LinkShared(all)
	i := 0
	for a := range v.Agents { // LinkShared filled the copies in all
		v.Agents[a].Targets = all[i : i+len(v.Agents[a].Targets)]
		i += len(v.Agents[a].Targets)
	}
	return v
}

// syncInstructions makes every agent match the user's switches: Ithildin's
// part is written for the agents turned on and removed from the rest.
func (d *Daemon) syncInstructions() error {
	d.instructionsMu.Lock()
	defer d.instructionsMu.Unlock()
	text, err := d.sharedInstructions()
	if err != nil {
		return err
	}
	on := d.Store.Snapshot().Settings.Instructions
	var errs []error
	// Removals first: an agent turned off must not take out the block of
	// one turned on when both read the same file through a symlink.
	for _, pass := range []bool{false, true} {
		for _, name := range instructionAgents {
			if on[name] != pass || pass && !d.instructionAgentInstalled(name) {
				continue
			}
			for _, t := range d.instructionTargets(name) {
				if err := t.Apply(text, pass); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", t.Title, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// repairInstructions is syncInstructions for background callers.
func (d *Daemon) repairInstructions() {
	if err := d.syncInstructions(); err != nil {
		d.Audit.Add(hub.Event{Kind: "system", Server: "instructions", Tool: "instructions.sync", Outcome: "error", Error: err.Error()})
	}
}

func (d *Daemon) registerInstructions(h func(string, func(http.ResponseWriter, *http.Request))) {
	reply := func(w http.ResponseWriter, err error) {
		v := d.instructionsView()
		if err != nil {
			v.Error = err.Error()
			writeJSON(w, http.StatusConflict, v)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
	d.registerInstructionDrafts(h, reply)
	h("GET /api/instructions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, d.instructionsView())
	})
	h("PUT /api/instructions", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := d.saveInstructions(in.Text); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		reply(w, d.syncInstructions())
	})
	h("POST /api/instructions/{agent}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		name := r.PathValue("agent")
		known := false
		for _, n := range instructionAgents {
			known = known || n == name
		}
		if !known {
			fail(w, http.StatusNotFound, fmt.Errorf("unknown agent %q", name))
			return
		}
		if err := d.Store.Update(func(st *vault.State) error {
			if st.Settings.Instructions == nil {
				st.Settings.Instructions = map[string]bool{}
			}
			if in.Enabled {
				st.Settings.Instructions[name] = true
			} else {
				delete(st.Settings.Instructions, name)
			}
			return nil
		}); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		reply(w, d.syncInstructions())
	})
}

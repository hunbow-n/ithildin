package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Integration is one agent's state for the app.
type Integration struct {
	agents.Status
	Enabled bool `json:"enabled"`
}

func (d *Daemon) agentEnv() agents.Env {
	home, _ := os.UserHomeDir()
	if h := os.Getenv("ITHIL_AGENTS_HOME"); h != "" {
		home = h
	}
	return agents.Env{Home: home}
}

func (d *Daemon) validToken(tok string) bool {
	if tok == "" {
		return false
	}
	_, err := d.Store.Authenticate(tok)
	return err == nil
}

// Integrations lists supported agents with their state.
func (d *Daemon) Integrations() []Integration {
	enabled := d.Store.Snapshot().Settings.Integrations
	var out []Integration
	for _, a := range d.agentEnv().All() {
		if a.Name() == "claude" {
			if p, ok := d.activeClaudeIntegration(); ok {
				a = p
			}
		}
		st := a.Status()
		st.Name = integrationName(st.Name)
		st.MCP = st.MCP && d.validToken(st.MCPToken)
		st.Masking = st.Masking && d.validToken(st.MaskingToken)
		// The switch is stored under the app's key, also for a profile's agent.
		out = append(out, Integration{Status: st, Enabled: enabled[st.Name]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Installed && !out[j].Installed })
	return out
}

// AgentIntegration is an integration as agents see it: no tokens, paths or
// errors, which may carry paths.
type AgentIntegration struct {
	Name      string `json:"name"`
	Title     string `json:"title"`
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	MCP       bool   `json:"mcp"`
	Masking   bool   `json:"masking"`
	CanMask   bool   `json:"can_mask"`
}

func (d *Daemon) agentIntegrations() []AgentIntegration {
	var out []AgentIntegration
	for _, it := range d.Integrations() {
		out = append(out, AgentIntegration{Name: it.Name, Title: it.Title, Installed: it.Installed,
			Enabled: it.Enabled, MCP: it.MCP, Masking: it.Masking, CanMask: it.CanMask})
	}
	return out
}

// SetIntegration turns an agent on (MCP + masking where possible) or off.
func (d *Daemon) SetIntegration(name string, on bool) (Integration, error) {
	a, err := d.agentEnv().Get(name)
	if err != nil {
		return Integration{}, err
	}
	if err := d.Store.Update(func(st *vault.State) error {
		if st.Settings.Integrations == nil {
			st.Settings.Integrations = map[string]bool{}
		}
		if on {
			st.Settings.Integrations[name] = true
		} else {
			delete(st.Settings.Integrations, name)
		}
		return nil
	}); err != nil {
		return Integration{}, err
	}
	profile, perAccount := d.activeClaudeProfile()
	switch {
	case name == "claude" && perAccount:
		// Claude runs per account: only the active profile is configured,
		// and the global config Claude no longer reads must not come back.
		if on {
			err = d.configureClaudeProfileIntegration(profile)
		} else {
			d.revokeClaudeProfileIntegrations()
		}
		err = errors.Join(err, d.keepGlobalClaudeMCP(on))
		a = d.claudeProfileIntegration(profile)
	case on:
		err = d.applyIntegration(a, true)
	default:
		err = d.removeIntegration(a)
		if name == "claude" {
			d.revokeClaudeProfileIntegrations()
		}
	}
	d.Audit.Add(hub.Event{Kind: "system", Server: name, Tool: map[bool]string{true: "agent.on", false: "agent.off"}[on], Outcome: outcome(err), Error: errString(err)})
	st := a.Status()
	st.Name = integrationName(st.Name)
	st.MCP = st.MCP && d.validToken(st.MCPToken)
	st.Masking = st.Masking && d.validToken(st.MaskingToken)
	if err != nil {
		st.Error = err.Error()
	}
	return Integration{Status: st, Enabled: on}, err
}

func outcome(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

func errString(err error) string {
	if err != nil {
		return err.Error()
	}
	return ""
}

func (d *Daemon) mcpURL() string { return "http://" + d.Store.Snapshot().Settings.Listen + "/mcp" }
func (d *Daemon) claudeHookURL() string {
	return "http://" + d.Store.Snapshot().Settings.Listen + claudeHookPath
}
func (d *Daemon) proxyBase() string {
	return "http://" + d.Store.Snapshot().Settings.Listen + "/anthropic/"
}

// issue revokes an agent token by name and creates a new one.
func (d *Daemon) issue(name string, scopes, projects, chatSources []string) (string, error) {
	_ = d.Hub.RevokeAgent(name, "")
	_, tok, err := d.Store.AddAgentWithRestrictions(name, scopes, projects, chatSources, 0)
	return tok, err
}

// integrationScopes returns the scopes to use when (re-)issuing an integration
// token: the existing agent's scopes if present, otherwise remembered scopes
// from Settings.IntegrationScopes, defaulting to ["*"].
func (d *Daemon) integrationScopes(name string) []string {
	st := d.Store.Snapshot()
	for _, ag := range st.Agents {
		if ag.Name == name && len(ag.Scopes) > 0 {
			return append([]string(nil), ag.Scopes...)
		}
	}
	if saved := st.Settings.IntegrationScopes[name]; len(saved) > 0 {
		return append([]string(nil), saved...)
	}
	return []string{"*"}
}

// integrationProjects returns the project restrictions to use when (re-)issuing
// an integration token: the existing agent's projects if present, otherwise
// remembered projects from Settings.IntegrationProjects.
func (d *Daemon) integrationProjects(name string) []string {
	st := d.Store.Snapshot()
	for _, ag := range st.Agents {
		if ag.Name == name {
			if len(ag.Projects) > 0 {
				return append([]string(nil), ag.Projects...)
			}
			return nil
		}
	}
	if saved := st.Settings.IntegrationProjects[name]; len(saved) > 0 {
		return append([]string(nil), saved...)
	}
	return nil
}

// integrationChatSources returns the chat source restrictions to use when
// (re-)issuing an integration token: the existing agent's chat sources if
// present, otherwise remembered rules from Settings.IntegrationChatSources.
func (d *Daemon) integrationChatSources(name string) []string {
	st := d.Store.Snapshot()
	for _, ag := range st.Agents {
		if ag.Name == name {
			if len(ag.ChatSources) > 0 {
				return append([]string(nil), ag.ChatSources...)
			}
			return nil
		}
	}
	if saved := st.Settings.IntegrationChatSources[name]; len(saved) > 0 {
		return append([]string(nil), saved...)
	}
	return nil
}

// syncIntegrationScopes updates Settings.IntegrationScopes when an integration
// token's scopes are edited, so a disconnect/reconnect cycle preserves them.
func (d *Daemon) syncIntegrationScopes(name string, scopes []string) {
	if !d.isIntegrationTokenName(name) {
		return
	}
	_ = d.Store.Update(func(st *vault.State) error {
		if slices.Equal(scopes, []string{"*"}) {
			delete(st.Settings.IntegrationScopes, name)
			return nil
		}
		if st.Settings.IntegrationScopes == nil {
			st.Settings.IntegrationScopes = map[string][]string{}
		}
		st.Settings.IntegrationScopes[name] = append([]string(nil), scopes...)
		return nil
	})
}

// syncIntegrationProjects updates Settings.IntegrationProjects when an
// integration token's projects are edited, so re-enabling preserves them.
func (d *Daemon) syncIntegrationProjects(name string, projects []string) {
	if !d.isIntegrationTokenName(name) {
		return
	}
	_ = d.Store.Update(func(st *vault.State) error {
		if len(projects) == 0 {
			delete(st.Settings.IntegrationProjects, name)
			return nil
		}
		if st.Settings.IntegrationProjects == nil {
			st.Settings.IntegrationProjects = map[string][]string{}
		}
		st.Settings.IntegrationProjects[name] = append([]string(nil), projects...)
		return nil
	})
}

// syncIntegrationChatSources updates Settings.IntegrationChatSources when an
// integration token's chat sources are edited, so re-enabling preserves them.
func (d *Daemon) syncIntegrationChatSources(name string, chatSources []string) {
	if !d.isIntegrationTokenName(name) {
		return
	}
	_ = d.Store.Update(func(st *vault.State) error {
		if len(chatSources) == 0 {
			delete(st.Settings.IntegrationChatSources, name)
			return nil
		}
		if st.Settings.IntegrationChatSources == nil {
			st.Settings.IntegrationChatSources = map[string][]string{}
		}
		st.Settings.IntegrationChatSources[name] = append([]string(nil), chatSources...)
		return nil
	})
}

func (d *Daemon) isIntegrationTokenName(name string) bool {
	if strings.HasPrefix(name, "ccp-") && !strings.HasSuffix(name, "-proxy") {
		return true
	}
	_, err := d.agentEnv().Get(name)
	return err == nil
}

func (d *Daemon) rememberIntegrationScopes(name string) {
	st := d.Store.Snapshot()
	for _, ag := range st.Agents {
		if ag.Name == name {
			d.syncIntegrationScopes(name, ag.Scopes)
			d.syncIntegrationProjects(name, ag.Projects)
			d.syncIntegrationChatSources(name, ag.ChatSources)
			return
		}
	}
}

func (d *Daemon) validIntegrationToken(name, token string) bool {
	a, err := d.Store.Authenticate(token)
	return err == nil && a.Name == name
}

// activeClaudeProfile is the account Claude Code runs under, set by the
// CLI on a switch; false before accounts are split.
func (d *Daemon) activeClaudeProfile() (string, bool) {
	data, err := os.ReadFile(filepath.Join(d.Dir, "claude-active-profile"))
	if err != nil {
		return "", false
	}
	name := strings.TrimSpace(string(data))
	_, ok := d.Store.Snapshot().ClaudeProfiles[name]
	return name, ok
}

func (d *Daemon) activeClaudeIntegration() (agents.Agent, bool) {
	name, ok := d.activeClaudeProfile()
	if !ok {
		return nil, false
	}
	return d.claudeProfileIntegration(name), true
}

// integrationName keeps the app's key "claude" for a profile's agent.
func integrationName(name string) string {
	if strings.HasPrefix(name, "ccp-") {
		return "claude"
	}
	return name
}

// keepGlobalClaudeMCP leaves ~/.claude.json with nothing but its MCP
// servers once accounts are split: tools outside a profile keep reaching
// Ithildin's MCP, while the old login state, settings and Ithildin's proxy
// entry are gone.
func (d *Daemon) keepGlobalClaudeMCP(on bool) error {
	a := d.agentEnv().ClaudeGlobalMCP()
	var err error
	if on {
		err = d.applyIntegration(a, false)
	} else {
		err = d.removeIntegration(a)
	}
	if err := errors.Join(err, d.agentEnv().TrimGlobalClaude()); err != nil {
		return fmt.Errorf("global Claude MCP config: %w", err)
	}
	return nil
}

func (d *Daemon) claudeProfileIntegration(name string) agents.Agent {
	return d.agentEnv().ClaudeProfile(name, vault.ClaudeProfileDir(d.Dir, name))
}

func (d *Daemon) configureClaudeProfileIntegration(name string) error {
	d.claudeIntegrationMu.Lock()
	defer d.claudeIntegrationMu.Unlock()
	a := d.claudeProfileIntegration(name)
	if d.Store.Snapshot().Settings.Integrations["claude"] {
		return d.applyIntegration(a, false)
	}
	return d.removeIntegration(a)
}

func (d *Daemon) revokeClaudeProfileIntegrations() {
	d.claudeIntegrationMu.Lock()
	defer d.claudeIntegrationMu.Unlock()
	// Remove the entries too: a profile left pointing at the proxy with a
	// revoked token gets 401 on every model request.
	for name := range d.Store.Snapshot().ClaudeProfiles {
		_ = d.removeIntegration(d.claudeProfileIntegration(name))
	}
}

// applyIntegration makes the agent's config match "on", repairing only
// what is missing or invalid unless force is set.
func (d *Daemon) applyIntegration(a agents.Agent, force bool) error {
	if !a.Installed() {
		return fmt.Errorf("%s is not installed", a.Title())
	}
	st := a.Status()
	if force || !st.MCP || !d.validIntegrationToken(a.Name(), st.MCPToken) {
		tok, err := d.issue(a.Name(), d.integrationScopes(a.Name()), d.integrationProjects(a.Name()), d.integrationChatSources(a.Name()))
		if err != nil {
			return err
		}
		if err := a.EnableMCP(d.mcpURL(), tok); err != nil {
			return err
		}
	}
	if st.CanMask && (force || !st.Masking || !d.validIntegrationToken(a.Name()+"-proxy", st.MaskingToken)) {
		tok, err := d.issue(a.Name()+"-proxy", []string{"proxy"}, nil, nil)
		if err != nil {
			return err
		}
		if err := a.EnableMasking(d.proxyBase() + tok); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) removeIntegration(a agents.Agent) error {
	d.rememberIntegrationScopes(a.Name())
	err1 := a.DisableMCP()
	err2 := a.DisableMasking()
	_ = d.Hub.RevokeAgent(a.Name(), "")
	_ = d.Hub.RevokeAgent(a.Name()+"-proxy", "")
	if err1 != nil {
		return err1
	}
	return err2
}

// keepIntegrations repairs enabled agents every minute: a config edited
// by the agent, a revoked token, an agent installed later.
func (d *Daemon) keepIntegrations(ctx context.Context) {
	t := time.NewTimer(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for name, on := range d.Store.Snapshot().Settings.Integrations {
			if !on {
				continue
			}
			if profile, ok := d.activeClaudeProfile(); ok && name == "claude" {
				err := errors.Join(d.configureClaudeProfileIntegration(profile), d.keepGlobalClaudeMCP(true))
				if err != nil {
					d.Audit.Add(hub.Event{Kind: "system", Server: name, Tool: "agent.repair", Outcome: "error", Error: err.Error()})
				}
				continue
			}
			a, err := d.agentEnv().Get(name)
			if err != nil || !a.Installed() {
				continue
			}
			if err := d.applyIntegration(a, false); err != nil {
				d.Audit.Add(hub.Event{Kind: "system", Server: name, Tool: "agent.repair", Outcome: "error", Error: err.Error()})
			}
		}
		// New Claude accounts get the shared instructions here too.
		d.repairInstructions()
		t.Reset(time.Minute)
	}
}

// onShutdown honours the "direct" fallback: masking is switched off while
// Ithildin is down, so agents keep working without it.
func (d *Daemon) onShutdown() {
	st := d.Store.Snapshot().Settings
	if st.Fallback != "direct" {
		return
	}
	for name, on := range st.Integrations {
		if !on {
			continue
		}
		if p, ok := d.activeClaudeIntegration(); ok && name == "claude" {
			_ = p.DisableMasking()
			continue
		}
		if a, err := d.agentEnv().Get(name); err == nil {
			_ = a.DisableMasking()
		}
	}
}

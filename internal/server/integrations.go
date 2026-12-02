package server

import (
	"context"
	"fmt"
	"os"
	"sort"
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
		st := a.Status()
		st.MCP = st.MCP && d.validToken(st.MCPToken)
		st.Masking = st.Masking && d.validToken(st.MaskingToken)
		out = append(out, Integration{Status: st, Enabled: enabled[a.Name()]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Installed && !out[j].Installed })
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
	if on {
		err = d.applyIntegration(a, true)
	} else {
		err = d.removeIntegration(a)
	}
	d.Audit.Add(hub.Event{Kind: "system", Server: name, Tool: map[bool]string{true: "agent.on", false: "agent.off"}[on], Outcome: outcome(err), Error: errString(err)})
	st := a.Status()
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
func (d *Daemon) proxyBase() string {
	return "http://" + d.Store.Snapshot().Settings.Listen + "/anthropic/"
}

// issue revokes an agent token by name and creates a new one.
func (d *Daemon) issue(name string, scopes []string) (string, error) {
	_ = d.Store.RevokeAgent(name)
	_, tok, err := d.Store.AddAgent(name, scopes, 0)
	return tok, err
}

// applyIntegration makes the agent's config match "on", repairing only
// what is missing or invalid unless force is set.
func (d *Daemon) applyIntegration(a agents.Agent, force bool) error {
	if !a.Installed() {
		return fmt.Errorf("%s is not installed", a.Title())
	}
	st := a.Status()
	if force || !st.MCP || !d.validToken(st.MCPToken) {
		tok, err := d.issue(a.Name(), []string{"*"})
		if err != nil {
			return err
		}
		if err := a.EnableMCP(d.mcpURL(), tok); err != nil {
			return err
		}
	}
	if st.CanMask && (force || !st.Masking || !d.validToken(st.MaskingToken)) {
		tok, err := d.issue(a.Name()+"-proxy", []string{"proxy"})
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
	err1 := a.DisableMCP()
	err2 := a.DisableMasking()
	_ = d.Store.RevokeAgent(a.Name())
	_ = d.Store.RevokeAgent(a.Name() + "-proxy")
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
			a, err := d.agentEnv().Get(name)
			if err != nil || !a.Installed() {
				continue
			}
			if err := d.applyIntegration(a, false); err != nil {
				d.Audit.Add(hub.Event{Kind: "system", Server: name, Tool: "agent.repair", Outcome: "error", Error: err.Error()})
			}
		}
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
		if a, err := d.agentEnv().Get(name); err == nil {
			_ = a.DisableMasking()
		}
	}
}

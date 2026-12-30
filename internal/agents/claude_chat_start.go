package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// Chat starts the native chat of s in its folder, through the Claude profile
// and its Tunlock route as a session starts. thread is the Claude session id
// it writes: a new one, or with resume one to continue. The process is not
// tied to ctx; Close ends it. docs/OFFICE.md → Native chat.
//
// A protected chat runs only through the profile's confirmed Tunlock route,
// and its anchor (ithil session-hold under tunlock run --hold) holds it from
// before Claude starts: once Claude's process is gone the anchor ends the
// tool commands it left (Protected sessions). The chat is killed at once if
// its anchor ends first, as Tunlock ending held runs does.
func (c *ClaudeEngine) Chat(ctx context.Context, s vault.Session, thread string, resume bool, h ChatHandler) (*ClaudeChat, error) {
	if err := claudeTrusts(c.claudeJSON(s), s.Dir); err != nil {
		return nil, err
	}
	if err := c.pluginHooksOK(ctx, s); err != nil {
		return nil, err
	}
	mcpFile, err := c.writeSessionFile(s.ID+".mcp.json", map[string]any{"mcpServers": map[string]any{"ithildin": map[string]any{
		"type": "http", "url": c.MCPURL(), "headers": map[string]string{"Authorization": "Bearer " + s.Token}}}})
	if err != nil {
		return nil, err
	}
	bound, done, err := c.command(ctx, s, ClaudeChatArgs(s, mcpFile, "", thread, resume)...)
	if err != nil {
		return nil, err
	}
	defer done() // tunlock run has read its staged configuration once Claude answers
	if s.Protected {
		p, _ := c.Profile(s.Profile) // command checked that it exists and has a route
		if err := c.hold(ctx, s, p); err != nil {
			return nil, err
		}
	}
	// The same command, not bound to ctx: the chat outlives the request.
	cmd := exec.Command(bound.Path, bound.Args[1:]...)
	cmd.Env, cmd.Dir = bound.Env, bound.Dir
	chat, err := StartChat(ctx, cmd, ChatWant{Mode: s.Mode, MCP: []string{"ithildin"}}, h)
	if err != nil {
		if s.Protected {
			c.release(s)
		}
		return nil, err
	}
	if w, ok := c.watches.Load(s.ID); ok && s.Protected {
		go func() {
			select {
			case <-w.(chan struct{}): // the anchor's exit is handled: nothing holds the chat
				select {
				case <-chat.Done(): // it ended first, and its anchor after it
					return
				default:
				}
				chat.Kill(errors.New("Tunlock no longer holds the chat, so it was ended; continue it explicitly"))
			case <-chat.Done():
			}
		}()
	}
	return chat, nil
}

// ForgetChat removes the chat's file with its token once its process ended.
func (c *ClaudeEngine) ForgetChat(s vault.Session) error {
	path := filepath.Join(c.Dir, "sessions", s.ID+".mcp.json")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// claudeJSON is the Claude state file of the session's profile, where
// Claude keeps which folders the user trusts.
func (c *ClaudeEngine) claudeJSON(s vault.Session) string {
	if s.Profile != "" {
		return filepath.Join(vault.ClaudeProfileDir(c.Dir, s.Profile), ".claude.json")
	}
	return filepath.Join(c.Env.Home, ".claude.json")
}

// claudeTrusts refuses a folder Claude would ask about: print mode skips the
// trust dialog. A folder inside a trusted one is trusted (seen on 2.1.352).
// Ithildin never trusts a folder itself.
func claudeTrusts(claudeJSON, dir string) error {
	b, err := os.ReadFile(claudeJSON)
	if err != nil {
		return fmt.Errorf("cannot read which folders Claude Code trusts: %w", err)
	}
	var st struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("cannot read which folders Claude Code trusts: %w", err)
	}
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if st.Projects[d].Trusted {
			return nil
		}
		if d == filepath.Dir(d) {
			return fmt.Errorf("Claude Code does not trust folder %s; open Claude Code there once and trust it", dir)
		}
	}
}

// pluginHooksOK refuses while an enabled plugin has a PermissionRequest
// hook: get_settings does not show a plugin's hooks, claude plugin details
// does, whatever form the plugin declares them in (seen on 2.1.352).
func (c *ClaudeEngine) pluginHooksOK(ctx context.Context, s vault.Session) error {
	out, err := c.claude(ctx, s, "plugin", "list", "--json")
	if err != nil {
		return fmt.Errorf("cannot list Claude Code plugins: %w", err)
	}
	var list []struct {
		ID             string `json:"id"`
		Enabled        bool   `json:"enabled"`
		ProjectEnabled bool   `json:"projectEnabled"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return fmt.Errorf("cannot read Claude Code plugins: %w", err)
	}
	for _, p := range list {
		if !p.Enabled && !p.ProjectEnabled {
			continue
		}
		out, err := c.claude(ctx, s, "plugin", "details", p.ID)
		if err != nil {
			return fmt.Errorf("cannot read plugin %s: %w", p.ID, err)
		}
		events, err := pluginHookEvents(out)
		if err != nil {
			return fmt.Errorf("plugin %s: %w", p.ID, err)
		}
		for _, e := range events {
			if e == "PermissionRequest" {
				return fmt.Errorf("plugin %s has a PermissionRequest hook, which would answer permission prompts besides Ithildin; disable it to use the chat", p.ID)
			}
		}
	}
	return nil
}

// pluginHookEvents reads "Hooks (2)  PermissionRequest, Stop  (…)" from
// claude plugin details. No such line is an error: the check fails closed.
func pluginHookEvents(details string) ([]string, error) {
	for _, l := range strings.Split(details, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), "Hooks (")
		if !ok {
			continue
		}
		n, list, ok := strings.Cut(rest, ")")
		count, err := strconv.Atoi(n)
		if !ok || err != nil {
			break
		}
		list, _, _ = strings.Cut(list, "(")
		var events []string
		for _, e := range strings.Split(list, ",") {
			if e = strings.TrimSpace(e); e != "" {
				events = append(events, e)
			}
		}
		if len(events) != count {
			break
		}
		return events, nil
	}
	return nil, errors.New("cannot read its hooks from claude plugin details")
}

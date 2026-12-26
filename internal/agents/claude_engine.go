package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// ClaudeCredentialVars would override the CLI login when inherited from the
// parent process, so every Claude launch unsets them.
var ClaudeCredentialVars = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN_FILE",
	"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX",
	"CLAUDE_CODE_USE_FOUNDRY",
}

// ClaudeEngine runs Claude Code background sessions (claude --bg) for the
// sessions server. A background session is claimed from a spare process of
// Claude's daemon, so the token cannot travel in the environment: it goes in
// a per-session --mcp-config file that the session rereads on every resume.
// docs/OFFICE.md → How a session gets its token.
type ClaudeEngine struct {
	Env    Env
	Dir    string // Ithildin's home: profiles, and sessions/<id>.mcp.json
	MCPURL func() string
	// Active names the Claude profile new sessions run under; "" while
	// accounts are not split (~/.claude).
	Active  func() string
	Profile func(name string) (vault.ClaudeProfile, bool)
}

var (
	backgroundedRe = regexp.MustCompile(`backgrounded · ([0-9a-f]{8})`)
	copyRe         = regexp.MustCompile(`started a copy as ([0-9a-f]{8})`)
)

func (c *ClaudeEngine) Start(ctx context.Context, s *vault.Session, prompt string) error {
	if c.Active != nil {
		s.Profile = c.Active()
	}
	file, err := c.writeMCP(*s)
	if err != nil {
		return err
	}
	out, runErr := c.launch(ctx, *s, claudeStartArgs(*s, file, prompt)...)
	if id, _ := parseBackgrounded(out); id != "" {
		s.EngineID = id
		return nil
	}
	if runErr == nil || ctx.Err() != nil {
		// The session reads its config after claude returns: keep the file.
		return fmt.Errorf("%w: claude printed no session id: %s", vault.ErrUnknownOutcome, lastLine(out))
	}
	_ = os.Remove(file)
	return fmt.Errorf("claude did not start the session: %s", orErr(lastLine(out), runErr))
}

// Resume wakes the background session without flags, so it keeps its saved
// options, the --mcp-config path included. Any flag would start a copy that
// runs without the session's token.
func (c *ClaudeEngine) Resume(ctx context.Context, s vault.Session, prompt string) error {
	if _, err := c.writeMCP(s); err != nil {
		return err
	}
	e, err := c.agent(ctx, s)
	if err != nil {
		return err
	}
	if e.SessionID == "" {
		return fmt.Errorf("Claude Code no longer lists session %s", s.EngineID)
	}
	args := []string{"--bg", "--resume", e.SessionID}
	if prompt != "" {
		args = append(args, "--", prompt)
	}
	out, runErr := c.launch(ctx, s, args...)
	id, copied := parseBackgrounded(out)
	switch {
	case copied != "":
		_, _ = c.claude(ctx, s, "stop", copied)
		return fmt.Errorf("Claude Code started a copy instead of resuming session %s; the copy was stopped", s.EngineID)
	case id == s.EngineID:
		return nil
	case runErr == nil || ctx.Err() != nil:
		return fmt.Errorf("%w: claude did not confirm the resume: %s", vault.ErrUnknownOutcome, lastLine(out))
	}
	return fmt.Errorf("claude did not resume the session: %s", orErr(lastLine(out), runErr))
}

func (c *ClaudeEngine) Stop(ctx context.Context, s vault.Session) error {
	if out, err := c.claude(ctx, s, "stop", s.EngineID); err != nil {
		return fmt.Errorf("claude stop: %s", orErr(lastLine(out), err))
	}
	return nil
}

func (c *ClaudeEngine) Running(ctx context.Context, s vault.Session) (bool, error) {
	e, err := c.agent(ctx, s)
	return e.PID > 0, err
}

// claudeAgent is one entry of `claude agents --json --all`. SessionID is the
// current transcript: it changes on /clear while ID stays.
type claudeAgent struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	PID       int    `json:"pid"`
}

func (c *ClaudeEngine) agent(ctx context.Context, s vault.Session) (claudeAgent, error) {
	out, err := c.claude(ctx, s, "agents", "--json", "--all")
	if err != nil {
		return claudeAgent{}, fmt.Errorf("claude agents: %s", orErr(lastLine(out), err))
	}
	return findClaudeAgent(out, s.EngineID)
}

func findClaudeAgent(out, id string) (claudeAgent, error) {
	// Claude may print notices before the JSON array.
	if i := strings.IndexByte(out, '['); i >= 0 {
		out = out[i:]
	}
	var list []claudeAgent
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return claudeAgent{}, fmt.Errorf("claude agents: %w", err)
	}
	for _, e := range list {
		if e.ID == id {
			return e, nil
		}
	}
	return claudeAgent{}, nil
}

// ClaudeSessionName is the name a session Ithildin starts carries in
// Claude's registry; it stays across /clear, so the daemon finds the
// session's agent by it.
func ClaudeSessionName(id string) string { return "ithildin-" + id }

func claudeStartArgs(s vault.Session, mcpConfig, prompt string) []string {
	// Folder settings, skills and .mcp.json are writable by agents and could
	// answer permission prompts or reach MCP past the session's token: load
	// user settings and the token's MCP only. Resume keeps both flags.
	args := []string{"--bg", "--mcp-config", mcpConfig, "--strict-mcp-config", "--setting-sources", "user",
		"-n", ClaudeSessionName(s.ID), "--permission-mode", s.Mode}
	if s.Mode != "bypassPermissions" {
		// The rules decided a level below 4: user settings must not raise it.
		args = append(args, "--settings", `{"permissions":{"disableBypassPermissionsMode":"disable"}}`)
	}
	if s.Restricted {
		args = append(args, "--restricted")
	}
	for _, f := range [][2]string{{"--model", s.Model}, {"--effort", s.Effort}, {"--append-system-prompt", s.Instructions}} {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	for _, d := range s.AddDirs {
		args = append(args, "--add-dir", d)
	}
	// --mcp-config and --add-dir take several values: "--" ends them.
	return append(args, "--", prompt)
}

func parseBackgrounded(out string) (id, copied string) {
	if m := backgroundedRe.FindStringSubmatch(out); m != nil {
		id = m[1]
	}
	if m := copyRe.FindStringSubmatch(out); m != nil {
		copied = m[1]
	}
	return id, copied
}

// writeMCP keeps the session's token in a file only the user can read, at a
// path that stays the same, since a resumed session rereads the saved path.
func (c *ClaudeEngine) writeMCP(s vault.Session) (string, error) {
	dir := filepath.Join(c.Dir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cfg := map[string]any{"mcpServers": map[string]any{"ithildin": map[string]any{
		"type": "http", "url": c.MCPURL(), "headers": map[string]string{"Authorization": "Bearer " + s.Token}}}}
	b, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, s.ID+".mcp.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

// launch starts claude for a session: under the profile's Tunlock route
// when it has one, directly otherwise unless the session is protected.
// tunlock run refuses when protection is off, so nothing starts directly.
func (c *ClaudeEngine) launch(ctx context.Context, s vault.Session, args ...string) (string, error) {
	cmd, done, err := c.command(ctx, s, args...)
	if err != nil {
		return "", err
	}
	defer done()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// command is claude with args for the session, run in its folder: through
// the Tunlock route of its profile, directly for a profile without one, and
// never directly for a protected session. done removes the configuration
// staged for the route.
func (c *ClaudeEngine) command(ctx context.Context, s vault.Session, args ...string) (*exec.Cmd, func(), error) {
	var p vault.ClaudeProfile
	if s.Profile != "" {
		var ok bool
		if p, ok = c.Profile(s.Profile); !ok {
			return nil, nil, fmt.Errorf("Claude profile %q no longer exists", s.Profile)
		}
	}
	direct := s.Profile == "" || p.Direct()
	if direct && s.Protected {
		return nil, nil, errors.New("the session runs only through a confirmed Tunlock route, and its Claude profile has none")
	}
	envArgs, err := c.envArgs(s.Profile, args)
	if err != nil {
		return nil, nil, err
	}
	cmd, done := exec.CommandContext(ctx, "/usr/bin/env", envArgs...), func() {}
	if !direct {
		staged, err := c.route(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		cmd = exec.CommandContext(ctx, tunlock.InstalledCLI, append([]string{"run", "--", "/usr/bin/env"}, envArgs...)...)
		cmd.Env = append(tunlock.InstalledEnv(), "TUNLOCK_CONF="+staged)
		done = func() { os.Remove(staged) }
	}
	cmd.Dir = s.Dir
	return cmd, done, nil
}

// route stages the installed Tunlock configuration after checking that it
// is the profile's, so tunlock run checks the exact bytes that matched.
func (c *ClaudeEngine) route(ctx context.Context, p vault.ClaudeProfile) (string, error) {
	want, err := tunlock.ProfileConfig(ctx, p.TunlockConfig, p.TunlockConfigText)
	if err != nil {
		return "", fmt.Errorf("Tunlock configuration of Claude profile %q: %w", p.Name, err)
	}
	config, err := tunlock.ReadConfig(tunlock.InstalledConfig)
	if err != nil {
		return "", err
	}
	staged, err := tunlock.StageConfig(config)
	if err != nil {
		return "", err
	}
	got, err := tunlock.ConfigValues(ctx, tunlock.InstalledCLI, staged)
	if err == nil && !got.SameProfile(want) {
		err = fmt.Errorf("Tunlock runs another configuration than Claude profile %q; switch the profile in Ithildin first", p.Name)
	}
	if err != nil {
		os.Remove(staged)
		return "", err
	}
	return staged, nil
}

// claude runs a local claude command (agents, stop): no model traffic, so
// no Tunlock route.
func (c *ClaudeEngine) claude(ctx context.Context, s vault.Session, args ...string) (string, error) {
	envArgs, err := c.envArgs(s.Profile, args)
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/env", envArgs...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = errors.New(lastLine(string(exit.Stderr)))
	}
	return string(out), err
}

// envArgs are /usr/bin/env arguments that run claude for the profile.
func (c *ClaudeEngine) envArgs(profile string, args []string) ([]string, error) {
	bin := c.Env.look("claude")
	if bin == "" {
		return nil, errors.New("Claude Code is not installed")
	}
	var env []string
	for _, v := range append(ClaudeCredentialVars, "TUNLOCK_CONF", "CLAUDE_CONFIG_DIR") {
		env = append(env, "-u", v)
	}
	env = append(env, "BROWSER=/usr/bin/false", "PATH="+c.Env.searchPath(), "HOME="+c.Env.Home)
	if profile != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+vault.ClaudeProfileDir(c.Dir, profile))
	}
	return append(append(env, bin), args...), nil
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	l := strings.TrimSpace(lines[len(lines)-1])
	if len(l) > 300 {
		l = l[:300]
	}
	return l
}

func orErr(msg string, err error) string {
	if msg != "" {
		return msg
	}
	return err.Error()
}

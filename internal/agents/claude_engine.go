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
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hunbow-n/ithildin/internal/chats"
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
	// HookURL is where the session's PermissionRequest hook asks the daemon.
	HookURL func() string
	// Active names the Claude profile new sessions run under; "" while
	// accounts are not split (~/.claude).
	Active  func() string
	Profile func(name string) (vault.ClaudeProfile, bool)
	// Tunlock and TunlockConfig are the Tunlock CLI and its installed
	// configuration; "" means the standard paths. Self is the ithil binary
	// that anchors protected sessions; "" means this executable.
	Tunlock, TunlockConfig, Self string
	// watches maps a session ID to a channel closed once the exit of its
	// latest anchor is handled.
	watches sync.Map
}

var (
	backgroundedRe = regexp.MustCompile(`backgrounded · ([0-9a-f]{8})`)
	copyRe         = regexp.MustCompile(`started a copy as ([0-9a-f]{8})`)
)

func (c *ClaudeEngine) Start(ctx context.Context, s *vault.Session, prompt string) error {
	if c.Active != nil {
		s.Profile = c.Active()
	}
	if err := c.checkVersion(ctx, *s); err != nil {
		return err
	}
	mcpFile, settings, err := c.writeConfig(*s)
	if err != nil {
		return err
	}
	out, runErr := c.launch(ctx, *s, claudeStartArgs(*s, mcpFile, settings, prompt)...)
	if id, _ := parseBackgrounded(out); id != "" {
		s.EngineID = id
		return nil
	}
	if runErr == nil || ctx.Err() != nil {
		// The session reads its config after claude returns: keep the files.
		return fmt.Errorf("%w: claude printed no session id: %s", vault.ErrUnknownOutcome, lastLine(out))
	}
	_ = os.Remove(mcpFile)
	_ = os.Remove(settings)
	c.release(*s)
	return fmt.Errorf("claude did not start the session: %s", orErr(lastLine(out), runErr))
}

// Resume wakes the background session without flags, so it keeps its saved
// options, the --mcp-config and --settings paths included (verified on
// 2.1.352: it rereads both files). Any flag would start a copy that runs
// without the session's token.
func (c *ClaudeEngine) Resume(ctx context.Context, s vault.Session, prompt string) error {
	if err := c.checkVersion(ctx, s); err != nil {
		return err
	}
	if _, _, err := c.writeConfig(s); err != nil {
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

// Waiting checks that the session's live process runs transcript run, which
// a permission hook names (the session's token alone could name another
// session's), and reports whether Claude waits for an answer there.
func (c *ClaudeEngine) Waiting(ctx context.Context, s vault.Session, run string) (bool, error) {
	e, err := c.agent(ctx, s)
	if err != nil {
		return false, err
	}
	if e.PID == 0 || e.SessionID != run {
		return false, fmt.Errorf("Claude Code does not run transcript %s in session %s", run, s.EngineID)
	}
	status, _, err := chats.ClaudeState(c.configDir(s), e.PID)
	return status == "waiting", err
}

// configDir is the Claude config folder the session runs under.
func (c *ClaudeEngine) configDir(s vault.Session) string {
	if s.Profile != "" {
		return vault.ClaudeProfileDir(c.Dir, s.Profile)
	}
	return filepath.Join(c.Env.Home, ".claude")
}

// CheckRoute repeats the route check of a start and starts nothing. For a
// protected session it also checks that Tunlock still holds the session
// under the configuration it was launched with.
func (c *ClaudeEngine) CheckRoute(ctx context.Context, s vault.Session) error {
	_, done, err := c.command(ctx, s)
	if err != nil {
		return err
	}
	done()
	if s.Protected {
		return c.checkHold(s)
	}
	return nil
}

// Locate finds a session whose start outcome is unknown by the name it was
// started with. A daemon that stopped mid-start did not record the profile,
// so the active one is tried too. Two entries with the name are left
// unresolved: Ithildin does not guess which one carries the token.
func (c *ClaudeEngine) Locate(ctx context.Context, s *vault.Session) error {
	profiles := []string{s.Profile}
	if s.Profile == "" && c.Active != nil && c.Active() != "" {
		profiles = append(profiles, c.Active())
	}
	for _, p := range profiles {
		try := *s
		try.Profile = p
		out, err := c.claude(ctx, try, "agents", "--json", "--all")
		if err != nil {
			return fmt.Errorf("claude agents: %s", orErr(lastLine(out), err))
		}
		list, err := parseClaudeAgents(out)
		if err != nil {
			return err
		}
		var found []claudeAgent
		for _, e := range list {
			if e.Name == ClaudeSessionName(s.ID) {
				found = append(found, e)
			}
		}
		if len(found) == 1 {
			s.EngineID, s.Profile = found[0].ID, p
			return nil
		}
	}
	return nil
}

// claudeAgent is one entry of `claude agents --json --all`. SessionID is the
// current transcript: it changes on /clear while ID stays.
type claudeAgent struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	PID       int    `json:"pid"`
	Name      string `json:"name"`
}

func (c *ClaudeEngine) agent(ctx context.Context, s vault.Session) (claudeAgent, error) {
	out, err := c.claude(ctx, s, "agents", "--json", "--all")
	if err != nil {
		return claudeAgent{}, fmt.Errorf("claude agents: %s", orErr(lastLine(out), err))
	}
	return findClaudeAgent(out, s.EngineID)
}

func findClaudeAgent(out, id string) (claudeAgent, error) {
	list, err := parseClaudeAgents(out)
	if err != nil {
		return claudeAgent{}, err
	}
	for _, e := range list {
		if e.ID == id {
			return e, nil
		}
	}
	return claudeAgent{}, nil
}

func parseClaudeAgents(out string) ([]claudeAgent, error) {
	// Claude may print notices before the JSON array.
	if i := strings.IndexByte(out, '['); i >= 0 {
		out = out[i:]
	}
	var list []claudeAgent
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("claude agents: %w", err)
	}
	return list, nil
}

// ClaudeSessionName is the name a session Ithildin starts carries in
// Claude's registry; it stays across /clear, so the daemon finds the
// session's agent by it.
func ClaudeSessionName(id string) string { return "ithildin-" + id }

func claudeStartArgs(s vault.Session, mcpConfig, settings, prompt string) []string {
	// Folder settings, skills and .mcp.json are writable by agents and could
	// answer permission prompts or reach MCP past the session's token: load
	// user settings and the token's MCP only. Resume keeps both flags.
	args := []string{"--bg", "--mcp-config", mcpConfig, "--strict-mcp-config", "--setting-sources", "user",
		"--settings", settings, "-n", ClaudeSessionName(s.ID), "--permission-mode", s.Mode}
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

// writeConfig keeps the session's token in files only the user can read,
// at paths that stay the same, since a resumed session rereads the saved
// paths: the MCP config, and the settings whose PermissionRequest hook asks
// the daemon. docs/OFFICE.md → Engine permission prompts.
func (c *ClaudeEngine) writeConfig(s vault.Session) (mcpFile, settings string, err error) {
	auth := map[string]string{"Authorization": "Bearer " + s.Token}
	mcpFile, err = c.writeSessionFile(s.ID+".mcp.json", map[string]any{"mcpServers": map[string]any{"ithildin": map[string]any{
		"type": "http", "url": c.MCPURL(), "headers": auth}}})
	if err != nil {
		return "", "", err
	}
	set := map[string]any{"hooks": map[string]any{"PermissionRequest": []any{map[string]any{"matcher": "*", "hooks": []any{map[string]any{
		"type": "http", "url": c.HookURL(), "headers": auth,
		// Longer than the 5-minute approval timeout, so the queue decides.
		// A hook that fails or times out denies the call (claudeMinVersion).
		"timeout": 330, "onFailure": "block"}}}}}}
	if s.Mode != "bypassPermissions" {
		// The rules decided a level below 4: user settings must not raise it.
		set["permissions"] = map[string]any{"disableBypassPermissionsMode": "disable"}
	}
	settings, err = c.writeSessionFile(s.ID+".settings.json", set)
	return mcpFile, settings, err
}

// claudeMinVersion is the oldest Claude Code whose hooks take onFailure:
// "block"; an older one may run or hang a call whose permission hook fails.
const claudeMinVersion = "2.1.295"

var claudeVersionRe = regexp.MustCompile(`(?m)^(\d+\.\d+\.\d+) \(Claude Code\)\r?$`)

// checkVersion refuses, before anything starts, a Claude Code older than
// claudeMinVersion or one whose version cannot be read.
func (c *ClaudeEngine) checkVersion(ctx context.Context, s vault.Session) error {
	out, err := c.claude(ctx, s, "--version")
	if err != nil {
		return fmt.Errorf("cannot read the Claude Code version (%v); sessions need Claude Code %s or later", err, claudeMinVersion)
	}
	return claudeVersionOK(out)
}

func claudeVersionOK(out string) error {
	m := claudeVersionRe.FindStringSubmatch(out)
	var got []int
	if m != nil {
		got = versionParts(m[1])
	}
	if got == nil {
		return fmt.Errorf("cannot read the Claude Code version from %q; sessions need Claude Code %s or later", lastLine(out), claudeMinVersion)
	}
	if slices.Compare(got, versionParts(claudeMinVersion)) < 0 {
		return fmt.Errorf("Claude Code %s is older than %s, which sessions need for their permission hook; update Claude Code", m[1], claudeMinVersion)
	}
	return nil
}

// versionParts are the numbers of a version like 2.1.352, nil if one
// does not fit an int.
func versionParts(v string) []int {
	var parts []int
	for _, f := range strings.Split(v, ".") {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil
		}
		parts = append(parts, n)
	}
	return parts
}

// Forget removes the files writeConfig keeps for the session.
func (c *ClaudeEngine) Forget(s vault.Session) error {
	var errs []error
	for _, name := range []string{s.ID + ".mcp.json", s.ID + ".settings.json", s.ID + ".hold"} {
		path := filepath.Join(c.Dir, "sessions", name)
		for _, p := range []string{path, path + ".tmp"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (c *ClaudeEngine) writeSessionFile(name string, v any) (string, error) {
	dir := filepath.Join(c.Dir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

// launch starts claude for a session: under the profile's Tunlock route
// when it has one, directly otherwise unless the session is protected.
// tunlock run refuses when protection is off, so nothing starts directly.
// A protected session is held by Tunlock before claude runs.
func (c *ClaudeEngine) launch(ctx context.Context, s vault.Session, args ...string) (string, error) {
	cmd, done, err := c.command(ctx, s, args...)
	if err != nil {
		return "", err
	}
	defer done()
	if s.Protected {
		p, _ := c.Profile(s.Profile) // command checked that it exists and has a route
		if err := c.hold(ctx, s, p); err != nil {
			return "", err
		}
	}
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
		staged, _, err := c.route(ctx, p)
		if err != nil {
			return nil, nil, err
		}
		cmd = exec.CommandContext(ctx, c.tunlockCLI(), append([]string{"run", "--", "/usr/bin/env"}, envArgs...)...)
		cmd.Env = append(tunlock.InstalledEnv(), "TUNLOCK_CONF="+staged)
		done = func() { os.Remove(staged) }
	}
	cmd.Dir = s.Dir
	return cmd, done, nil
}

// route stages the installed Tunlock configuration after checking that it
// is the profile's, so tunlock run checks the exact bytes that matched. pin
// is their hash, the one Tunlock reports while it runs them.
func (c *ClaudeEngine) route(ctx context.Context, p vault.ClaudeProfile) (staged, pin string, err error) {
	want, err := tunlock.ProfileConfig(ctx, c.tunlockCLI(), p.TunlockConfig, p.TunlockConfigText)
	if err != nil {
		return "", "", fmt.Errorf("Tunlock configuration of Claude profile %q: %w", p.Name, err)
	}
	staged, pin, got, err := tunlock.StageInstalled(ctx, c.tunlockCLI(), c.tunlockConfig())
	if err != nil {
		return "", "", err
	}
	if !got.SameProfile(want) {
		os.Remove(staged)
		return "", "", fmt.Errorf("Tunlock runs another configuration than Claude profile %q; switch the profile in Ithildin first", p.Name)
	}
	return staged, pin, nil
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

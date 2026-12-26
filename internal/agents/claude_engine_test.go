package agents

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestClaudeStartArgs(t *testing.T) {
	s := vault.Session{ID: "s1", Mode: "plan", Restricted: true, Model: "haiku", AddDirs: []string{"/a", "/b"}}
	args := claudeStartArgs(s, "/cfg.json", "--do the task")
	if n := len(args); args[n-2] != "--" || args[n-1] != "--do the task" {
		t.Fatalf("the prompt must follow --: %q", args)
	}
	if i := slices.Index(args, "--setting-sources"); i < 0 || args[i+1] != "user" || !slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("the folder's settings and MCP servers must not load: %q", args)
	}
	for _, want := range []string{"--restricted", "disableBypassPermissionsMode", "/b"} {
		if !slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, want) }) {
			t.Fatalf("missing %s in %q", want, args)
		}
	}
	s.Mode = "bypassPermissions"
	if slices.ContainsFunc(claudeStartArgs(s, "/cfg.json", "p"), func(a string) bool { return strings.Contains(a, "disableBypass") }) {
		t.Fatal("level 4 must not disable the mode it runs in")
	}
}

func TestParseBackgrounded(t *testing.T) {
	// Output of claude 2.1.352.
	id, copied := parseBackgrounded("Starting background service…\nbackgrounded · 330a3fc1 · spike-A\n  claude agents             list sessions\n")
	if id != "330a3fc1" || copied != "" {
		t.Fatalf("start: %q %q", id, copied)
	}
	id, copied = parseBackgrounded("note: session 330a3fc1 is already running in the background, so this started a copy as 979331b7. `claude attach 330a3fc1` opens the original.\nbackgrounded · 979331b7 (idle — send a prompt to start)\n")
	if id != "979331b7" || copied != "979331b7" {
		t.Fatalf("copy: %q %q", id, copied)
	}
}

func TestFindClaudeAgent(t *testing.T) {
	out := `notice
[{"id":"24908e29","sessionId":"6e31b900-647f-4fcf-94fb-38bafb3a4576","pid":94644,"state":"working"},
 {"id":"51890caa","sessionId":"51890caa-7f28","pid":null,"state":"done"}]`
	if e, err := findClaudeAgent(out, "24908e29"); err != nil || e.PID != 94644 || !strings.HasPrefix(e.SessionID, "6e31b900") {
		t.Fatalf("live session after /clear: %+v %v", e, err)
	}
	if e, _ := findClaudeAgent(out, "51890caa"); e.PID != 0 {
		t.Fatal("a session without a pid is not running")
	}
	if e, _ := findClaudeAgent(out, "deadbeef"); e.ID != "" {
		t.Fatal("an unknown id must not match")
	}
}

// fakeClaude installs a claude script in a fake home: it logs its
// arguments, working folder and profile, and answers like claude 2.1.352.
func fakeClaude(t *testing.T, script string) (*ClaudeEngine, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(home, "calls")
	body := "#!/bin/sh\necho \"$PWD|$CLAUDE_CONFIG_DIR|$ANTHROPIC_API_KEY|$*\" >> " + log + "\n" + script
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &ClaudeEngine{Env: Env{Home: home}, Dir: filepath.Join(home, "ithildin"), MCPURL: func() string { return "http://127.0.0.1:1/mcp" },
		Active: func() string { return "" }, Profile: func(string) (vault.ClaudeProfile, bool) { return vault.ClaudeProfile{}, false }}
	return c, log
}

func TestClaudeEngineStartResumeStop(t *testing.T) {
	c, log := fakeClaude(t, `case "$1" in
--bg) case "$2" in --resume) echo "note: woke session ab12cd34"; echo "backgrounded · ab12cd34 · x";; *) echo "backgrounded · ab12cd34 · x";; esac;;
agents) echo '[{"id":"ab12cd34","sessionId":"ab12cd34-0000","pid":42}]';;
stop) echo "stopped $2";;
esac`)
	t.Setenv("ANTHROPIC_API_KEY", "leaked")
	work := t.TempDir()
	s := vault.Session{ID: "s1", Token: "ith_secret", Mode: "plan", Dir: work}
	if err := c.Start(context.Background(), &s, "task"); err != nil || s.EngineID != "ab12cd34" {
		t.Fatalf("start = %v, id %q", err, s.EngineID)
	}
	cfg := filepath.Join(c.Dir, "sessions", "s1.mcp.json")
	st, err := os.Stat(cfg)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", st, err)
	}
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "Bearer ith_secret") {
		t.Fatal("the token file does not carry the session's token")
	}
	if ok, err := c.Running(context.Background(), s); !ok || err != nil {
		t.Fatalf("running = %v, %v", ok, err)
	}
	if err := c.Resume(context.Background(), s, ""); err != nil {
		t.Fatalf("resume = %v", err)
	}
	if err := c.Stop(context.Background(), s); err != nil {
		t.Fatalf("stop = %v", err)
	}
	calls, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	resolvedWork, _ := filepath.EvalSymlinks(work)
	if !strings.HasPrefix(lines[0], resolvedWork+"||") && !strings.HasPrefix(lines[0], work+"||") {
		t.Fatalf("start must run in the session folder with no profile and no inherited credentials: %q", lines[0])
	}
	if strings.Contains(string(calls), "ith_secret") {
		t.Fatal("the token reached argv")
	}
	i := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "--resume") })
	if i < 0 || !strings.Contains(lines[i], "--bg --resume ab12cd34-0000") || strings.Contains(lines[i], "--mcp-config") {
		t.Fatalf("resume must pass the current transcript and no flags: %q", lines)
	}
}

func TestClaudeEngineStopsACopyMadeOnResume(t *testing.T) {
	c, log := fakeClaude(t, `case "$1" in
--bg) echo "note: session ab12cd34 is already running in the background, so this started a copy as 99aa88bb."; echo "backgrounded · 99aa88bb";;
agents) echo '[{"id":"ab12cd34","sessionId":"ab12cd34-0000","pid":42}]';;
stop) echo "stopped $2";;
esac`)
	s := vault.Session{ID: "s1", EngineID: "ab12cd34", Mode: "plan", Dir: t.TempDir()}
	if err := c.Resume(context.Background(), s, ""); err == nil || !strings.Contains(err.Error(), "copy") {
		t.Fatalf("resume that made a copy = %v", err)
	}
	if calls, _ := os.ReadFile(log); !strings.Contains(string(calls), "stop 99aa88bb") {
		t.Fatal("the copy runs without the session's token and must be stopped")
	}
}

func TestClaudeEngineStartOutcome(t *testing.T) {
	c, _ := fakeClaude(t, `echo "Workspace not trusted. Run claude once and accept the trust prompt, then retry."; exit 1`)
	s := vault.Session{ID: "s1", Mode: "plan", Dir: t.TempDir()}
	err := c.Start(context.Background(), &s, "task")
	if err == nil || errors.Is(err, vault.ErrUnknownOutcome) || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("a refused start must fail with claude's reason: %v", err)
	}
	if _, err := os.Stat(filepath.Join(c.Dir, "sessions", "s1.mcp.json")); !os.IsNotExist(err) {
		t.Fatal("a refused start must not leave the token file")
	}

	c, _ = fakeClaude(t, `exit 0`)
	if err := c.Start(context.Background(), &s, "task"); !errors.Is(err, vault.ErrUnknownOutcome) {
		t.Fatalf("a start without an id may have launched the session: %v", err)
	}
}

func TestClaudeEngineProtectedNeverStartsDirectly(t *testing.T) {
	c, log := fakeClaude(t, `echo "backgrounded · ab12cd34"`)
	c.Active = func() string { return "work" }
	c.Profile = func(string) (vault.ClaudeProfile, bool) { return vault.ClaudeProfile{Name: "work"}, true } // a direct profile
	s := vault.Session{ID: "s1", Mode: "plan", Dir: t.TempDir(), Protected: true}
	if err := c.Start(context.Background(), &s, "task"); err == nil || !strings.Contains(err.Error(), "Tunlock") {
		t.Fatalf("a protected session on a direct profile = %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("claude ran without a Tunlock route")
	}
}

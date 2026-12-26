package agents

import (
	"context"
	"encoding/json"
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
	args := claudeStartArgs(s, "/cfg.json", "/set.json", "--do the task")
	if n := len(args); args[n-2] != "--" || args[n-1] != "--do the task" {
		t.Fatalf("the prompt must follow --: %q", args)
	}
	if i := slices.Index(args, "--setting-sources"); i < 0 || args[i+1] != "user" || !slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("the folder's settings and MCP servers must not load: %q", args)
	}
	if i := slices.Index(args, "--settings"); i < 0 || args[i+1] != "/set.json" {
		t.Fatalf("the session's settings file must be passed: %q", args)
	}
	for _, want := range []string{"--restricted", "/b"} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %s in %q", want, args)
		}
	}
}

func TestClaudeSettingsAskTheDaemon(t *testing.T) {
	c, _ := fakeClaude(t, "")
	read := func(s vault.Session) map[string]any {
		_, path, err := c.writeConfig(s)
		if err != nil {
			t.Fatal(err)
		}
		var v map[string]any
		b, _ := os.ReadFile(path)
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	set := read(vault.Session{ID: "s1", Token: "ith_secret", Mode: "plan"})
	hook := set["hooks"].(map[string]any)["PermissionRequest"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if hook["type"] != "http" || hook["url"] != "http://127.0.0.1:1/hooks/claude/permission" ||
		hook["headers"].(map[string]any)["Authorization"] != "Bearer ith_secret" {
		t.Fatalf("hook = %v", hook)
	}
	// A failed or late hook must deny, and the approval queue (5 min) decides first.
	if hook["onFailure"] != "block" || hook["timeout"].(float64) <= 300 {
		t.Fatalf("hook = %v", hook)
	}
	if set["permissions"].(map[string]any)["disableBypassPermissionsMode"] != "disable" {
		t.Fatal("below level 4 the settings must disable bypassPermissions")
	}
	if _, ok := read(vault.Session{ID: "s2", Mode: "bypassPermissions"})["permissions"]; ok {
		t.Fatal("level 4 must not disable the mode it runs in")
	}
}

func TestClaudeForgetRemovesTheTokenFiles(t *testing.T) {
	c, _ := fakeClaude(t, "")
	s := vault.Session{ID: "s1", Token: "ith_secret", Mode: "plan"}
	mcpFile, settings, err := c.writeConfig(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Forget(s); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{mcpFile, settings} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s is left: %v", p, err)
		}
	}
	if err := c.Forget(s); err != nil {
		t.Fatalf("forgetting twice: %v", err)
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

func TestClaudeEngineLocatesAnUnknownStartByName(t *testing.T) {
	// The active profile lists the session; ~/.claude lists another one.
	c, _ := fakeClaude(t, `case "$CLAUDE_CONFIG_DIR" in
*/work/config) echo '[{"id":"ab12cd34","name":"ithildin-s1","state":"running","pid":42},{"id":"99aa88bb","name":"ithildin-s2"},{"id":"77aa88bb","name":"ithildin-s2"}]';;
*) echo '[{"id":"11112222","name":"ithildin-s9"}]';;
esac`)
	c.Active = func() string { return "work" }
	s := vault.Session{ID: "s1"}
	if err := c.Locate(context.Background(), &s); err != nil || s.EngineID != "ab12cd34" || s.Profile != "work" {
		t.Fatalf("locate = %v, %+v", err, s)
	}
	twice := vault.Session{ID: "s2", Profile: "work"}
	if err := c.Locate(context.Background(), &twice); err != nil || twice.EngineID != "" {
		t.Fatalf("two entries with one name must stay unresolved: %v, %+v", err, twice)
	}
	none := vault.Session{ID: "s3"}
	if err := c.Locate(context.Background(), &none); err != nil || none.EngineID != "" || none.Profile != "" {
		t.Fatalf("a session no profile lists = %v, %+v", err, none)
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
	// --version answers before the log, so the calls a test checks stay the session's.
	body := "#!/bin/sh\n[ \"$1\" = --version ] && { echo \"${FAKE_CLAUDE_VERSION:-2.1.352 (Claude Code)}\"; exit 0; }\necho \"$PWD|$CLAUDE_CONFIG_DIR|$ANTHROPIC_API_KEY|$*\" >> " + log + "\n" + script
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &ClaudeEngine{Env: Env{Home: home}, Dir: filepath.Join(home, "ithildin"), MCPURL: func() string { return "http://127.0.0.1:1/mcp" },
		HookURL: func() string { return "http://127.0.0.1:1/hooks/claude/permission" },
		Active:  func() string { return "" }, Profile: func(string) (vault.ClaudeProfile, bool) { return vault.ClaudeProfile{}, false }}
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
	for _, name := range []string{"s1.mcp.json", "s1.settings.json"} {
		cfg := filepath.Join(c.Dir, "sessions", name)
		st, err := os.Stat(cfg)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("token file %s: %v %v", name, st, err)
		}
		if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "Bearer ith_secret") {
			t.Fatalf("%s does not carry the session's token", name)
		}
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
	if i < 0 || !strings.Contains(lines[i], "--bg --resume ab12cd34-0000") || strings.Contains(lines[i], "--mcp-config") || strings.Contains(lines[i], "--settings") {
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
	for _, name := range []string{"s1.mcp.json", "s1.settings.json"} {
		if _, err := os.Stat(filepath.Join(c.Dir, "sessions", name)); !os.IsNotExist(err) {
			t.Fatalf("a refused start must not leave %s", name)
		}
	}

	c, _ = fakeClaude(t, `exit 0`)
	if err := c.Start(context.Background(), &s, "task"); !errors.Is(err, vault.ErrUnknownOutcome) {
		t.Fatalf("a start without an id may have launched the session: %v", err)
	}
}

func TestClaudeVersionOK(t *testing.T) {
	for out, ok := range map[string]bool{
		"2.1.294 (Claude Code)\n":                 false,
		"2.1.295 (Claude Code)\n":                 true,
		"2.1.352 (Claude Code)\n":                 true,
		"note: update ready\n3.0.0 (Claude Code)": true,
		"2.0.999 (Claude Code)":                   false,
		"":                                        false,
		"garbage":                                 false,
		"2.1 (Claude Code)":                       false,
		"99999999999999999999.1.1 (Claude Code)":  false,
	} {
		if err := claudeVersionOK(out); (err == nil) != ok {
			t.Errorf("%q: %v", out, err)
		}
	}
	if err := claudeVersionOK("2.1.294 (Claude Code)"); err == nil || !strings.Contains(err.Error(), "2.1.294") || !strings.Contains(err.Error(), claudeMinVersion) {
		t.Fatalf("the refusal must name the found and the needed version: %v", err)
	}
}

func TestClaudeEngineRefusesAnOldClaude(t *testing.T) {
	for _, v := range []string{"2.1.294 (Claude Code)", "nonsense"} {
		c, log := fakeClaude(t, `echo "backgrounded · ab12cd34"`)
		t.Setenv("FAKE_CLAUDE_VERSION", v)
		s := vault.Session{ID: "s1", EngineID: "ab12cd34", Mode: "plan", Dir: t.TempDir()}
		if err := c.Start(context.Background(), &s, "task"); err == nil || errors.Is(err, vault.ErrUnknownOutcome) {
			t.Fatalf("start with %q = %v", v, err)
		}
		if err := c.Resume(context.Background(), s, ""); err == nil || errors.Is(err, vault.ErrUnknownOutcome) {
			t.Fatalf("resume with %q = %v", v, err)
		}
		if _, err := os.Stat(log); !os.IsNotExist(err) {
			t.Fatalf("claude ran past the version check with %q", v)
		}
		if _, err := os.Stat(filepath.Join(c.Dir, "sessions")); !os.IsNotExist(err) {
			t.Fatalf("session files were written with %q", v)
		}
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

func TestClaudeEngineWaitingOnlyInItsLiveTranscript(t *testing.T) {
	c, _ := fakeClaude(t, `echo '[{"id":"ab12cd34","sessionId":"ab12cd34-0000","pid":42},{"id":"99aa88bb","sessionId":"99aa88bb-0000","pid":43}]'`)
	reg := filepath.Join(c.Env.Home, ".claude", "sessions")
	if err := os.MkdirAll(reg, 0o700); err != nil {
		t.Fatal(err)
	}
	status := func(st string) {
		if err := os.WriteFile(filepath.Join(reg, "42.json"), []byte(`{"pid":42,"sessionId":"ab12cd34-0000","status":"`+st+`","waitingFor":"permission prompt"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := vault.Session{ID: "s1", EngineID: "ab12cd34"}
	status("waiting")
	if w, err := c.Waiting(context.Background(), s, "ab12cd34-0000"); err != nil || !w {
		t.Fatalf("own transcript, prompt open = %v %v", w, err)
	}
	status("busy")
	if w, err := c.Waiting(context.Background(), s, "ab12cd34-0000"); err != nil || w {
		t.Fatalf("own transcript, prompt answered = %v %v", w, err)
	}
	if _, err := c.Waiting(context.Background(), s, "99aa88bb-0000"); err == nil {
		t.Fatal("a token must not name another session's transcript")
	}
}

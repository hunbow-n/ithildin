package agents

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// TestHelperAnchor runs HoldClaudeSession in a child process for the tests
// below; it is not a test on its own.
func TestHelperAnchor(t *testing.T) {
	if os.Getenv("ITHIL_TEST_ANCHOR") == "" {
		t.Skip("helper process")
	}
	_ = HoldClaudeSession("ithildin-s1", []string{os.Getenv("ITHIL_TEST_ANCHOR")})
	os.Exit(0)
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal(what)
}

func TestAnchorKillsTheSessionTreeOnSignal(t *testing.T) {
	dir := t.TempDir()
	// The session: a process whose child runs in a process group of its own,
	// as Claude runs a tool command.
	kid := filepath.Join(dir, "kid")
	session := claudeLike("set -m; sleep 300 & echo $! > " + kid + "; wait")
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	defer session.Process.Kill()
	var kidPID int
	eventually(t, "the session's child did not start", func() bool {
		b, _ := os.ReadFile(kid)
		kidPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return kidPID > 0
	})
	claude := filepath.Join(dir, "claude")
	list := `[{"id":"ab12cd34","pid":` + strconv.Itoa(session.Process.Pid) + `,"name":"ithildin-s1"},{"id":"99aa88bb","pid":1,"name":"other"}]`
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\necho '"+list+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	anchor := exec.Command(os.Args[0], "-test.run=^TestHelperAnchor$")
	anchor.Env = append(os.Environ(), "ITHIL_TEST_ANCHOR="+claude)
	out, _ := anchor.StdoutPipe()
	if err := anchor.Start(); err != nil {
		t.Fatal(err)
	}
	defer anchor.Process.Kill()
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != holdReady+"\n" {
		t.Fatalf("anchor said %q", line)
	}
	time.Sleep(1500 * time.Millisecond) // one look at claude agents
	if err := anchor.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Wait(); err != nil {
		t.Fatalf("anchor: %v", err)
	}
	_ = session.Wait()
	eventually(t, "the tool command in its own process group survived", func() bool { return !alive(kidPID) })
	// Claude's daemon restarts a killed session unless it is stopped.
	b, _ := os.ReadFile(calls)
	if !strings.Contains(string(b), "stop ab12cd34\n") || strings.Contains(string(b), "stop 99aa88bb") {
		t.Fatalf("claude calls:\n%s", b)
	}
}

// The session's process dies with a tool command running (seen live: the
// command outlives it, reparented to launchd). Before letting the hold go
// the anchor kills that command and stops the session.
func TestAnchorEndsADeadSessionsToolCommands(t *testing.T) {
	dir := t.TempDir()
	kid := filepath.Join(dir, "kid")
	session := claudeLike("set -m; sleep 300 & echo $! > " + kid + "; wait")
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	defer session.Process.Kill()
	var kidPID int
	eventually(t, "the session's child did not start", func() bool {
		b, _ := os.ReadFile(kid)
		kidPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return kidPID > 0
	})
	defer syscall.Kill(kidPID, syscall.SIGKILL)
	state := filepath.Join(dir, "list")
	if err := os.WriteFile(state, []byte(`[{"id":"ab12cd34","pid":`+strconv.Itoa(session.Process.Pid)+`,"name":"ithildin-s1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(dir, "claude")
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\ncat "+state+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	anchor := exec.Command(os.Args[0], "-test.run=^TestHelperAnchor$")
	anchor.Env = append(os.Environ(), "ITHIL_TEST_ANCHOR="+claude)
	if err := anchor.Start(); err != nil {
		t.Fatal(err)
	}
	defer anchor.Process.Kill()
	time.Sleep(1500 * time.Millisecond) // the anchor saw the session and its child
	_ = session.Process.Kill()
	_ = session.Wait()
	if !alive(kidPID) {
		t.Fatal("the tool command died with the session; the test proves nothing")
	}
	if err := os.WriteFile(state, []byte(`[{"id":"ab12cd34","pid":0,"name":"ithildin-s1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- anchor.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the anchor kept holding a session that ended")
	}
	eventually(t, "the orphaned tool command outlived the hold", func() bool { return !alive(kidPID) })
	// Claude's daemon may restart a session whose process died.
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "stop ab12cd34\n") {
		t.Fatalf("claude calls:\n%s", b)
	}
}

// A print-mode chat killed mid-turn: Claude keeps listing its dead pid as
// busy (seen on 2.1.352), and it has no --bg id. The anchor goes by the
// process, ends the tool command and stops nothing.
func TestAnchorEndsAKilledChatListedStale(t *testing.T) {
	dir := t.TempDir()
	kid := filepath.Join(dir, "kid")
	session := claudeLike("set -m; sleep 300 & echo $! > " + kid + "; wait")
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	defer session.Process.Kill()
	var kidPID int
	eventually(t, "the chat's child did not start", func() bool {
		b, _ := os.ReadFile(kid)
		kidPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return kidPID > 0
	})
	defer syscall.Kill(kidPID, syscall.SIGKILL)
	claude := filepath.Join(dir, "claude")
	calls := filepath.Join(dir, "calls")
	list := `[{"sessionId":"t-1","pid":` + strconv.Itoa(session.Process.Pid) + `,"name":"ithildin-s1","status":"busy"}]`
	if err := os.WriteFile(claude, []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\necho '"+list+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	anchor := exec.Command(os.Args[0], "-test.run=^TestHelperAnchor$")
	anchor.Env = append(os.Environ(), "ITHIL_TEST_ANCHOR="+claude)
	if err := anchor.Start(); err != nil {
		t.Fatal(err)
	}
	defer anchor.Process.Kill()
	time.Sleep(1500 * time.Millisecond) // the anchor saw the chat and its child
	_ = session.Process.Kill()
	_ = session.Wait()
	done := make(chan error, 1)
	go func() { done <- anchor.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the anchor kept holding a chat whose process is dead")
	}
	eventually(t, "the tool command outlived the hold", func() bool { return !alive(kidPID) })
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "stop") {
		t.Fatalf("claude calls:\n%s", b)
	}
}

// fakeTunlock is a Tunlock with --hold whose guard runs the installed
// configuration and confirms the exit; run execs its command.
func fakeTunlock(t *testing.T, c *ClaudeEngine) (state string) {
	t.Helper()
	dir := t.TempDir()
	state = filepath.Join(dir, "state")
	c.Tunlock, c.TunlockConfig = filepath.Join(dir, "tunlock"), filepath.Join(dir, "tunlock.conf")
	script := "#!/bin/sh\n# RUN_USAGE='tunlock run [--hold] -- command'\ncase $1 in\n" +
		"status) cat '" + state + "' ;;\n" +
		"config) cat \"$TUNLOCK_CONF\" ;;\n" +
		"run) shift; [ \"$1\" = --hold ] && { echo hold >> '" + dir + "/holds'; shift; }; shift; exec \"$@\" ;;\n" +
		"esac\n"
	config := "EXPECTED_EGRESS=192.0.2.1\nPF_ANCHOR=tunlock\n"
	for path, body := range map[string]string{c.Tunlock: script, c.TunlockConfig: config} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256([]byte(config))
	if err := os.WriteFile(state, []byte("mode=protected\nphase=open\negress_ok=1\nstale=0\nverdict=protected\nreason=ok\nconfig="+hex.EncodeToString(sum[:])+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.Active = func() string { return "work" }
	c.Profile = func(string) (vault.ClaudeProfile, bool) {
		return vault.ClaudeProfile{Name: "work", TunlockConfigText: config}, true
	}
	return state
}

func TestClaudeEngineHoldsAProtectedSession(t *testing.T) {
	c, log := fakeClaude(t, `case "$1" in
--bg) echo "backgrounded · ab12cd34 · x";;
agents) echo '[{"id":"ab12cd34","sessionId":"ab12cd34-0000","pid":42,"name":"ithildin-s1"}]';;
stop) echo "stopped $2";;
esac`)
	state := fakeTunlock(t, c)
	anchorLog := filepath.Join(t.TempDir(), "anchor")
	c.Self = filepath.Join(t.TempDir(), "ithil")
	// Like the real anchor: it says it is held, then lives; no exec, so ps
	// shows its arguments.
	if err := os.WriteFile(c.Self, []byte("#!/bin/sh\necho \"$*\" >> "+anchorLog+"\necho held\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := vault.Session{ID: "s1", Mode: "plan", Dir: t.TempDir(), Protected: true}
	if err := c.Start(context.Background(), &s, "task"); err != nil {
		t.Fatalf("start = %v", err)
	}
	h, err := c.readHold(s)
	if err != nil || !anchorAlive(h.PID, "ithildin-s1") {
		t.Fatalf("no live anchor: %+v %v", h, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(h.PID, syscall.SIGKILL) })
	if b, _ := os.ReadFile(anchorLog); !strings.HasPrefix(string(b), "session-hold ithildin-s1 -- /usr/bin/env ") {
		t.Fatalf("anchor started with %q", b)
	}
	if holds, _ := os.ReadFile(filepath.Join(filepath.Dir(c.Tunlock), "holds")); string(holds) != "hold\n" {
		t.Fatalf("only the anchor runs under --hold, got %q", holds)
	}
	if err := c.CheckRoute(context.Background(), s); err != nil {
		t.Fatalf("held session refused: %v", err)
	}

	// Tunlock switched to another configuration: the session's actions stop.
	b, _ := os.ReadFile(state)
	if err := os.WriteFile(state, []byte(strings.Replace(string(b), "config=", "config=x", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckRoute(context.Background(), s); err == nil || !strings.Contains(err.Error(), "config_mismatch") {
		t.Fatalf("another configuration = %v", err)
	}
	if err := c.Input(context.Background(), s, "next"); err == nil || !strings.Contains(err.Error(), "config_mismatch") {
		t.Fatalf("input under another configuration = %v", err)
	}
	if err := os.WriteFile(state, b, 0o644); err != nil {
		t.Fatal(err)
	}

	// A resume retires the earlier anchor and waits for its exit to be
	// handled first, so that it cannot stop the resumed run.
	old := h.PID
	if err := c.Resume(context.Background(), s, ""); err != nil {
		t.Fatalf("resume = %v", err)
	}
	calls, _ := os.ReadFile(log)
	if i, j := strings.Index(string(calls), "|stop ab12cd34"), strings.Index(string(calls), "--resume"); i < 0 || j < i {
		t.Fatalf("claude calls:\n%s", calls)
	}
	if h, err = c.readHold(s); err != nil || h.PID == old || !anchorAlive(h.PID, "ithildin-s1") || anchorAlive(old, "ithildin-s1") {
		t.Fatalf("anchors after resume: old %d, new %+v %v", old, h, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(h.PID, syscall.SIGKILL) })
	stops := strings.Count(string(calls), "|stop ab12cd34")

	// The anchor killed outright: the session is stopped and refused.
	if err := syscall.Kill(h.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "an unheld session was not stopped", func() bool {
		calls, _ := os.ReadFile(log)
		return strings.Count(string(calls), "|stop ab12cd34") > stops
	})
	if err := c.CheckRoute(context.Background(), s); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("unheld session = %v", err)
	}
}

func TestClaudeEngineProtectedNeedsHold(t *testing.T) {
	c, log := fakeClaude(t, `echo "backgrounded · ab12cd34"`)
	fakeTunlock(t, c)
	// A Tunlock released before run --hold.
	if err := os.WriteFile(c.Tunlock, []byte("#!/bin/sh\ncase $1 in config) cat \"$TUNLOCK_CONF\";; status) echo verdict=protected;; esac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := vault.Session{ID: "s1", Mode: "plan", Dir: t.TempDir(), Protected: true}
	if err := c.Start(context.Background(), &s, "task"); err == nil || !strings.Contains(err.Error(), "no_hold") {
		t.Fatalf("start without run --hold = %v", err)
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "--bg") {
		t.Fatal("claude ran without a hold")
	}
}

// Claude may list a pid that another program took since; the anchor kills
// only processes that run claude, and their descendants.
func TestAnchorSparesAProcessThatIsNotClaude(t *testing.T) {
	dir := t.TempDir()
	kid := filepath.Join(dir, "kid")
	other := exec.Command("/bin/sh", "-c", "set -m; sleep 300 & echo $! > "+kid+"; wait")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer other.Process.Kill()
	var kidPID int
	eventually(t, "the child did not start", func() bool {
		b, _ := os.ReadFile(kid)
		kidPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return kidPID > 0
	})
	defer syscall.Kill(kidPID, syscall.SIGKILL)
	state := filepath.Join(dir, "list")
	if err := os.WriteFile(state, []byte(`[{"id":"ab12cd34","pid":`+strconv.Itoa(other.Process.Pid)+`,"name":"ithildin-s1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(dir, "claude")
	if err := os.WriteFile(claude, []byte("#!/bin/sh\ncat "+state+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	anchor := exec.Command(os.Args[0], "-test.run=^TestHelperAnchor$")
	anchor.Env = append(os.Environ(), "ITHIL_TEST_ANCHOR="+claude)
	if err := anchor.Start(); err != nil {
		t.Fatal(err)
	}
	defer anchor.Process.Kill()
	time.Sleep(1500 * time.Millisecond)
	if err := os.WriteFile(state, []byte(`[{"id":"ab12cd34","pid":0,"name":"ithildin-s1"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- anchor.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the anchor did not let go")
	}
	if !alive(other.Process.Pid) || !alive(kidPID) {
		t.Fatal("the anchor killed a process that does not run claude")
	}
}

// claudeLike runs script as Claude runs a session: argv[0] is claude.
func claudeLike(script string) *exec.Cmd {
	return &exec.Cmd{Path: "/bin/sh", Args: []string{"claude", "-c", script}}
}

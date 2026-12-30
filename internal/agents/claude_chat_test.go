package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents/chattest"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// The test binary plays claude -p for StartChat when ITHIL_FAKE_CHAT is set.
func TestMain(m *testing.M) {
	if os.Getenv("ITHIL_FAKE_CHAT") != "" {
		chattest.Fake()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type chatRun struct {
	c      *ClaudeChat
	events chan map[string]any
}

func startFake(t *testing.T, want ChatWant, perm func(context.Context, ChatPermission) (json.RawMessage, error), env ...string) (*chatRun, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), append([]string{"ITHIL_FAKE_CHAT=1"}, env...)...)
	r := &chatRun{events: make(chan map[string]any, 100)}
	if perm == nil {
		perm = func(context.Context, ChatPermission) (json.RawMessage, error) { return nil, nil }
	}
	c, err := StartChat(context.Background(), cmd, want, ChatHandler{
		Event: func(line json.RawMessage) {
			var m map[string]any
			if err := json.Unmarshal(line, &m); err != nil {
				t.Errorf("event %s: %v", line, err)
			}
			r.events <- m
		},
		Permission: perm,
	})
	if err != nil {
		return nil, err
	}
	r.c = c
	t.Cleanup(func() { _ = c.Close() })
	return r, nil
}

var wantDefault = ChatWant{Mode: "default", MCP: []string{"ithildin"}}

func (r *chatRun) result(t *testing.T) map[string]any {
	t.Helper()
	for {
		select {
		case m := <-r.events:
			if m["type"] == "late" {
				t.Fatalf("an answer went back to a withdrawn prompt: %v", m)
			}
			if m["type"] == "result" {
				return m
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no result")
		}
	}
}

func TestChatTwoTurns(t *testing.T) {
	r, err := startFake(t, wantDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.c.PID() != 4242 {
		t.Errorf("pid %d, want Claude's own from initialize", r.c.PID())
	}
	if err := r.c.Send("hi"); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("again"); err == nil || errors.Is(err, vault.ErrUnknownOutcome) {
		t.Errorf("a send during a turn: %v, want a refusal", err)
	}
	if got := r.result(t)["result"]; got != "echo:hi" {
		t.Errorf("first turn %v", got)
	}
	if err := r.c.Send("again"); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t)["result"]; got != "echo:again" {
		t.Errorf("second turn %v", got)
	}
	if r.c.SessionID() != "sess-1" || r.c.Busy() {
		t.Errorf("session %q busy %v", r.c.SessionID(), r.c.Busy())
	}
	if err := r.c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.c.Done():
	default:
		t.Fatal("Close returned before the process ended")
	}
	if err := r.c.Send("late"); err == nil {
		t.Error("a send after Close went through")
	}
}

func TestChatPermission(t *testing.T) {
	for _, tc := range []struct {
		name string
		ret  json.RawMessage
		err  error
		want string
	}{
		{"allow runs Claude's own input", nil, nil, `{"behavior":"allow","updatedInput":{"command":"touch x"}}`},
		{"allow with an answer", json.RawMessage(`{"command":"touch x","answers":{"q":"a"}}`), nil, `{"behavior":"allow","updatedInput":{"command":"touch x","answers":{"q":"a"}}}`},
		{"deny", nil, errors.New("no"), `{"behavior":"deny","message":"no"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked ChatPermission
			r, err := startFake(t, wantDefault, func(_ context.Context, p ChatPermission) (json.RawMessage, error) {
				asked = p
				return tc.ret, tc.err
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.c.Send("tool"); err != nil {
				t.Fatal(err)
			}
			if got := r.result(t)["result"]; got != tc.want {
				t.Errorf("Claude got %v\nwant %s", got, tc.want)
			}
			if asked.Tool != "Bash" || asked.ToolUseID != "toolu_1" || string(asked.Input) != `{"command":"touch x"}` {
				t.Errorf("asked %+v", asked)
			}
		})
	}
}

func TestChatInterruptWithdrawsPrompt(t *testing.T) {
	withdrawn := make(chan struct{})
	r, err := startFake(t, wantDefault, func(ctx context.Context, _ ChatPermission) (json.RawMessage, error) {
		<-ctx.Done()
		close(withdrawn)
		return nil, nil // an allow nobody may get
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("hang"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := r.c.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t)["subtype"]; got != "error_during_execution" {
		t.Errorf("interrupted turn %v", got)
	}
	select {
	case <-withdrawn:
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt was not withdrawn")
	}
	// The process stays for the next turn, and no late answer reached it.
	if err := r.c.Send("next"); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t)["result"]; got != "echo:next" {
		t.Errorf("turn after interrupt %v", got)
	}
}

func TestChatCloseWithdrawsPrompt(t *testing.T) {
	asked := make(chan struct{})
	r, err := startFake(t, wantDefault, func(ctx context.Context, _ ChatPermission) (json.RawMessage, error) {
		close(asked)
		<-ctx.Done()
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("hang"); err != nil {
		t.Fatal(err)
	}
	<-asked
	done := make(chan struct{})
	go func() { _ = r.c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits on a prompt in flight")
	}
}

func TestChatStartChecks(t *testing.T) {
	for _, tc := range []struct {
		name string
		want ChatWant
		env  []string
		err  string
	}{
		{"older Claude", wantDefault, []string{"FAKE_VERSION=2.1.300"}, "older than 2.1.352"},
		{"unreadable version", wantDefault, []string{"FAKE_VERSION=next"}, "cannot read the Claude Code version"},
		{"another mode", wantDefault, []string{"FAKE_MODE=bypassPermissions"}, `permission mode "bypassPermissions"`},
		{"an extra MCP server", wantDefault, []string{"FAKE_MCP=ithildin,other"}, "loaded MCP servers"},
		{"a missing MCP server", ChatWant{Mode: "default", MCP: []string{"ithildin", "chats"}}, nil, "loaded MCP servers"},
		{"a PermissionRequest hook", wantDefault, []string{"FAKE_HOOK=PermissionRequest"}, "PermissionRequest hook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := startFake(t, tc.want, nil, tc.env...)
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
	if _, err := startFake(t, ChatWant{Mode: "default", MCP: []string{"b", "a"}}, nil, "FAKE_MCP=a,b"); err != nil {
		t.Errorf("same servers in another order: %v", err)
	}
}

func TestChatRefusesOtherRequests(t *testing.T) {
	r, err := startFake(t, wantDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("unknown"); err != nil {
		t.Fatal(err)
	}
	if got := r.result(t)["result"]; got != `error:Ithildin does not answer "elicitation"` {
		t.Errorf("Claude got %v", got)
	}
}

func TestChatProcessExit(t *testing.T) {
	r, err := startFake(t, wantDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("die"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("exit not seen")
	}
	if err := r.c.Err(); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("Err %v, want the exit with the last stderr line", err)
	}
	if r.c.Busy() {
		t.Error("a dead chat stays busy")
	}
	if err := r.c.Send("x"); err == nil || errors.Is(err, vault.ErrUnknownOutcome) {
		t.Errorf("send to a dead chat: %v, want a plain refusal", err)
	}
	if err := r.c.Interrupt(context.Background()); err == nil {
		t.Error("interrupt of a dead chat went through")
	}
}

func TestChatExitWithDescendantHoldingStdout(t *testing.T) {
	old := chatDrain
	chatDrain = 200 * time.Millisecond
	t.Cleanup(func() { chatDrain = old })
	pidFile := t.TempDir() + "/orphan"
	r, err := startFake(t, wantDefault, nil, "FAKE_ORPHAN="+pidFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var pid int
		if b, err := os.ReadFile(pidFile); err == nil && func() bool { _, err := fmt.Sscan(string(b), &pid); return err == nil }() && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if err := r.c.Send("orphan"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.c.Done():
	case <-time.After(chatDrain + 5*time.Second):
		t.Fatal("a descendant holding stdout hides the exit")
	}
}

func TestChatCloseEndsAStuckProcess(t *testing.T) {
	old := chatCloseGrace
	chatCloseGrace = 300 * time.Millisecond
	t.Cleanup(func() { chatCloseGrace = old })
	r, err := startFake(t, wantDefault, nil, "FAKE_IGNORE_EOF=1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := r.c.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < chatCloseGrace {
		t.Errorf("Close signalled after %v, before the grace", d)
	}
}

func TestClaudeChatArgs(t *testing.T) {
	s := vault.Session{ID: "ab", Mode: "acceptEdits", Restricted: true, Model: "haiku", AddDirs: []string{"/a", "/b"}}
	args := ClaudeChatArgs(s, "/m.json", "", "sess-1", true)
	j := strings.Join(args, " ")
	for _, want := range []string{"-p --input-format stream-json --output-format stream-json --verbose --include-partial-messages",
		"--include-partial-messages --replay-user-messages --permission-prompt-tool stdio", "--mcp-config /m.json --strict-mcp-config --setting-sources user",
		"--permission-mode acceptEdits --name ithildin-ab --resume sess-1", "--restricted", "--model haiku"} {
		if !strings.Contains(j, want) {
			t.Errorf("args %q lack %q", j, want)
		}
	}
	if slices.Contains(args, "--settings") || slices.Contains(args, "--effort") || slices.Contains(args, "--bg") || slices.Contains(args, "--session-id") {
		t.Errorf("args %q carry an unset or --bg flag", j)
	}
	if !strings.HasSuffix(j, "--add-dir /a --add-dir /b") {
		t.Errorf("--add-dir must come last: %q", j)
	}
	if j := strings.Join(ClaudeChatArgs(s, "/m.json", "/s.json", "new-1", false), " "); !strings.Contains(j, "--settings /s.json") || !strings.Contains(j, "--session-id new-1") || strings.Contains(j, "--resume") {
		t.Errorf("args %q", j)
	}
}

func TestChatCloseUnblocksAStuckSend(t *testing.T) {
	old := chatCloseGrace
	chatCloseGrace = 300 * time.Millisecond
	t.Cleanup(func() { chatCloseGrace = old })
	r, err := startFake(t, wantDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.c.Send("stall"); err != nil {
		t.Fatal(err)
	}
	r.c.mu.Lock()
	r.c.busy = false // let a second message in while Claude reads nothing
	r.c.mu.Unlock()
	sent := make(chan error, 1)
	go func() { sent <- r.c.Send(strings.Repeat("x", 1<<20)) }() // beyond the pipe's buffer
	time.Sleep(200 * time.Millisecond)
	closed := make(chan struct{})
	go func() { _ = r.c.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits on a send that Claude does not read")
	}
	if err := <-sent; !errors.Is(err, vault.ErrUnknownOutcome) {
		t.Errorf("the stuck send: %v, want an unknown outcome", err)
	}
}

package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/rules"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeEngine is the test engine: no real agents.
type fakeEngine struct {
	mu       sync.Mutex
	starts   int
	tokens   []string // the token each start and resume got
	running  map[string]bool
	startErr error
	gate     chan struct{} // when set, Start waits for it
}

func (e *fakeEngine) Start(_ context.Context, s *vault.Session, _ string) error {
	if e.gate != nil {
		<-e.gate
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.starts++
	if e.startErr != nil {
		return e.startErr
	}
	e.tokens = append(e.tokens, s.Token)
	e.running[s.ID] = true
	s.EngineID = "eng-" + s.ID
	return nil
}

func (e *fakeEngine) Resume(_ context.Context, s vault.Session, _ string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tokens = append(e.tokens, s.Token)
	e.running[s.ID] = true
	return nil
}

func (e *fakeEngine) Stop(_ context.Context, s vault.Session) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.running[s.ID] {
		return errors.New("session not found") // as an engine may answer for a process that is gone
	}
	e.running[s.ID] = false
	return nil
}

func (e *fakeEngine) Running(_ context.Context, s vault.Session) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[s.ID], nil
}

type sessionsEnv struct {
	dir, proj string
	store     *vault.Store
	hub       *hub.Hub
	eng       *fakeEngine
	s         *Sessions
	owner     vault.Agent
}

var sessionScopes = []string{"sessions:start", "sessions:resume", "sessions:stop", "chats"}

func newSessionsEnv(t *testing.T) *sessionsEnv {
	t.Helper()
	e := &sessionsEnv{dir: t.TempDir(), eng: &fakeEngine{running: map[string]bool{}}}
	proj, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.proj = proj
	e.open(t)
	if e.owner, _, err = e.store.AddAgentWithProjects("office", sessionScopes, []string{proj}, 0); err != nil {
		t.Fatal(err)
	}
	return e
}

// open (re)opens the vault from disk, as a daemon restart does.
func (e *sessionsEnv) open(t *testing.T) {
	t.Helper()
	store, err := vault.Open(e.dir, vault.FileKey{Path: filepath.Join(e.dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	e.store, e.hub = store, hub.New(store, nil, nil, "")
	e.s = &Sessions{Hub: e.hub, Engines: map[string]Engine{"claude": e.eng}, Limits: rules.DefaultLimits}
	if err := e.s.Recover(); err != nil {
		t.Fatal(err)
	}
}

// approveAll stands in for the owner pressing Allow on every request.
func (e *sessionsEnv) approveAll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := e.hub
	go func() {
		for ctx.Err() == nil {
			for _, p := range h.Approvals.List() {
				h.Approvals.Decide(p.ID, true)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func (e *sessionsEnv) call(caller vault.Agent, tool string, args map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(args)
	res, err := e.s.Call(context.Background(), caller, tool, raw)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out)
}

func (e *sessionsEnv) startArgs(op string) map[string]any {
	return map[string]any{"op": op, "engine": "claude", "dir": e.proj, "mode": "default", "prompt": "task", "scopes": []string{"chats"}}
}

func TestSessionsLifecycleKeepsTokenAcrossRestart(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil {
		t.Fatal(err)
	}
	if out["state"] != "running" || out["engine_id"] == nil || !strings.HasPrefix(out["agent_name"].(string), "office/s-") {
		t.Fatalf("start = %v", out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), vault.TokenPrefix) {
		t.Fatal("start returned the session token")
	}
	id := out["session"].(string)
	if out, err = e.call(e.owner, "stop", map[string]any{"session": id}); err != nil || out["state"] != "stopped" {
		t.Fatalf("stop = %v, %v", out, err)
	}

	e.open(t) // the daemon restarts
	e.approveAll(t)
	if out, err = e.call(e.owner, "resume", map[string]any{"session": id}); err != nil || out["state"] != "running" {
		t.Fatalf("resume after restart = %v, %v", out, err)
	}
	if len(e.eng.tokens) != 2 || e.eng.tokens[0] == "" || e.eng.tokens[0] != e.eng.tokens[1] {
		t.Fatalf("resume must pass the session's own token again, got %d tokens", len(e.eng.tokens))
	}
	if a, err := e.store.Authenticate(e.eng.tokens[1]); err != nil || a.ID != out["agent"] {
		t.Fatalf("the token passed on resume is not the session's agent: %v", err)
	}
	// Resuming a running session must not start a copy.
	if _, err = e.call(e.owner, "resume", map[string]any{"session": id}); err != nil || len(e.eng.tokens) != 2 {
		t.Fatalf("resume of a running session called the engine: %v", err)
	}
	if _, err = e.call(e.owner, "resume", map[string]any{"session": id, "prompt": "more"}); err == nil {
		t.Fatal("a prompt to a running session was dropped without an error")
	}
}

func TestSessionsStartRepeatsByOp(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	first, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil || again["session"] != first["session"] || e.eng.starts != 1 {
		t.Fatalf("a repeated op must return the first result without a second start: %v, %v, starts %d", again, err, e.eng.starts)
	}
	other := e.startArgs("op1")
	other["prompt"] = "another task"
	if _, err := e.call(e.owner, "start", other); err == nil || !strings.Contains(err.Error(), "another start") {
		t.Fatalf("the same op with other parameters must conflict, got %v", err)
	}
}

func TestSessionsParallelStartWithOneOpConflicts(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	e.eng.gate = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := e.call(e.owner, "start", e.startArgs("op1")); done <- err }()
	for !e.s.busyKey(e.owner.ID + "\x00op1") {
		time.Sleep(time.Millisecond)
	}
	if _, err := e.call(e.owner, "start", e.startArgs("op1")); err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("a parallel start with the same op must conflict, got %v", err)
	}
	close(e.eng.gate)
	if err := <-done; err != nil || e.eng.starts != 1 {
		t.Fatalf("first start = %v, starts %d", err, e.eng.starts)
	}
}

func TestSessionsUnknownOutcomeIsNotRetried(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	e.eng.startErr = errors.Join(vault.ErrUnknownOutcome, errors.New("no answer"))
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil || out["state"] != "unknown" {
		t.Fatalf("start = %v, %v", out, err)
	}
	e.eng.startErr = nil
	if again, err := e.call(e.owner, "start", e.startArgs("op1")); err != nil || again["state"] != "unknown" || e.eng.starts != 1 {
		t.Fatalf("a retry must report the unknown outcome, not start again: %v, %v", again, err)
	}
	if _, err := e.call(e.owner, "resume", map[string]any{"session": out["session"]}); err == nil {
		t.Fatal("a session with an unknown start must not be resumed")
	}
}

func TestSessionsFailedStartRevokesItsToken(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	e.eng.startErr = errors.New("claude not found")
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil || out["state"] != "failed" {
		t.Fatalf("start = %v, %v", out, err)
	}
	if e.store.Active(out["agent"].(string)) {
		t.Fatal("a failed start must revoke the token it issued")
	}
}

func TestSessionsRestartMarksAnUnfinishedStartUnknown(t *testing.T) {
	e := newSessionsEnv(t)
	if err := e.store.Update(func(st *vault.State) error {
		st.Sessions = append(st.Sessions, vault.Session{ID: "s1", Owner: e.owner.ID, Engine: "claude", State: "starting"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.open(t)
	if r, _ := e.s.find(func(r vault.Session) bool { return r.ID == "s1" }); r.State != "unknown" {
		t.Fatalf("state after restart = %q", r.State)
	}
}

func TestSessionsStartWithoutDecisionTimesOut(t *testing.T) {
	e := newSessionsEnv(t)
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "start", e.startArgs("op1")); !errors.Is(err, hub.ErrTimeout) {
		t.Fatalf("start without a decision = %v, want timeout", err)
	}
	if e.eng.starts != 0 || len(e.store.Snapshot().Sessions) != 0 || len(e.store.Snapshot().Agents) != 1 {
		t.Fatal("a start without a decision must leave no session and no token")
	}
}

func TestSessionsReachOnlyOwnTree(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	child, _, err := e.store.AddChild(e.owner.ID, "e7", sessionScopes, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.call(e.owner, "start", map[string]any{"op": "op1", "engine": "claude", "dir": e.proj, "mode": "default",
		"prompt": "task", "scopes": []string{"chats"}, "for_agent": child.ID})
	if err != nil {
		t.Fatal(err)
	}
	id := out["session"]
	stranger, _, err := e.store.AddAgentWithProjects("other", sessionScopes, []string{e.proj}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.call(stranger, "stop", map[string]any{"session": id}); err == nil {
		t.Fatal("another token stopped a session it did not start")
	}
	if _, err := e.call(stranger, "stop", map[string]any{"session": id, "for_agent": child.ID}); !errors.Is(err, rules.ErrNotDescendant) {
		t.Fatalf("for_agent outside the caller's tree = %v", err)
	}
	if _, err := e.call(child, "stop", map[string]any{"session": id}); err != nil {
		t.Fatalf("the agent the session was started for may stop it: %v", err)
	}
}

func TestSessionsStartOutsideRootsIsDenied(t *testing.T) {
	e := newSessionsEnv(t)
	args := e.startArgs("op1")
	args["dir"] = e.dir // exists, not among the token's projects
	if _, err := e.call(e.owner, "start", args); err == nil || !strings.Contains(err.Error(), "outside-roots") {
		t.Fatalf("start outside the roots = %v", err)
	}
	free, _, err := e.store.AddAgent("free", sessionScopes, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.call(free, "start", e.startArgs("op1")); err == nil || !strings.Contains(err.Error(), "outside-roots") {
		t.Fatalf("a token without projects has no roots, got %v", err)
	}
}

func (s *Sessions) busyKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy[key]
}

func TestSessionsPendingStartCountsAgainstLimits(t *testing.T) {
	e := newSessionsEnv(t)
	e.s.Limits = rules.Limits{StartsPerHour: 1, Running: 10}
	done := make(chan error, 1)
	go func() { _, err := e.call(e.owner, "start", e.startArgs("op1")); done <- err }()
	for len(e.hub.Approvals.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, err := e.call(e.owner, "start", e.startArgs("op2")); err == nil || !strings.Contains(err.Error(), "limit-hourly") {
		t.Fatalf("a second start while the first waits must hit the limit, got %v", err)
	}
	e.approveAll(t)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSessionsStopAfterTheSessionEndedOnItsOwn(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil {
		t.Fatal(err)
	}
	id := out["session"].(string)
	e.eng.running[id] = false // the process crashed
	if out, err = e.call(e.owner, "stop", map[string]any{"session": id}); err != nil || out["state"] != "stopped" {
		t.Fatalf("stop of an ended session = %v, %v", out, err)
	}
	if u := e.s.usage(e.owner.ID); u.Running != 0 {
		t.Fatalf("an ended session still counts as running: %+v", u)
	}
}

func TestSessionsAncestorStopsSessionOfRevokedAgent(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	child, _, err := e.store.AddChild(e.owner.ID, "e7", sessionScopes, 0)
	if err != nil {
		t.Fatal(err)
	}
	args := e.startArgs("op1")
	args["for_agent"] = child.ID
	out, err := e.call(e.owner, "start", args)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.hub.RevokeAgent(child.ID, ""); err != nil {
		t.Fatal(err)
	}
	id := out["session"]
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err != nil {
		t.Fatalf("resume of a running session should return it as is: %v", err)
	}
	if out, err = e.call(e.owner, "stop", map[string]any{"session": id}); err != nil || out["state"] != "stopped" {
		t.Fatalf("the owner's ancestor must still stop the session: %v, %v", out, err)
	}
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("resume with the session's token revoked = %v", err)
	}
}

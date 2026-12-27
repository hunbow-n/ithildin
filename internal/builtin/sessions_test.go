package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	inputs   []string      // texts Input typed
	inputErr error
	run      string            // the conversation the session's process runs; "" runs any
	runs     map[string]string // per session, over run
	answered atomic.Bool       // the prompt was answered in the session: Waiting is false
	routeErr error
	// resumes counts the resumes that reached the engine; resumeErr fails them,
	// and onResume runs inside each, as the engine works.
	resumes   int
	resumeErr error
	onResume  func()
	listed    map[string]string // what Locate finds: session id → engine id
	forgot    []string          // sessions Forget was called for
}

func (e *fakeEngine) Forget(s vault.Session) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forgot = append(e.forgot, s.ID)
	return nil
}

func (e *fakeEngine) Waiting(_ context.Context, s vault.Session, run string) (bool, error) {
	want := e.run
	if r, ok := e.runs[s.ID]; ok {
		want = r
	}
	if want != "" && run != want {
		return false, errors.New("runs another conversation")
	}
	return !e.answered.Load(), nil
}

func (e *fakeEngine) Locate(_ context.Context, s *vault.Session) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	s.EngineID = e.listed[s.ID]
	return nil
}

func (e *fakeEngine) CheckRoute(context.Context, vault.Session) error { return e.routeErr }

func (e *fakeEngine) Input(_ context.Context, _ vault.Session, text string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inputErr != nil && !errors.Is(e.inputErr, vault.ErrUnknownOutcome) {
		return e.inputErr // refused before typing
	}
	e.inputs = append(e.inputs, text)
	return e.inputErr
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
	if e.onResume != nil {
		e.onResume()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resumes++
	if e.resumeErr != nil && !errors.Is(e.resumeErr, vault.ErrUnknownOutcome) {
		return e.resumeErr // refused before resuming
	}
	e.tokens = append(e.tokens, s.Token)
	e.running[s.ID] = true
	return e.resumeErr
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

var sessionScopes = []string{"sessions:start", "sessions:resume", "sessions:stop", "sessions:send", "chats"}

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

// approveAll stands in for the owner pressing Allow on every request until
// the returned stop.
func (e *sessionsEnv) approveAll(t *testing.T) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := e.hub
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			for _, p := range h.Approvals.List() {
				h.Approvals.Decide(p.ID, true)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return func() { cancel(); <-done }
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

func TestSessionsPruneForgetsOldFinishedRecords(t *testing.T) {
	e := newSessionsEnv(t)
	e.s.Limits.StartsPerHour = 10
	stop := e.approveAll(t)
	ops := []string{"stopped", "failed", "unknown", "running", "fresh", "parent"}
	ids, agentOf := map[string]string{}, map[string]string{}
	for _, op := range ops {
		out, err := e.call(e.owner, "start", e.startArgs(op))
		if err != nil {
			t.Fatal(err)
		}
		ids[op], agentOf[op] = out["session"].(string), out["agent"].(string)
	}
	old := time.Now().Add(-sessionRetention - time.Hour)
	if err := e.store.Update(func(st *vault.State) error {
		for i := range st.Sessions {
			r := &st.Sessions[i]
			r.State = map[string]string{"failed": "failed", "unknown": "unknown", "running": "running"}[r.Op]
			if r.State == "" {
				r.State = "stopped"
			}
			if r.Op != "fresh" {
				r.Updated = old
			}
		}
		// A live token the parent session issued: revoking the parent would revoke it.
		_, _, err := st.AddChild(agentOf["parent"], "worker", []string{"chats"}, nil, nil, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	stop()

	e.open(t) // the daemon restarts and prunes
	for _, op := range ops {
		_, kept := e.s.find(func(r vault.Session) bool { return r.ID == ids[op] })
		gone := op == "stopped" || op == "failed" || op == "unknown"
		if kept == gone {
			t.Errorf("%s: kept = %v", op, kept)
		}
		if gone && e.store.Active(agentOf[op]) || !gone && !e.store.Active(agentOf[op]) {
			t.Errorf("%s: token active = %v", op, !gone)
		}
		if gone != slices.Contains(e.eng.forgot, ids[op]) {
			t.Errorf("%s: engine files forgotten = %v", op, !gone)
		}
	}

	// The op of a dropped record is free: its repeat is a new start.
	e.s.Limits.StartsPerHour = 10
	e.approveAll(t)
	out, err := e.call(e.owner, "start", e.startArgs("stopped"))
	if err != nil || out["session"] == ids["stopped"] || out["state"] != "running" {
		t.Fatalf("repeat of a forgotten op = %v, %v", out, err)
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

func TestSessionsStartWithoutScopesIsRefusedBeforeApproval(t *testing.T) {
	e := newSessionsEnv(t)
	e.hub.Approvals.Timeout = 20 * time.Millisecond // nobody decides: asking would time out
	for _, scopes := range []any{nil, []string{}} {
		args := e.startArgs("op1")
		args["scopes"] = scopes
		if _, err := e.call(e.owner, "start", args); err == nil || errors.Is(err, hub.ErrTimeout) || !strings.Contains(err.Error(), "scopes") {
			t.Fatalf("start with scopes %v = %v, want a refusal naming scopes before approval", scopes, err)
		}
	}
	if e.eng.starts != 0 || len(e.store.Snapshot().Sessions) != 0 || len(e.store.Snapshot().Agents) != 1 {
		t.Fatal("a refused start must leave no session and no token")
	}
}

func TestSessionsStartWithUncoveredScopesIsRefusedBeforeApproval(t *testing.T) {
	e := newSessionsEnv(t)
	e.hub.Approvals.Timeout = 20 * time.Millisecond   // nobody decides: asking would time out
	asked, unsubscribe := e.hub.Approvals.Subscribe() // signalled when a request is queued
	defer unsubscribe()
	child, _, err := e.store.AddChild(e.owner.ID, "c", sessionScopes, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Narrowing the owner leaves the child holding "chats" that no ancestor covers.
	if _, _, err := e.store.SetAgentScopes(e.owner.ID, []string{"sessions:*", "memory"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		caller vault.Agent
		scope  string
	}{{e.owner, "telegram"}, {child, "chats"}} {
		args := e.startArgs("op-" + c.scope)
		args["scopes"] = []string{c.scope}
		if _, err := e.call(c.caller, "start", args); err == nil || !strings.Contains(err.Error(), `"`+c.scope+`"`) {
			t.Fatalf("start by %s with %q = %v, want a refusal naming the scope", c.caller.Name, c.scope, err)
		}
		select {
		case <-asked:
			t.Fatalf("start by %s with %q asked for approval", c.caller.Name, c.scope)
		default:
		}
	}
	if e.eng.starts != 0 || len(e.store.Snapshot().Sessions) != 0 || len(e.store.Snapshot().Agents) != 2 {
		t.Fatal("a refused start must leave no session and no token")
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

func (e *sessionsEnv) started(t *testing.T) string {
	t.Helper()
	stop := e.approveAll(t)
	defer stop()
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	if err != nil {
		t.Fatal(err)
	}
	return out["session"].(string)
}

func sendArgs(id, key, text string) map[string]any {
	return map[string]any{"session": id, "key": key, "text": text}
}

func TestSessionsSendDeliversOnceByKey(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	out, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task"))
	if err != nil || out["input"] != "delivered" {
		t.Fatalf("send = %v, %v", out, err)
	}
	if out, err = e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err != nil || out["input"] != "delivered" || len(e.eng.inputs) != 1 {
		t.Fatalf("a repeat with the same key must return the outcome without typing again: %v, %v, inputs %v", out, err, e.eng.inputs)
	}
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "another task")); err == nil || !strings.Contains(err.Error(), "another text") {
		t.Fatalf("the same key with another text must conflict, got %v", err)
	}
}

func TestSessionsSendRefusalKeepsTheKeyFree(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	e.eng.inputErr = errors.New("session waits for an answer (permission prompt); nothing was typed")
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "waits for an answer") {
		t.Fatalf("send to a waiting session = %v", err)
	}
	e.eng.inputErr = nil
	if out, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err != nil || out["input"] != "delivered" {
		t.Fatalf("after a refusal the same key must be sent: %v, %v", out, err)
	}
}

func TestSessionsSendRefusedWhileTheSessionWaitsForApproval(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	rec, _ := e.s.find(func(r vault.Session) bool { return r.ID == id })
	agent, _ := e.store.ActiveAgent(rec.Agent)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.hub.Approve(ctx, agent, "idea", "execute_terminal_command", json.RawMessage(`{}`)) }()
	for len(e.hub.Approvals.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "user's decision") || len(e.eng.inputs) != 0 {
		t.Fatalf("send while the session's call waits for approval = %v, inputs %v", err, e.eng.inputs)
	}
}

func TestSessionsSendReachesOnlyOwnTree(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	stranger, _, err := e.store.AddAgentWithProjects("other", sessionScopes, []string{e.proj}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := e.s.find(func(r vault.Session) bool { return r.ID == id })
	own, _ := e.store.ActiveAgent(rec.Agent)
	for _, caller := range []vault.Agent{stranger, own} {
		if _, err := e.call(caller, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "among yours") {
			t.Fatalf("send by %s = %v", caller.Name, err)
		}
	}
	if len(e.eng.inputs) != 0 {
		t.Fatalf("input typed into a session the caller did not start: %v", e.eng.inputs)
	}
}

func TestSessionsSendToStoppedSessionIsRefused(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	e.eng.running[id] = false
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("send to a stopped session = %v", err)
	}
}

func TestSessionsSendAfterUnknownOutcomeWaitsForTheOwner(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	e.eng.inputErr = errors.Join(vault.ErrUnknownOutcome, errors.New("no confirmation"))
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); !errors.Is(err, vault.ErrUnknownOutcome) {
		t.Fatalf("send = %v, want unknown outcome", err)
	}
	e.eng.inputErr = nil
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("a repeat with the same key must report the unknown outcome, got %v", err)
	}
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "send", sendArgs(id, "k2", "next task")); !errors.Is(err, hub.ErrTimeout) {
		t.Fatalf("a new key after an unknown outcome must wait for the owner, got %v", err)
	}
	if len(e.eng.inputs) != 1 {
		t.Fatalf("typed again without the owner: %v", e.eng.inputs)
	}
	e.approveAll(t)
	if out, err := e.call(e.owner, "send", sendArgs(id, "k3", "next task")); err != nil || out["input"] != "delivered" {
		t.Fatalf("send the owner approved = %v, %v", out, err)
	}
}

func TestSessionsRestartMarksAnUnfinishedInputUnknown(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	if _, err := e.s.update(id, func(r *vault.Session) {
		r.Inputs = append(r.Inputs, vault.SessionInput{Key: "k1", Owner: e.owner.ID, Outcome: "sending"})
	}); err != nil {
		t.Fatal(err)
	}
	e.open(t)
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "send", sendArgs(id, "k2", "next task")); !errors.Is(err, hub.ErrTimeout) || len(e.eng.inputs) != 0 {
		t.Fatalf("send after a restart mid-input = %v, inputs %v", err, e.eng.inputs)
	}
	if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "")); err == nil {
		t.Fatal("empty text accepted")
	}
	rec, _ := e.s.find(func(r vault.Session) bool { return r.ID == id })
	if p := rec.Inputs[0]; p.Outcome != "unknown" || !strings.Contains(p.Error, "stopped while typing") {
		t.Fatalf("input after restart = %+v", p)
	}
}

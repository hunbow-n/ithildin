package builtin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Replays of what a client sees when a call's answer is lost, the daemon
// restarts or the route goes away (#149). The engine is the fake one: no
// accounts and no network. docs/OFFICE.md → Checking an outcome.

func (e *sessionsEnv) rec(t *testing.T, id string) vault.Session {
	t.Helper()
	r, ok := e.s.find(func(r vault.Session) bool { return r.ID == id })
	if !ok {
		t.Fatalf("no session %s", id)
	}
	return r
}

func TestReplayTwoSessionsKeepTheirOwnState(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	e.eng.gate = make(chan struct{})
	outs := make(chan map[string]any, 2)
	for _, op := range []string{"op1", "op2"} {
		go func() {
			out, err := e.call(e.owner, "start", e.startArgs(op))
			if err != nil {
				t.Error(err)
			}
			outs <- out
		}()
	}
	for !e.s.busyKey(e.owner.ID+"\x00op1") || !e.s.busyKey(e.owner.ID+"\x00op2") {
		time.Sleep(time.Millisecond)
	}
	close(e.eng.gate) // both starts are in the engine at once
	a, b := <-outs, <-outs
	if a["session"] == b["session"] || a["agent"] == b["agent"] || a["engine_id"] == b["engine_id"] {
		t.Fatalf("two starts share a record: %v, %v", a, b)
	}
	ida, idb := a["session"].(string), b["session"].(string)

	if _, err := e.call(e.owner, "stop", map[string]any{"session": ida}); err != nil {
		t.Fatal(err)
	}
	if e.rec(t, idb).State != "running" || !e.eng.running[idb] {
		t.Fatal("stopping one session touched the other")
	}

	// A's token cannot put a prompt on B's conversation.
	e.eng.runs = map[string]string{ida: "run-a", idb: "run-b"}
	agentA, _ := e.store.ActiveAgent(a["agent"].(string))
	if _, err := e.s.Permission(context.Background(), agentA, Prompt{Run: "run-b", Tool: "Bash", Input: bash}); err == nil || len(e.hub.Approvals.List()) != 0 {
		t.Fatalf("a prompt naming another session's conversation = %v", err)
	}
}

func TestReplayResumeRetryAfterALostAnswer(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	stop := e.approveAll(t)
	if _, err := e.call(e.owner, "stop", map[string]any{"session": id}); err != nil {
		t.Fatal(err)
	}
	e.eng.resumeErr = errors.Join(vault.ErrUnknownOutcome, errors.New("no confirmation"))
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id, "prompt": "go on"}); !errors.Is(err, vault.ErrUnknownOutcome) {
		t.Fatalf("resume = %v, want unknown outcome", err)
	}
	stop()
	if r := e.rec(t, id); r.State != "unknown" {
		t.Fatalf("state after an unknown resume = %q", r.State)
	}
	e.eng.resumeErr = nil

	// It did not run: the retry waits for the owner instead of resuming again.
	e.eng.running[id] = false
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id, "prompt": "go on"}); !errors.Is(err, hub.ErrTimeout) || e.eng.resumes != 1 {
		t.Fatalf("a retry after an unknown resume = %v, resumes %d", err, e.eng.resumes)
	}

	// It did run: the retry returns the result without the engine.
	e.eng.running[id] = true
	if out, err := e.call(e.owner, "resume", map[string]any{"session": id}); err != nil || out["state"] != "running" || e.eng.resumes != 1 {
		t.Fatalf("a retry after the resume ran = %v, %v, resumes %d", out, err, e.eng.resumes)
	}
}

func TestReplayRestartMidResume(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)
	stop := e.approveAll(t)
	if _, err := e.call(e.owner, "stop", map[string]any{"session": id}); err != nil {
		t.Fatal(err)
	}
	var during string
	e.eng.onResume = func() { during = e.rec(t, id).State }
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err != nil {
		t.Fatal(err)
	}
	stop()
	if during != "resuming" {
		t.Fatalf("while the engine resumes the record says %q", during)
	}

	// The daemon stops while the engine resumes.
	if _, err := e.s.update(id, func(r *vault.Session) { r.State = "resuming" }); err != nil {
		t.Fatal(err)
	}
	e.open(t)
	if r := e.rec(t, id); r.State != "unknown" || !strings.Contains(r.Error, "resuming") {
		t.Fatalf("after a restart mid-resume = %q, %q", r.State, r.Error)
	}
	e.eng.running[id] = false
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); !errors.Is(err, hub.ErrTimeout) || e.eng.resumes != 1 {
		t.Fatalf("resume after a restart mid-resume = %v, resumes %d", err, e.eng.resumes)
	}
}

func TestReplayRestartWithALiveOrALostSession(t *testing.T) {
	e := newSessionsEnv(t)
	id := e.started(t)

	// A Claude --bg session outlives the daemon.
	e.open(t)
	if out, err := e.call(e.owner, "resume", map[string]any{"session": id}); err != nil || out["state"] != "running" || e.eng.resumes != 0 {
		t.Fatalf("resume of a session that survived the restart = %v, %v, resumes %d", out, err, e.eng.resumes)
	}
	if out, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err != nil || out["input"] != "delivered" {
		t.Fatalf("send after the restart = %v, %v", out, err)
	}

	// The engine lost the session while the daemon was down.
	e.open(t)
	e.eng.running[id] = false
	if _, err := e.call(e.owner, "send", sendArgs(id, "k2", "next task")); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("send to a lost session = %v", err)
	}
	e.eng.resumeErr = errors.New("Claude Code no longer lists session eng-" + id)
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err == nil || !strings.Contains(err.Error(), "no longer lists") {
		t.Fatalf("resume of a lost session = %v", err)
	}
	if r := e.rec(t, id); r.State != "stopped" || !strings.Contains(r.Error, "no longer lists") || len(r.Inputs) != 1 {
		t.Fatalf("a lost session = %q, %q, inputs %d", r.State, r.Error, len(r.Inputs))
	}
}

func TestReplayUnknownStartIsFoundByTheEngine(t *testing.T) {
	e := newSessionsEnv(t)
	stop := e.approveAll(t)
	e.eng.startErr = errors.Join(vault.ErrUnknownOutcome, errors.New("claude printed no session id"))
	out, err := e.call(e.owner, "start", e.startArgs("op1"))
	stop()
	if err != nil || out["state"] != "unknown" {
		t.Fatalf("start = %v, %v", out, err)
	}
	id := out["session"].(string)

	// The engine lists nothing under the session's name: still unknown.
	if _, err := e.call(e.owner, "stop", map[string]any{"session": id}); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("stop of an unknown start the engine does not list = %v", err)
	}

	// It started after all: the next action finds it and may stop it.
	e.eng.listed = map[string]string{id: "eng-late"}
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); !errors.Is(err, hub.ErrTimeout) || e.eng.resumes != 0 {
		t.Fatalf("resume of a found unknown start must wait for the owner = %v, resumes %d", err, e.eng.resumes)
	}
	if r := e.rec(t, id); r.EngineID != "eng-late" || r.State != "unknown" {
		t.Fatalf("found unknown start = %q, %q", r.EngineID, r.State)
	}
	e.eng.running[id] = true
	if out, err := e.call(e.owner, "stop", map[string]any{"session": id}); err != nil || out["state"] != "stopped" || e.eng.running[id] {
		t.Fatalf("stop of a found session = %v, %v", out, err)
	}
	if e.eng.starts != 1 {
		t.Fatalf("an unknown start was started again: %d", e.eng.starts)
	}
}

func TestReplayPromptOfALostCallbackCannotBeAnswered(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.s.Permission(ctx, agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash})
		done <- err
	}()
	for len(e.hub.Approvals.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	old := e.hub.Approvals.List()[0].ID
	cancel() // the hook's connection is gone: the process died or the daemon restarted
	if err := <-done; err == nil {
		t.Fatal("a prompt whose callback was lost was allowed")
	}
	if e.hub.Approvals.Decide(old, true) {
		t.Fatal("a decision reached a prompt whose callback was lost")
	}

	// The next run of the session has another conversation: the old one is refused.
	e.eng.run = "run-2"
	if _, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash}); err == nil || len(e.hub.Approvals.List()) != 0 {
		t.Fatalf("a prompt of the old run = %v", err)
	}
}

// Route failures as Tunlock reports them (#151): the network itself is
// checked by the live run of #151.
func TestReplayProtectedSessionWithoutItsRoute(t *testing.T) {
	for name, routeErr := range map[string]error{
		"protection off":  errors.New("tunlock run: protection is off"),
		"route lost":      errors.New("tunlock run: exit not verified"),
		"config switched": errors.New(`Tunlock runs another configuration than Claude profile "work"; switch the profile in Ithildin first`),
	} {
		t.Run(name, func(t *testing.T) {
			e := newSessionsEnv(t)
			stop := e.approveAll(t)
			args := e.startArgs("op1")
			args["protected"] = true
			out, err := e.call(e.owner, "start", args)
			if err != nil {
				t.Fatal(err)
			}
			id := out["session"].(string)

			// Input refused before typing: nothing to retry, the key stays free.
			e.eng.inputErr = routeErr
			if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || len(e.rec(t, id).Inputs) != 0 {
				t.Fatalf("send without the route = %v, inputs %v", err, e.rec(t, id).Inputs)
			}
			// The route went away mid-input: the outcome is unknown and stays visible.
			e.eng.inputErr = errors.Join(vault.ErrUnknownOutcome, routeErr)
			if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); !errors.Is(err, vault.ErrUnknownOutcome) {
				t.Fatalf("send that lost the route = %v", err)
			}
			e.eng.inputErr = nil
			if _, err := e.call(e.owner, "send", sendArgs(id, "k1", "next task")); err == nil || !strings.Contains(err.Error(), "unknown outcome") {
				t.Fatalf("a retry after the route was lost = %v", err)
			}

			if _, err := e.call(e.owner, "stop", map[string]any{"session": id}); err != nil {
				t.Fatal(err)
			}
			stop()
			e.open(t)
			e.approveAll(t)
			if !e.rec(t, id).Protected {
				t.Fatal("a restart dropped the protection")
			}
			e.eng.resumeErr = routeErr
			if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err == nil || e.eng.running[id] {
				t.Fatalf("resume without the route = %v", err)
			}
			if r := e.rec(t, id); r.State != "stopped" || len(e.eng.tokens) != 1 {
				t.Fatalf("after a refused resume = %q, engine calls %d", r.State, len(e.eng.tokens))
			}
		})
	}
}

// A running protected session whose hold ended (#151) is not returned as
// running: the caller has to stop it and resume it explicitly.
func TestReplayRunningProtectedSessionLostItsHold(t *testing.T) {
	e := newSessionsEnv(t)
	e.approveAll(t)
	args := e.startArgs("op1")
	args["protected"] = true
	out, err := e.call(e.owner, "start", args)
	if err != nil {
		t.Fatal(err)
	}
	id := out["session"].(string)
	e.eng.routeErr = errors.New("session is not held by Tunlock")
	if _, err := e.call(e.owner, "resume", map[string]any{"session": id}); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("resume of an unheld running session = %v", err)
	}
	if len(e.eng.tokens) != 1 {
		t.Fatalf("the engine was asked to resume: %d calls", len(e.eng.tokens))
	}
}

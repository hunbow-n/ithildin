package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// promptSession adds a session Ithildin started and returns its token's
// agent. Its scopes reach no server: a prompt needs none.
func (e *sessionsEnv) promptSession(t *testing.T, protected bool) vault.Agent {
	t.Helper()
	child, _, err := e.store.AddChild(e.owner.ID, "s-1", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.Update(func(st *vault.State) error {
		st.Sessions = append(st.Sessions, vault.Session{ID: "s1", Owner: e.owner.ID, Agent: child.ID, Engine: "claude",
			EngineID: "ab12cd34", State: stateRunning, Protected: protected})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.eng.run = "run-1"
	return child
}

// decideNext waits for the next queued call and decides it.
func (e *sessionsEnv) decideNext(t *testing.T, allow bool) <-chan hub.Pending {
	ch := make(chan hub.Pending, 1)
	go func() {
		for range 1000 {
			if l := e.hub.Approvals.List(); len(l) > 0 {
				ch <- l[0]
				e.hub.Approvals.Decide(l[0].ID, allow)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		close(ch)
	}()
	return ch
}

var bash = json.RawMessage(`{"command":"rm -rf build","description":"Clean"}`)

func TestPermissionGoesThroughTheQueue(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	seen := e.decideNext(t, true)
	updated, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash})
	if err != nil || updated != nil {
		t.Fatalf("allowed = %s, %v; the engine must run its own input", updated, err)
	}
	p := <-seen
	if p.Session != "claude:run-1" || p.Server != "claude" || p.Tool != "Bash" || !strings.Contains(p.Args, "rm -rf build") || p.AgentID() != agent.ID {
		t.Fatalf("queued = %+v", p)
	}

	e.decideNext(t, false)
	if _, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash}); !errors.Is(err, hub.ErrDenied) {
		t.Fatalf("denied = %v", err)
	}
}

func TestPermissionWithoutDecisionDenies(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	e.hub.Approvals.Timeout = 20 * time.Millisecond
	if _, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash}); !errors.Is(err, hub.ErrTimeout) {
		t.Fatalf("no decision = %v", err)
	}
}

func TestPermissionRefusedBeforeTheQueue(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	for name, c := range map[string]struct {
		agent vault.Agent
		p     Prompt
	}{
		"another session's conversation": {agent, Prompt{Run: "run-2", Tool: "Bash", Input: bash}},
		"a token of no session":          {e.owner, Prompt{Run: "run-1", Tool: "Bash", Input: bash}},
		"a question without questions":   {agent, Prompt{Run: "run-1", Tool: "AskUserQuestion", Input: json.RawMessage(`{"questions":[]}`)}},
		"a question asked twice": {agent, Prompt{Run: "run-1", Tool: "AskUserQuestion",
			Input: json.RawMessage(`{"questions":[{"question":"Q?","options":[]},{"question":"Q?","options":[]}]}`)}},
	} {
		if _, err := e.s.Permission(context.Background(), c.agent, c.p); err == nil {
			t.Errorf("%s was allowed", name)
		}
		if n := len(e.hub.Approvals.List()); n != 0 {
			t.Fatalf("%s reached the queue (%d)", name, n)
		}
	}
}

func TestPermissionQuestionGetsTheAnswers(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	go func() {
		for range 1000 {
			if l := e.hub.Approvals.List(); len(l) > 0 {
				if len(l[0].Questions) != 1 || l[0].Questions[0].Options[1].Label != "Red" {
					t.Errorf("queued = %+v", l[0])
				}
				if err := e.hub.Approvals.Answer(l[0].ID, []hub.Reply{{Options: []int{1}}}); err != nil {
					t.Error(err)
				}
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	in := json.RawMessage(`{"questions":[{"question":"Which color?","header":"Color","multiSelect":false,"options":[{"label":"Blue"},{"label":"Red"}]}]}`)
	updated, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "AskUserQuestion", Input: in})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Questions json.RawMessage   `json:"questions"`
		Answers   map[string]string `json:"answers"`
	}
	if err := json.Unmarshal(updated, &got); err != nil || got.Answers["Which color?"] != "Red" || !strings.Contains(string(got.Questions), `"header":"Color"`) {
		t.Fatalf("updatedInput = %s, %v", updated, err)
	}
}

func TestPermissionExitPlanModeGetsItsInputBack(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	e.decideNext(t, true)
	in := json.RawMessage(`{"plan":"1. build"}`)
	if updated, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "ExitPlanMode", Input: in}); err != nil || string(updated) != string(in) {
		t.Fatalf("ExitPlanMode = %s, %v", updated, err)
	}
}

func TestPermissionProtectedAllowChecksTheRoute(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, true)
	e.eng.routeErr = errors.New("Tunlock is off")
	e.decideNext(t, true)
	if _, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash}); err == nil || !strings.Contains(err.Error(), "Tunlock is off") {
		t.Fatalf("allow without a route = %v", err)
	}
}

func TestPermissionRevokedTokenDenies(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	// Revoked after the hook authenticated: the allow must not count.
	if _, err := e.store.RevokeAgent(agent.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.decideNext(t, true)
	if _, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash}); !errors.Is(err, hub.ErrRevoked) {
		t.Fatalf("allow on a revoked token = %v", err)
	}
}

func TestPermissionAnsweredInTheSessionLeavesTheQueue(t *testing.T) {
	e := newSessionsEnv(t)
	agent := e.promptSession(t, false)
	old := promptPoll
	promptPoll = 5 * time.Millisecond
	t.Cleanup(func() { promptPoll = old })
	done := make(chan error, 1)
	go func() {
		_, err := e.s.Permission(context.Background(), agent, Prompt{Run: "run-1", Tool: "Bash", Input: bash})
		done <- err
	}()
	for len(e.hub.Approvals.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // the call stays while the engine waits
	if len(e.hub.Approvals.List()) != 1 {
		t.Fatal("a prompt the engine waits on left the queue")
	}
	e.eng.answered.Store(true) // the owner pressed a key in claude attach
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "answered in the session") {
			t.Fatalf("answered elsewhere = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stale call stayed in the queue")
	}
	if n := len(e.hub.Approvals.List()); n != 0 {
		t.Fatalf("queue = %d", n)
	}
}

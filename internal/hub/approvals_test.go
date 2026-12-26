package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// waitQueued returns the id of the only pending call.
func waitQueued(t *testing.T, a *Approvals) string {
	t.Helper()
	for range 1000 {
		if l := a.List(); len(l) == 1 {
			return l[0].ID
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("call was not queued")
	return ""
}

func TestFirstDecisionWins(t *testing.T) {
	a := NewApprovals()
	done := make(chan error, 1)
	go func() { done <- a.Request(context.Background(), &Pending{Tool: "send"}) }()
	id := waitQueued(t, a)
	if !a.Decide(id, true) {
		t.Fatal("first decision refused")
	}
	if a.Decide(id, false) {
		t.Fatal("second decision accepted")
	}
	if err := <-done; err != nil {
		t.Fatalf("allowed call: %v", err)
	}
}

// A decision that lands as the call times out or is cancelled must either be
// refused or be the call's result: never "accepted" while the call fails.
func TestDecisionAtDeadlineIsHonoured(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		for i := range 300 {
			a := NewApprovals()
			a.Timeout = time.Hour
			ctx, stop := context.WithCancel(context.Background())
			if !cancel {
				a.Timeout = time.Duration(i%5) * 100 * time.Microsecond
			}
			done := make(chan error, 1)
			queued := make(chan string, 1)
			go func() { done <- a.Request(ctx, &Pending{Tool: "send"}) }()
			go func() {
				for {
					if l := a.List(); len(l) == 1 {
						queued <- l[0].ID
						return
					}
					select {
					case <-done:
						queued <- ""
						return
					default:
					}
				}
			}()
			id := <-queued
			if id == "" {
				stop()
				continue // timed out before it was seen; nothing to decide
			}
			if cancel {
				go stop()
			}
			accepted := a.Decide(id, true)
			err := <-done
			stop()
			if accepted && err != nil {
				t.Fatalf("cancel=%v: decision accepted but the call returned %v", cancel, err)
			}
			if !accepted && !errors.Is(err, ErrTimeout) && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel=%v: decision refused but the call returned %v", cancel, err)
			}
		}
	}
}

type approvalBuiltin struct{}

func (approvalBuiltin) Name() string { return "box" }
func (approvalBuiltin) Tools() []*mcp.Tool {
	return []*mcp.Tool{{Name: "send", InputSchema: &jsonschema.Schema{Type: "object"}}}
}
func (approvalBuiltin) NeedsApproval(tool string) bool { return true }
func (approvalBuiltin) Call(context.Context, vault.Agent, string, json.RawMessage) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{}, nil
}

// Claude Code's call id in _meta reaches the queued call: it ties the
// request to its session.
func TestApprovalKeepsToolUseID(t *testing.T) {
	h := newTestHub(t)
	h.AddBuiltin(approvalBuiltin{})
	agent, _, err := h.Store.AddAgent("claude", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := h.ServerFor(agent).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ToolName("box", "send"), Arguments: map[string]any{},
			Meta: mcp.Meta{"claudecode/toolUseId": "toolu_X"}})
		done <- err
	}()
	id := waitQueued(t, h.Approvals)
	if got := h.Approvals.List()[0].ToolUse; got != "toolu_X" {
		t.Errorf("ToolUse = %q", got)
	}
	h.Approvals.Decide(id, true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type unknownBuiltin struct{ approvalBuiltin }

func (unknownBuiltin) NeedsApproval(string) bool { return false }
func (unknownBuiltin) Call(context.Context, vault.Agent, string, json.RawMessage) (*mcp.CallToolResult, error) {
	return nil, fmt.Errorf("%w: no confirmation", vault.ErrUnknownOutcome)
}

func TestBuiltinUnknownOutcomeIsLoggedAsUnknown(t *testing.T) {
	h := newTestHub(t)
	audit, err := OpenAudit(filepath.Join(t.TempDir(), "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	h.Audit = audit
	agent, _, err := h.Store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.callBuiltin(context.Background(), agent, unknownBuiltin{}, "send", json.RawMessage(`{}`), ""); err != nil {
		t.Fatal(err)
	}
	if ev := audit.Recent(1); len(ev) != 1 || ev[0].Outcome != "unknown" || ev[0].Agent != "office" {
		t.Fatalf("logged %+v, want outcome unknown with the agent", ev)
	}
}

func TestQuestionIsAnsweredNotAllowed(t *testing.T) {
	a := NewApprovals()
	qs := []Question{
		{Question: "Which color?", Options: []Option{{Label: "Blue"}, {Label: "Red"}}},
		{Question: "Which parts?", MultiSelect: true, Options: []Option{{Label: "api"}, {Label: "app"}}},
	}
	done := make(chan *Pending, 1)
	go func() {
		p := &Pending{Tool: "AskUserQuestion", asks: qs}
		if err := a.Request(context.Background(), p); err != nil {
			t.Error(err)
		}
		done <- p
	}()
	id := waitQueued(t, a)
	if a.Decide(id, true) || !a.NeedsAnswer(id) {
		t.Fatal("a plain allow resolved a question")
	}
	for name, r := range map[string][]Reply{
		"one answer for two questions": {{Options: []int{0}}},
		"no option there":              {{Options: []int{2}}, {Options: []int{0}}},
		"two answers to a single":      {{Options: []int{0}, Text: "green"}, {Options: []int{0}}},
		"nothing chosen":               {{Options: []int{0}}, {Text: "  "}},
		"the same option twice":        {{Options: []int{0}}, {Options: []int{1, 1}}},
	} {
		if err := a.Answer(id, r); err == nil || errors.Is(err, ErrNotPending) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := a.Answer(id, []Reply{{Text: " Green "}, {Options: []int{1, 0}, Text: "docs"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Answer(id, []Reply{{Options: []int{0}}, {Options: []int{0}}}); !errors.Is(err, ErrNotPending) {
		t.Errorf("second answer = %v", err)
	}
	p := <-done
	if p.Answers["Which color?"] != "Green" || p.Answers["Which parts?"] != "app, api, docs" {
		t.Errorf("answers = %v", p.Answers)
	}
}

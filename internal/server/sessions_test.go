package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestMarkApprovals(t *testing.T) {
	e := setup(t)
	e.d.rebuildMasker() // setup stores the vault secret after New
	ss := []chats.Session{
		{ID: "claude", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "codex", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "paused", State: "paused", Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "asks", State: "waiting", Activity: chats.ActUser, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "other", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue_note"},
	}
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	args := `{"token":"upstream-secret-123","body":"` + strings.Repeat("я", 2000) + `"}`
	if e.d.Hub.Redact == nil {
		t.Fatal("hub previews are not masked")
	}
	got := markApprovals(ss, []hub.Pending{{ID: "p1", Agent: "office/e1", Server: "gitlab", Tool: "create_issue", Args: e.d.Hub.Redact(args), Created: created}},
		5*time.Minute, func(id, session string) {})
	s := got[0]
	if s.State != "waiting" || s.Activity != chats.ActApproval || s.Approval != "p1" || s.Request == nil {
		t.Fatalf("first match = %+v", s)
	}
	r := s.Request
	if r.ID != "p1" || r.Agent != "office/e1" || r.Server != "gitlab" || r.Tool != "create_issue" || !r.Created.Equal(created) ||
		!r.Expires.Equal(created.Add(5*time.Minute)) || r.OpenURL != "ithildin://approval/p1" {
		t.Errorf("request = %+v", r)
	}
	if strings.Contains(r.Args, "upstream-secret-123") || !strings.HasPrefix(r.Args, `{"token":"`) {
		t.Errorf("vault secret not masked: %.80s", r.Args)
	}
	if n := len([]rune(r.Args)); n != argsPreview+1 || !strings.HasSuffix(r.Args, "…") {
		t.Errorf("args not shortened: %d runes", n)
	}
	for _, s := range got[1:] {
		if s.Approval != "" || s.Request != nil {
			t.Errorf("one pending call marked twice or wrongly: %+v", s)
		}
	}
}

// A session whose call went to the background keeps its mark: Claude Code
// moves on to the next tool while the request still waits.
func TestMarkApprovalsSticky(t *testing.T) {
	a := hub.NewApprovals()
	done := make(chan error, 1)
	go func() { done <- a.Request(context.Background(), &hub.Pending{Server: "gitlab", Tool: "create_issue"}) }()
	for len(a.List()) == 0 {
		time.Sleep(time.Millisecond)
	}
	running := []chats.Session{
		{Source: "claude", ID: "a", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
	}
	first := markApprovals(running, a.List(), time.Minute, a.Bind)[0]
	if first.Request == nil {
		t.Fatalf("not matched: %+v", first)
	}
	if got := a.List()[0].Session; got != "claude:a" {
		t.Fatalf("session = %q", got)
	}
	movedOn := []chats.Session{
		{Source: "claude", ID: "b", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
		{Source: "claude", ID: "a", State: "working", Activity: chats.ActTool, Tool: "Bash"},
	}
	got := markApprovals(movedOn, a.List(), time.Minute, a.Bind)
	if got[0].Request != nil {
		t.Errorf("another session took the request: %+v", got[0])
	}
	if s := got[1]; s.State != "waiting" || s.Activity != chats.ActApproval || s.Request == nil || s.Request.ID != first.Request.ID {
		t.Errorf("mark lost after the tool changed: %+v", s)
	}
	a.Decide(first.Request.ID, true)
	<-done
}

// Two sessions call the same tool: each gets the request whose tool_use id
// is in its transcript, a subagent's included, whatever the order.
func TestMarkApprovalsToolUse(t *testing.T) {
	dir := t.TempDir()
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ta, tb := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	write(ta, `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_A","name":"mcp__ithildin__gitlab__create_issue"}]}}`+"\n")
	write(tb, `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_task","name":"Task"}]}}`+"\n")
	write(filepath.Join(dir, "b", "subagents", "agent-x.jsonl"), `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_B","name":"mcp__ithildin__gitlab__create_issue"}]}}`+"\n")
	tool := "mcp__ithildin__gitlab__create_issue"
	ss := []chats.Session{
		{Source: "claude", ID: "a", State: "working", Activity: chats.ActTool, Tool: tool, Transcript: ta},
		{Source: "claude", ID: "b", State: "working", Activity: chats.ActTool, Tool: "Task", Transcript: tb},
	}
	now := time.Now()
	pending := []hub.Pending{
		{ID: "pB", Server: "gitlab", Tool: "create_issue", ToolUse: "toolu_B", Created: now},
		{ID: "pA", Server: "gitlab", Tool: "create_issue", ToolUse: "toolu_A", Created: now.Add(time.Second)},
	}
	bound := map[string]string{}
	got := markApprovals(ss, pending, time.Minute, func(id, session string) { bound[id] = session })
	if got[0].Approval != "pA" || got[1].Approval != "pB" {
		t.Errorf("approvals = %q, %q", got[0].Approval, got[1].Approval)
	}
	if bound["pA"] != "claude:a" || bound["pB"] != "claude:b" {
		t.Errorf("bound = %v", bound)
	}
}

func TestMarkAgentsNamesSessionsStartedThroughIthildin(t *testing.T) {
	e := setup(t)
	office, _, err := e.d.Store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := e.d.Store.AddChild(office.ID, "s-ab", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.Update(func(st *vault.State) error {
		st.Sessions = append(st.Sessions, vault.Session{ID: "ab", Owner: office.ID, Agent: child.ID, Engine: "claude", Profile: "work"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ss := e.d.markAgents([]chats.Session{
		{Source: "claude", ID: "after-clear", Profile: "work", Name: agents.ClaudeSessionName("ab")},
		{Source: "claude", ID: "other-account", Profile: "home", Name: agents.ClaudeSessionName("ab")},
		{Source: "claude", ID: "the-owner's", Profile: "work"},
	})
	if ss[0].Agent != "office/s-ab" || ss[1].Agent != "" || ss[2].Agent != "" {
		t.Fatalf("agents = %q, %q, %q", ss[0].Agent, ss[1].Agent, ss[2].Agent)
	}
}

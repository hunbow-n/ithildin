package server

import (
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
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
	got := markApprovals(ss, []hub.Pending{{ID: "p1", Server: "gitlab", Tool: "create_issue", Args: e.d.Hub.Redact(args), Created: created}},
		5*time.Minute)
	s := got[0]
	if s.State != "waiting" || s.Activity != chats.ActApproval || s.Approval != "p1" || s.Request == nil {
		t.Fatalf("first match = %+v", s)
	}
	r := s.Request
	if r.ID != "p1" || r.Server != "gitlab" || r.Tool != "create_issue" || !r.Created.Equal(created) ||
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

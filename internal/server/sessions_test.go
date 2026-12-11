package server

import (
	"testing"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
)

func TestMarkApprovals(t *testing.T) {
	ss := []chats.Session{
		{ID: "claude", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "codex", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "paused", State: "paused", Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "asks", State: "waiting", Activity: chats.ActUser, Tool: "mcp__ithildin__gitlab__create_issue"},
		{ID: "other", State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__gitlab__create_issue_note"},
	}
	got := markApprovals(ss, []hub.Pending{{ID: "p1", Server: "gitlab", Tool: "create_issue"}})
	if s := got[0]; s.State != "waiting" || s.Activity != chats.ActApproval || s.Approval != "p1" {
		t.Errorf("first match = %+v", s)
	}
	for _, s := range got[1:] {
		if s.Approval != "" {
			t.Errorf("one pending call marked twice or wrongly: %+v", s)
		}
	}
}

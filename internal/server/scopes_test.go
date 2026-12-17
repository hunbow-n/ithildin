package server

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestScopesAPIAndMCPFiltering(t *testing.T) {
	e := setup(t)
	a, tok, err := e.d.Store.AddAgent("claude", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Validation errors.
	for _, bad := range [][]string{{}, {"-*"}, {"-"}, {"-fake:"}} {
		if code := e.api(t, "PUT", "/api/agents/"+a.ID+"/scopes", map[string]any{"scopes": bad}, nil); code != 400 {
			t.Fatalf("PUT scopes %v = %d, want 400", bad, code)
		}
	}
	if code := e.api(t, "PUT", "/api/agents/does-not-exist/scopes", map[string]any{"scopes": []string{"*"}}, nil); code != 404 {
		t.Fatalf("missing agent = %d, want 404", code)
	}

	// Deny one tool: disappears from tools/list and cannot be called via tools/call.
	var updated vault.Agent
	if code := e.api(t, "PUT", "/api/agents/"+a.ID+"/scopes", map[string]any{"scopes": []string{"*", "-fake:send_message"}}, &updated); code != 200 {
		t.Fatalf("PUT scopes = %d", code)
	}
	if !slices.Equal(updated.Scopes, []string{"*", "-fake:send_message"}) {
		t.Fatalf("updated scopes = %v", updated.Scopes)
	}

	c := e.client(t, tok)
	list, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	if slices.Contains(names, "fake__send_message") {
		t.Fatalf("denied tool still in tools/list: %v", names)
	}
	if !slices.Contains(names, "fake__search") {
		t.Fatalf("allowed tool missing from tools/list: %v", names)
	}
	if res, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}}); err == nil && !res.IsError {
		t.Fatalf("denied tool call succeeded: %+v", res)
	}
	if res, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__search", Arguments: map[string]any{"q": "hi"}}); err != nil || res.IsError {
		t.Fatalf("allowed tool call failed: %v %+v", err, res)
	}

	// Deny whole server and proxy.
	if code := e.api(t, "PUT", "/api/agents/"+a.ID+"/scopes", map[string]any{"scopes": []string{"*", "-fake", "-proxy"}}, nil); code != 200 {
		t.Fatalf("PUT server deny = %d", code)
	}
	list2, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range list2.Tools {
		if strings.HasPrefix(tl.Name, "fake__") {
			t.Fatalf("denied server tool still in tools/list: %s", tl.Name)
		}
	}
	if res, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__search", Arguments: map[string]any{"q": "hi"}}); err == nil && !res.IsError {
		t.Fatalf("call to denied server succeeded: %+v", res)
	}

	// Proxy endpoint respects -proxy.
	req, _ := http.NewRequest("POST", e.srv.URL+"/anthropic/"+tok+"/v1/messages", strings.NewReader("{}"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("proxy with -proxy status = %d, want 401", resp.StatusCode)
	}

	// Audit log recorded actor, before, after.
	var events []hub.Event
	if code := e.api(t, "GET", "/api/activity?n=50", nil, &events); code != 200 {
		t.Fatalf("GET activity = %d", code)
	}
	found := false
	for _, ev := range events {
		if ev.Kind == "system" && ev.Tool == "agent.scopes" && ev.Agent == "claude" &&
			ev.Actor == "admin" && slices.Equal(ev.Before, []string{"*"}) &&
			slices.Equal(ev.After, []string{"*", "-fake:send_message"}) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("audit event for agent.scopes not found in %+v", events)
	}
}

func TestParentDenyCancelsChildPendingApproval(t *testing.T) {
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	parent, _, err := e.d.Store.AddAgent("office", []string{"*", "ithil:issue_agent"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, childTok, err := e.d.Store.AddChild(parent.ID, "worker", []string{"fake"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Child cannot be widened beyond parent via API.
	if code := e.api(t, "PUT", "/api/agents/"+child.ID+"/scopes", map[string]any{"scopes": []string{"*", "ithil:revoke_agent"}}, nil); code != 400 {
		t.Fatalf("widening child = %d, want 400", code)
	}

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := e.client(t, childTok).CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "fake__send_message",
			Arguments: map[string]any{"q": "hi"},
		})
		done <- res
	}()

	// Wait until the call is queued for approval.
	deadline := time.Now().Add(5 * time.Second)
	for len(e.d.Hub.Approvals.List()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("call did not enter approval queue")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Narrow parent to deny fake -> child's pending approval must be denied immediately.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/scopes", map[string]any{"scopes": []string{"*", "-fake", "ithil:issue_agent"}}, nil); code != 200 {
		t.Fatalf("narrow parent = %d", code)
	}

	select {
	case res := <-done:
		if res == nil || !res.IsError {
			t.Fatalf("expected error result after parent deny, got %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("child pending call was not cancelled after parent deny")
	}
	if pending := e.d.Hub.Approvals.List(); len(pending) != 0 {
		t.Fatalf("pending approvals left after parent deny: %+v", pending)
	}
}

func TestEventsStreamRevokesApprovalsWhileKeepingChatsActive(t *testing.T) {
	t.Setenv("ITHIL_CHATS_HOME", t.TempDir())
	oldStep := eventStep
	eventStep = 30 * time.Millisecond
	t.Cleanup(func() { eventStep = oldStep })

	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	office, tok, _ := e.d.Store.AddAgent("office", []string{"chats", "fake", "ithil:agent_approvals"}, 0)
	_, childTok, err := e.d.Store.AddChild(office.ID, "e1", []string{"fake"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	approvalsCh := make(chan string, 8)
	closedCh := make(chan struct{})
	go func() {
		defer close(closedCh)
		sc := bufio.NewScanner(resp.Body)
		kind := ""
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				kind = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok && kind == "approvals" {
				approvalsCh <- v
			}
		}
	}()

	select {
	case v := <-approvalsCh:
		if v != "[]" {
			t.Fatalf("first approvals = %s", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing initial approvals event")
	}

	// Revoke ithil:agent_approvals while keeping chats:active.
	if code := e.api(t, "PUT", "/api/agents/"+office.ID+"/scopes", map[string]any{"scopes": []string{"chats", "fake", "-ithil:agent_approvals"}}, nil); code != 200 {
		t.Fatalf("revoke agent_approvals = %d", code)
	}

	// Trigger a pending approval from child.
	go func() {
		_, _ = e.client(t, childTok).CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(e.d.Hub.Approvals.List()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("child call did not queue")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stream must stay open (chats:active still allowed) and must NOT emit approvals.
	select {
	case v := <-approvalsCh:
		t.Fatalf("received approvals event after revoking ithil:agent_approvals: %s", v)
	case <-closedCh:
		t.Fatal("SSE stream closed even though chats:active is still allowed")
	case <-time.After(150 * time.Millisecond):
	}

	// Deny the pending call to clean up.
	for _, p := range e.d.Hub.Approvals.List() {
		e.d.Hub.Approvals.Decide(p.ID, false)
	}

	// Now deny chats:active -> SSE stream must close promptly.
	if code := e.api(t, "PUT", "/api/agents/"+office.ID+"/scopes", map[string]any{"scopes": []string{"chats", "fake", "-chats:active"}}, nil); code != 200 {
		t.Fatalf("revoke chats:active = %d", code)
	}
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE stream did not close after denying chats:active")
	}
}

func TestIntegrationReenablePreservesDenies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	// Make codex look installed by creating ~/.codex.
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}

	e := setup(t)
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("enable codex = %d", code)
	}
	if code := e.api(t, "PUT", "/api/agents/codex/scopes", map[string]any{"scopes": []string{"*", "-fake"}}, nil); code != 200 {
		t.Fatalf("deny fake on codex = %d", code)
	}

	// Re-enabling while already on must preserve denies.
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("re-enable codex = %d", code)
	}
	checkScopes := func(label string) {
		t.Helper()
		var agents []vault.Agent
		if code := e.api(t, "GET", "/api/agents", nil, &agents); code != 200 {
			t.Fatalf("%s GET agents = %d", label, code)
		}
		for _, ag := range agents {
			if ag.Name == "codex" {
				if !slices.Equal(ag.Scopes, []string{"*", "-fake"}) {
					t.Fatalf("%s codex scopes = %v, want [* -fake]", label, ag.Scopes)
				}
				return
			}
		}
		t.Fatalf("%s codex agent not found", label)
	}
	checkScopes("after re-connect")

	// Turning off and back on must also preserve denies.
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": false}, nil); code != 200 {
		t.Fatalf("disable codex = %d", code)
	}
	// PUT /api/settings with omitted integration_scopes must not wipe saved denies.
	if code := e.api(t, "PUT", "/api/settings", map[string]any{"tunlock_gate": "off"}, nil); code != 200 {
		t.Fatalf("PUT settings = %d", code)
	}
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("enable codex again = %d", code)
	}
	checkScopes("after disable+settings+enable")
}

func TestOldChildAlreadyAdvertisedMetadataBlockedAfterParentDeny(t *testing.T) {
	e := setup(t)
	parent, _, err := e.d.Store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, childTok, err := e.d.Store.AddChild(parent.ID, "worker", []string{"fake"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Child lists tools BEFORE parent deny (advertised metadata).
	c := e.client(t, childTok)
	listBefore, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	foundBefore := false
	for _, tl := range listBefore.Tools {
		if tl.Name == "fake__search" {
			foundBefore = true
		}
	}
	if !foundBefore {
		t.Fatal("fake__search missing before parent deny")
	}

	// Parent denies fake.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/scopes", map[string]any{"scopes": []string{"*", "-fake"}}, nil); code != 200 {
		t.Fatalf("parent deny = %d", code)
	}

	// Calling the already-advertised tool on the same client must fail.
	if res, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__search", Arguments: map[string]any{"q": "hi"}}); err == nil && !res.IsError {
		t.Fatalf("old child called already-advertised denied tool: %+v", res)
	}

	// tools/list also drops it.
	listAfter, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listAfter.Tools {
		if strings.HasPrefix(tl.Name, "fake__") {
			t.Fatalf("old child still sees %s after parent deny", tl.Name)
		}
	}
}

func TestEventsStreamChildRevokedByParentPolicyChange(t *testing.T) {
	t.Setenv("ITHIL_CHATS_HOME", t.TempDir())
	oldStep := eventStep
	eventStep = 30 * time.Millisecond
	t.Cleanup(func() { eventStep = oldStep })

	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	parent, _, err := e.d.Store.AddAgent("root", []string{"chats", "fake", "ithil:agent_approvals"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, childTok, err := e.d.Store.AddChild(parent.ID, "mid", []string{"chats:active", "fake", "ithil:agent_approvals"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, grandTok, err := e.d.Store.AddChild(child.ID, "leaf", []string{"fake"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+childTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })

	approvalsCh := make(chan string, 8)
	closedCh := make(chan struct{})
	go func() {
		defer close(closedCh)
		sc := bufio.NewScanner(resp.Body)
		kind := ""
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				kind = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok && kind == "approvals" {
				approvalsCh <- v
			}
		}
	}()

	select {
	case v := <-approvalsCh:
		if v != "[]" {
			t.Fatalf("initial approvals = %s", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing initial approvals event")
	}

	// Parent revokes ithil:agent_approvals while keeping chats.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/scopes", map[string]any{"scopes": []string{"chats", "fake", "-ithil:agent_approvals"}}, nil); code != 200 {
		t.Fatalf("parent revoke approvals = %d", code)
	}

	go func() {
		_, _ = e.client(t, grandTok).CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(e.d.Hub.Approvals.List()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("grandchild call did not queue")
		}
		time.Sleep(10 * time.Millisecond)
	}

	select {
	case v := <-approvalsCh:
		t.Fatalf("child SSE received approvals after parent revoked ithil:agent_approvals: %s", v)
	case <-closedCh:
		t.Fatal("child SSE closed while chats:active still allowed")
	case <-time.After(150 * time.Millisecond):
	}
	for _, p := range e.d.Hub.Approvals.List() {
		e.d.Hub.Approvals.Decide(p.ID, false)
	}

	// Parent revokes chats -> child SSE must close promptly.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/scopes", map[string]any{"scopes": []string{"fake", "-chats"}}, nil); code != 200 {
		t.Fatalf("parent revoke chats = %d", code)
	}
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("child SSE did not close after parent denied chats")
	}
}

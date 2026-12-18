package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func callToolText(t *testing.T, c *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s transport error: %v", name, err)
	}
	var out strings.Builder
	for _, ct := range res.Content {
		if tc, ok := ct.(*mcp.TextContent); ok {
			out.WriteString(tc.Text)
		}
	}
	return out.String(), res.IsError
}

func TestProjectScopedArchiveAndStatusIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)

	// Two fictional git projects (alpha and beta) plus a nested subdir and a worktree of alpha.
	alphaRoot := filepath.Join(home, "work", "alpha")
	alphaSub := filepath.Join(alphaRoot, "sub", "mod")
	alphaWT := filepath.Join(home, "work", "alpha-wt")
	betaRoot := filepath.Join(home, "work", "beta")
	for _, d := range []string{
		filepath.Join(alphaRoot, ".git", "worktrees", "alpha-wt"),
		alphaSub,
		alphaWT,
		filepath.Join(betaRoot, ".git"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wtGitDir := filepath.Join(alphaRoot, ".git", "worktrees", "alpha-wt")
	if err := os.WriteFile(filepath.Join(alphaWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	alphaKey := chats.NormalizePath(alphaRoot)
	betaKey := chats.NormalizePath(betaRoot)

	ctx := context.Background()
	longShared := "shared_payload_marker " + strings.Repeat("common_block_text ", 40)
	tAlpha := &chats.Thread{
		Source: "claude", SourceID: "thr-alpha", Title: "Alpha deployment checklist",
		Cwd: alphaSub, Created: 1000, Updated: 2000,
		Msgs: []chats.Message{
			{Seq: 1, Role: "user", Kind: chats.KindText, Time: 1000, Text: "alpha_only_keyword and common_topic"},
			{Seq: 2, Role: "assistant", Kind: chats.KindText, Time: 1500, Text: longShared},
		},
	}
	tBeta := &chats.Thread{
		Source: "codex", SourceID: "thr-beta", Title: "Beta secret roadmap",
		Cwd: betaRoot, Created: 1000, Updated: 3000,
		Msgs: []chats.Message{
			{Seq: 1, Role: "user", Kind: chats.KindText, Time: 1000, Text: "zephyr_beta_secret and common_topic"},
			{Seq: 2, Role: "assistant", Kind: chats.KindText, Time: 1500, Text: longShared},
		},
	}
	if err := e.d.Chats.Put(ctx, tAlpha, alphaKey, "alpha", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Chats.Put(ctx, tBeta, betaKey, "beta", nil); err != nil {
		t.Fatal(err)
	}
	storedAlpha, err := e.d.Chats.FindThread(ctx, "claude:thr-alpha")
	if err != nil {
		t.Fatal(err)
	}
	storedBeta, err := e.d.Chats.FindThread(ctx, "codex:thr-beta")
	if err != nil {
		t.Fatal(err)
	}

	// Create token restricted to alpha (passing worktree path -> must canonicalize to alphaKey).
	var created struct {
		Agent vault.Agent `json:"agent"`
		Token string      `json:"token"`
	}
	if code := e.api(t, "POST", "/api/agents", map[string]any{
		"name":     "helper-alpha",
		"scopes":   []string{"chats", "ithil:status"},
		"projects": []string{alphaWT},
	}, &created); code != 200 {
		t.Fatalf("POST /api/agents = %d", code)
	}
	if !slices.Equal(created.Agent.Projects, []string{alphaKey}) {
		t.Fatalf("canonical projects = %v, want [%s]", created.Agent.Projects, alphaKey)
	}
	cAlpha := e.client(t, created.Token)

	// Legacy unrestricted token sees both projects.
	_, legacyTok, err := e.d.Store.AddAgent("legacy", []string{"chats", "ithil:status"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cLegacy := e.client(t, legacyTok)

	// 1. chats__search: AND, OR (partial), title match, and foreign project parameter.
	out, isErr := callToolText(t, cAlpha, "chats__search", map[string]any{"query": "common_topic"})
	if isErr || strings.Contains(out, "Beta") || strings.Contains(out, "beta") || !strings.Contains(out, "Alpha") {
		t.Fatalf("search common_topic leaked or missed: isErr=%v out=%s", isErr, out)
	}
	out, isErr = callToolText(t, cAlpha, "chats__search", map[string]any{"query": "zephyr_beta_secret roadmap"})
	if isErr || !strings.Contains(out, `"count": 0`) || strings.Contains(out, "Beta") {
		t.Fatalf("search foreign query leaked: isErr=%v out=%s", isErr, out)
	}
	out, isErr = callToolText(t, cAlpha, "chats__search", map[string]any{"query": "common_topic", "project": "beta"})
	if isErr || !strings.Contains(out, `"count": 0`) {
		t.Fatalf("search with foreign project param = %s", out)
	}
	// Shared long text must still be found in alpha (and in beta for a beta token).
	out, isErr = callToolText(t, cAlpha, "chats__search", map[string]any{"query": "shared_payload_marker"})
	if isErr || !strings.Contains(out, `"count": 1`) || strings.Contains(out, "Beta") {
		t.Fatalf("search shared long text for alpha = %s", out)
	}

	// 2. chats__list_projects: only alpha.
	out, isErr = callToolText(t, cAlpha, "chats__list_projects", nil)
	if isErr || !strings.Contains(out, alphaKey) || strings.Contains(out, betaKey) || strings.Contains(out, "beta") {
		t.Fatalf("list_projects = %s", out)
	}

	// 3. chats__list_threads: only alpha; foreign project by name or ID returns identical "no project" error.
	out, isErr = callToolText(t, cAlpha, "chats__list_threads", nil)
	if isErr || !strings.Contains(out, "Alpha deployment") || strings.Contains(out, "Beta") {
		t.Fatalf("list_threads = %s", out)
	}
	errForeignName, isErr1 := callToolText(t, cAlpha, "chats__list_threads", map[string]any{"project": "beta"})
	errMissing, isErr2 := callToolText(t, cAlpha, "chats__list_threads", map[string]any{"project": "nonexistent"})
	if !isErr1 || !isErr2 || errForeignName != `no project "beta"` || errMissing != `no project "nonexistent"` {
		t.Fatalf("list_threads error oracle: foreign=%q(%v) missing=%q(%v)", errForeignName, isErr1, errMissing, isErr2)
	}
	errForeignID, isErr3 := callToolText(t, cAlpha, "chats__list_threads", map[string]any{"project": fmt.Sprint(storedBeta.ProjectID)})
	if !isErr3 || errForeignID != fmt.Sprintf("no project %q", fmt.Sprint(storedBeta.ProjectID)) {
		t.Fatalf("list_threads foreign project ID = %q (%v)", errForeignID, isErr3)
	}

	// 4. chats__get_thread (numeric ID, source:id, source_id, cursors around/from/to) & chats__resume.
	for _, ref := range []string{fmt.Sprint(storedBeta.ID), "codex:thr-beta", "thr-beta"} {
		for _, extra := range []map[string]any{
			{"thread": ref},
			{"thread": ref, "around": 1},
			{"thread": ref, "from": 1, "to": 2},
		} {
			msg, isErr := callToolText(t, cAlpha, "chats__get_thread", extra)
			if !isErr || msg != fmt.Sprintf("no thread %q", ref) {
				t.Fatalf("get_thread(%v) = %q (isErr=%v), want no thread", extra, msg, isErr)
			}
		}
		msg, isErr := callToolText(t, cAlpha, "chats__resume", map[string]any{"thread": ref})
		if !isErr || msg != fmt.Sprintf("no thread %q", ref) {
			t.Fatalf("resume(%q) = %q (isErr=%v), want no thread", ref, msg, isErr)
		}
	}
	// Allowed thread works.
	out, isErr = callToolText(t, cAlpha, "chats__get_thread", map[string]any{"thread": fmt.Sprint(storedAlpha.ID)})
	if isErr || !strings.Contains(out, "Alpha deployment") {
		t.Fatalf("get_thread alpha = %q (isErr=%v)", out, isErr)
	}

	// 5. chats__status & ithil__status: strictly scoped counts, no last_sync leak.
	out, isErr = callToolText(t, cAlpha, "chats__status", nil)
	if isErr {
		t.Fatalf("chats__status failed: %s", out)
	}
	var cstat map[string]any
	if err := json.Unmarshal([]byte(out), &cstat); err != nil {
		t.Fatal(err)
	}
	if _, hasSync := cstat["last_sync"]; hasSync {
		t.Fatalf("restricted chats__status leaked last_sync: %s", out)
	}
	arch := cstat["archive"].(map[string]any)
	if arch["projects"].(float64) != 1 || arch["threads"].(float64) != 1 {
		t.Fatalf("restricted archive stats = %+v, want 1 project / 1 thread", arch)
	}
	bySrc := arch["by_source"].(map[string]any)
	if _, hasCodex := bySrc["codex"]; hasCodex || bySrc["claude"].(float64) != 1 {
		t.Fatalf("restricted by_source leaked beta source: %+v", bySrc)
	}

	out, isErr = callToolText(t, cAlpha, "ithil__status", nil)
	if isErr {
		t.Fatalf("ithil__status failed: %s", out)
	}
	var istat map[string]any
	if err := json.Unmarshal([]byte(out), &istat); err != nil {
		t.Fatal(err)
	}
	boxChats := istat["box"].(map[string]any)["chats"].(map[string]any)
	if boxChats["projects"].(float64) != 1 || boxChats["threads"].(float64) != 1 {
		t.Fatalf("restricted ithil__status chats = %+v", boxChats)
	}
	if _, hasSync := boxChats["last_sync"]; hasSync {
		t.Fatalf("restricted ithil__status leaked last_sync: %+v", boxChats)
	}

	// Legacy unrestricted token still sees 2 projects, 2 threads, and last_sync.
	out, isErr = callToolText(t, cLegacy, "chats__status", nil)
	if isErr || !strings.Contains(out, `"last_sync"`) || !strings.Contains(out, `"projects": 2`) || !strings.Contains(out, `"threads": 2`) {
		t.Fatalf("unrestricted chats__status = %s", out)
	}
}

func TestProjectScopedLiveSessionsApprovalsAndSSE(t *testing.T) {
	step := eventStep
	eventStep = 20 * time.Millisecond
	t.Cleanup(func() { eventStep = step })

	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)

	alphaRoot := filepath.Join(home, "work", "alpha")
	alphaSub := filepath.Join(alphaRoot, "cmd")
	betaRoot := filepath.Join(home, "work", "beta")
	for _, d := range []string{
		filepath.Join(alphaRoot, ".git"),
		alphaSub,
		filepath.Join(betaRoot, ".git"),
		filepath.Join(home, ".claude", "sessions"),
		filepath.Join(home, ".qwen", "projects", "unknown", "chats"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alphaKey := chats.NormalizePath(alphaRoot)
	betaKey := chats.NormalizePath(betaRoot)

	writeClaudeReg := func(id, cwd, status string) string {
		reg, _ := json.Marshal(map[string]any{
			"pid": os.Getpid(), "sessionId": id, "cwd": cwd, "status": status, "procStart": "unknown",
		})
		p := filepath.Join(home, ".claude", "sessions", id+".json")
		if err := os.WriteFile(p, reg, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	writeClaudeReg("s-alpha", alphaSub, "busy")
	betaRegPath := writeClaudeReg("s-beta", betaRoot, "busy")
	// Fresh Qwen session without archive record => unknown ProjectKey ("").
	qwenFile := filepath.Join(home, ".qwen", "projects", "unknown", "chats", "q-unknown.jsonl")
	if err := os.WriteFile(qwenFile, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Token restricted to alpha.
	alphaAgent, alphaTok, err := e.d.Store.AddAgentWithProjects("office-alpha", []string{"chats", "fake", "ithil:issue_agent", "ithil:agent_approvals"}, []string{alphaKey}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Token restricted to beta (for cross-project approval test).
	betaAgent, _, err := e.d.Store.AddAgentWithProjects("office-beta", []string{"chats", "fake"}, []string{betaKey}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. chats__active hides beta and unknown-project Qwen session, shows alpha.
	cAlpha := e.client(t, alphaTok)
	out, isErr := callToolText(t, cAlpha, "chats__active", nil)
	if isErr {
		t.Fatalf("chats__active failed: %s", out)
	}
	if !strings.Contains(out, "s-alpha") || strings.Contains(out, "s-beta") || strings.Contains(out, "q-unknown") {
		t.Fatalf("chats__active leaked or missed sessions: %s", out)
	}

	// 2. markApprovals must not bind a beta token's approval to an alpha session running the same tool.
	ss := []chats.Session{
		{Source: "codex", ID: "c-alpha", ProjectKey: alphaKey, State: "working", Activity: chats.ActTool, Tool: "mcp__ithildin__fake__send_message"},
	}
	pendingBeta := []hub.Pending{}
	// Enqueue a real pending approval owned by betaAgent via Hub.Approvals.Request? Use markApprovalsScoped directly via allowApprovalMatch.
	bound := map[string]string{}
	got := markApprovalsScoped(ss, []hub.Pending{
		{ID: "p-beta", Agent: betaAgent.Name, Server: "fake", Tool: "send_message", Args: `{"secret":"beta"}`, Created: time.Now()},
	}, time.Minute, func(id, s string) { bound[id] = s }, func(_ hub.Pending, pk string) bool {
		return betaAgent.AllowsProject(pk)
	})
	_ = pendingBeta
	if got[0].Approval != "" || got[0].Request != nil || len(bound) != 0 {
		t.Fatalf("beta approval leaked onto alpha session: %+v bound=%v", got[0], bound)
	}

	// 3. SSE: snapshot only has alpha; beta ended event is NOT delivered; late binding of qwen->alpha IS delivered;
	// changing token projects immediately closes the SSE stream.
	openSSE := func(tok string) *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	resp := openSSE(alphaTok)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /events status = %d", resp.StatusCode)
	}
	evCh := make(chan SessionEvent, 16)
	closedCh := make(chan struct{})
	go func() {
		defer close(closedCh)
		sc := bufio.NewScanner(resp.Body)
		evType := ""
		for sc.Scan() {
			line := sc.Text()
			if tName, ok := strings.CutPrefix(line, "event: "); ok {
				evType = tName
				continue
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok && evType == "session" {
				var ev SessionEvent
				if json.Unmarshal([]byte(data), &ev) == nil {
					evCh <- ev
				}
			}
		}
	}()

	// Initial snapshot must deliver only claude:s-alpha.
	ev := next(t, evCh)
	if ev.Session != "claude:s-alpha" || ev.State != "working" {
		t.Fatalf("initial SSE event = %+v, want claude:s-alpha", ev)
	}

	// End beta session -> must NOT emit anything to alpha subscriber.
	_ = os.Remove(betaRegPath)
	select {
	case leak := <-evCh:
		t.Fatalf("beta session event leaked to alpha SSE: %+v", leak)
	case <-time.After(80 * time.Millisecond):
	}

	// Late project binding: import qwen:q-unknown into alpha -> alpha SSE must now receive it!
	if err := e.d.Chats.Put(context.Background(), &chats.Thread{
		Source: "qwen", SourceID: "q-unknown", Title: "Qwen Alpha", Cwd: alphaRoot,
		Msgs: []chats.Message{{Seq: 1, Role: "user", Kind: chats.KindText, Text: "hi"}},
	}, alphaKey, "alpha", nil); err != nil {
		t.Fatal(err)
	}
	ev = next(t, evCh)
	if ev.Session != "qwen:q-unknown" {
		t.Fatalf("expected late-bound qwen:q-unknown event, got %+v", ev)
	}

	// Changing token projects via Admin API must immediately close SSE stream and write audit event.
	if code := e.api(t, "PUT", "/api/agents/"+alphaAgent.ID+"/projects", map[string]any{
		"projects": []string{betaRoot},
	}, nil); code != 200 {
		t.Fatalf("PUT projects = %d", code)
	}
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE stream did not close immediately after token projects changed")
	}

	// Audit log recorded agent.projects with actor, before, after.
	var events []hub.Event
	if code := e.api(t, "GET", "/api/activity?n=50", nil, &events); code != 200 {
		t.Fatalf("GET activity = %d", code)
	}
	foundAudit := false
	for _, aev := range events {
		if aev.Kind == "system" && aev.Tool == "agent.projects" && aev.Agent == alphaAgent.Name &&
			aev.Actor == "admin" && slices.Equal(aev.Before, []string{alphaKey}) && slices.Equal(aev.After, []string{betaKey}) {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("audit event for agent.projects not found in %+v", events)
	}
}

func TestParentProjectNarrowingClosesChildSSEAndDeniesApprovals(t *testing.T) {
	step := eventStep
	eventStep = 20 * time.Millisecond
	t.Cleanup(func() { eventStep = step })

	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes = %d", code)
	}

	alphaRoot := filepath.Join(home, "work", "alpha")
	betaRoot := filepath.Join(home, "work", "beta")
	for _, d := range []string{filepath.Join(alphaRoot, ".git"), filepath.Join(betaRoot, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alphaKey := chats.NormalizePath(alphaRoot)
	betaKey := chats.NormalizePath(betaRoot)

	parent, parentTok, err := e.d.Store.AddAgentWithProjects("office", []string{"*", "ithil:issue_agent", "ithil:agent_approvals"}, []string{alphaKey, betaKey}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Issue child via ithil__issue_agent narrowing to beta (passing subdir -> normalized).
	cParent := e.client(t, parentTok)
	out, isErr := callToolText(t, cParent, "ithil__issue_agent", map[string]any{
		"name":     "worker-b",
		"scopes":   []string{"chats:active", "fake"},
		"projects": []string{filepath.Join(betaRoot, "sub")},
	})
	if isErr {
		t.Fatalf("issue_agent failed: %s", out)
	}
	var issued struct {
		ID       string   `json:"id"`
		Token    string   `json:"token"`
		Projects []string `json:"projects"`
	}
	if err := json.Unmarshal([]byte(out), &issued); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(issued.Projects, []string{betaKey}) {
		t.Fatalf("issued child projects = %v, want [%s]", issued.Projects, betaKey)
	}

	// Widening via ithil__issue_agent must fail.
	if _, isErr := callToolText(t, cParent, "ithil__issue_agent", map[string]any{
		"name":     "worker-bad",
		"scopes":   []string{"chats:active"},
		"projects": []string{filepath.Join(home, "work", "gamma")},
	}); !isErr {
		t.Fatal("issue_agent widening beyond parent projects should fail")
	}

	// Open child SSE stream and queue a pending approval from child.
	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+issued.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sseClosed := make(chan struct{})
	go func() {
		defer close(sseClosed)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
		}
	}()

	callDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := e.client(t, issued.Token).CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "fake__send_message",
			Arguments: map[string]any{"q": "beta-msg"},
		})
		callDone <- res
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(e.d.Hub.Approvals.List()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("child call did not enter approval queue")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Narrow parent to alpha only -> child becomes deny-all, child's pending approval is denied,
	// and child's SSE stream closes immediately.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/projects", map[string]any{
		"projects": []string{alphaRoot},
	}, nil); code != 200 {
		t.Fatalf("narrow parent projects = %d", code)
	}

	select {
	case res := <-callDone:
		if res == nil || !res.IsError {
			t.Fatalf("expected child pending approval denied after disjoint parent narrowing, got %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("child pending approval was not denied after parent narrowed to disjoint project")
	}

	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("child SSE stream did not close after parent project narrowing")
	}

	// Parent calling ithil__agent_approvals sees empty list.
	out, isErr = callToolText(t, cParent, "ithil__agent_approvals", nil)
	if isErr || strings.TrimSpace(out) != "[]" {
		t.Fatalf("agent_approvals after narrowing = %q (isErr=%v)", out, isErr)
	}
}

func TestIntegrationReenablePreservesProjects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := setup(t)
	projDir := filepath.Join(home, "work", "alpha")
	if err := os.MkdirAll(filepath.Join(projDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projKey := chats.NormalizePath(projDir)

	// Enable codex integration, restrict its projects, save unrelated settings, disable & re-enable.
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]any{"enabled": true}, nil); code != 200 {
		t.Fatalf("enable codex = %d", code)
	}
	var agents []vault.Agent
	if code := e.api(t, "GET", "/api/agents", nil, &agents); code != 200 {
		t.Fatalf("GET agents = %d", code)
	}
	codexID := ""
	for _, a := range agents {
		if a.Name == "codex" {
			codexID = a.ID
		}
	}
	if codexID == "" {
		t.Fatal("codex integration token not created")
	}
	if code := e.api(t, "PUT", "/api/agents/"+codexID+"/projects", map[string]any{"projects": []string{projDir}}, nil); code != 200 {
		t.Fatalf("PUT projects = %d", code)
	}
	// Unrelated PUT /api/settings must preserve IntegrationProjects.
	if code := e.api(t, "PUT", "/api/settings", map[string]any{"fallback": "block"}, nil); code != 200 {
		t.Fatalf("PUT settings = %d", code)
	}
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]any{"enabled": false}, nil); code != 200 {
		t.Fatalf("disable codex = %d", code)
	}
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]any{"enabled": true}, nil); code != 200 {
		t.Fatalf("re-enable codex = %d", code)
	}
	agents = nil
	if code := e.api(t, "GET", "/api/agents", nil, &agents); code != 200 {
		t.Fatalf("GET agents after re-enable = %d", code)
	}
	for _, a := range agents {
		if a.Name == "codex" {
			if !slices.Equal(a.Projects, []string{projKey}) {
				t.Fatalf("codex projects after re-enable = %v, want [%s]", a.Projects, projKey)
			}
			return
		}
	}
	t.Fatal("codex agent missing after re-enable")
}

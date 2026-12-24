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
	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestSourceScopedArchiveAndStatusIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)

	sharedRoot := filepath.Join(home, "work", "shared")
	codexOnlyRoot := filepath.Join(home, "work", "codex-only")
	for _, d := range []string{filepath.Join(sharedRoot, ".git"), filepath.Join(codexOnlyRoot, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sharedKey := chats.NormalizePath(sharedRoot)
	codexOnlyKey := chats.NormalizePath(codexOnlyRoot)

	ctx := context.Background()
	longShared := "shared_source_marker " + strings.Repeat("repeated_block_payload ", 40)

	// Put codex FIRST with longShared, then claude with the exact same longShared
	// in the same project to verify FTS deduplication is scoped per (project, source).
	if err := e.d.Chats.Put(ctx, &chats.Thread{
		Source: "codex", SourceID: "cx-shared", Title: "Codex shared plan",
		Cwd: sharedRoot, Created: 1000, Updated: 2000,
		Msgs: []chats.Message{
			{Seq: 1, Role: "user", Kind: chats.KindText, Time: 1000, Text: "codex_only_secret common_word"},
			{Seq: 2, Role: "assistant", Kind: chats.KindText, Time: 1500, Text: longShared},
		},
	}, sharedKey, "shared", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Chats.Put(ctx, &chats.Thread{
		Source: "claude", SourceID: "cl-shared", Title: "Claude shared plan",
		Cwd: sharedRoot, Created: 1000, Updated: 2500,
		Msgs: []chats.Message{
			{Seq: 1, Role: "user", Kind: chats.KindText, Time: 1000, Text: "claude_only_note common_word"},
			{Seq: 2, Role: "assistant", Kind: chats.KindText, Time: 1500, Text: longShared},
		},
	}, sharedKey, "shared", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Chats.Put(ctx, &chats.Thread{
		Source: "codex", SourceID: "cx-only", Title: "Codex exclusive project",
		Cwd: codexOnlyRoot, Created: 1000, Updated: 3000,
		Msgs: []chats.Message{
			{Seq: 1, Role: "user", Kind: chats.KindText, Time: 1000, Text: "exclusive_codex_keyword"},
		},
	}, codexOnlyKey, "codex-only", nil); err != nil {
		t.Fatal(err)
	}

	storedCodex, err := e.d.Chats.FindThread(ctx, "codex:cx-shared")
	if err != nil {
		t.Fatal(err)
	}
	storedClaude, err := e.d.Chats.FindThread(ctx, "claude:cl-shared")
	if err != nil {
		t.Fatal(err)
	}

	// Token denying codex.
	var created struct {
		Agent vault.Agent `json:"agent"`
		Token string      `json:"token"`
	}
	if code := e.api(t, "POST", "/api/agents", map[string]any{
		"name":         "claude-restricted",
		"scopes":       []string{"chats", "ithil:status"},
		"chat_sources": []string{"-codex"},
	}, &created); code != 200 {
		t.Fatalf("POST /api/agents = %d", code)
	}
	if !slices.Equal(created.Agent.ChatSources, []string{"-codex"}) {
		t.Fatalf("chat_sources = %v, want [-codex]", created.Agent.ChatSources)
	}
	cRest := e.client(t, created.Token)

	// Legacy unrestricted token sees everything.
	_, legacyTok, err := e.d.Store.AddAgent("legacy-src", []string{"chats", "ithil:status"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cLegacy := e.client(t, legacyTok)

	// 1. chats__search: common_word returns only claude; codex_only_secret returns 0;
	// longShared still finds claude's thread; explicit source="codex" returns 0.
	txt, isErr := callToolText(t, cRest, "chats__search", map[string]any{"query": "common_word"})
	if isErr || !strings.Contains(txt, "Claude shared plan") || strings.Contains(txt, "Codex") {
		t.Fatalf("search common_word = %q (err=%v)", txt, isErr)
	}
	txt, isErr = callToolText(t, cRest, "chats__search", map[string]any{"query": "shared_source_marker"})
	if isErr || !strings.Contains(txt, "Claude shared plan") || strings.Contains(txt, "Codex") {
		t.Fatalf("search long shared text (FTS dedup per source) = %q (err=%v)", txt, isErr)
	}
	txt, isErr = callToolText(t, cRest, "chats__search", map[string]any{"query": "exclusive_codex_keyword"})
	if isErr || !strings.Contains(txt, `"count": 0`) {
		t.Fatalf("search codex-only keyword leaked: %q (err=%v)", txt, isErr)
	}
	txt, isErr = callToolText(t, cRest, "chats__search", map[string]any{"query": "common_word", "source": "codex"})
	if isErr || !strings.Contains(txt, `"count": 0`) {
		t.Fatalf("search explicit denied source leaked: %q (err=%v)", txt, isErr)
	}

	// 2. chats__list_projects: codex-only project hidden, shared project count is 1.
	txt, isErr = callToolText(t, cRest, "chats__list_projects", nil)
	if isErr {
		t.Fatalf("list_projects error: %s", txt)
	}
	var projs []chats.Project
	if err := json.Unmarshal([]byte(txt), &projs); err != nil {
		t.Fatalf("unmarshal projects: %v (%s)", err, txt)
	}
	if len(projs) != 1 || projs[0].Name != "shared" || projs[0].Threads != 1 {
		t.Fatalf("list_projects = %+v, want single 'shared' with 1 thread", projs)
	}

	// 3. chats__list_threads: no codex threads; codex-only project returns no project; explicit source=codex returns [].
	txt, isErr = callToolText(t, cRest, "chats__list_threads", nil)
	if isErr || !strings.Contains(txt, "Claude shared plan") || strings.Contains(txt, "Codex") {
		t.Fatalf("list_threads = %q (err=%v)", txt, isErr)
	}
	txt, isErr = callToolText(t, cRest, "chats__list_threads", map[string]any{"project": "codex-only"})
	if !isErr || !strings.Contains(txt, "no project") {
		t.Fatalf("list_threads codex-only project = %q (err=%v), want no project", txt, isErr)
	}
	txt, isErr = callToolText(t, cRest, "chats__list_threads", map[string]any{"source": "codex"})
	if isErr || strings.TrimSpace(txt) != "[]" {
		t.Fatalf("list_threads explicit denied source = %q (err=%v), want []", txt, isErr)
	}

	// 4. chats__get_thread & chats__resume reject denied thread by numeric ID, source:id, and bare source_id.
	for _, ref := range []string{fmt.Sprint(storedCodex.ID), "codex:cx-shared", "cx-shared"} {
		txt, isErr = callToolText(t, cRest, "chats__get_thread", map[string]any{"thread": ref})
		if !isErr || !strings.Contains(txt, "no thread") {
			t.Fatalf("get_thread(%q) = %q (err=%v), want no thread", ref, txt, isErr)
		}
		txt, isErr = callToolText(t, cRest, "chats__resume", map[string]any{"thread": ref})
		if !isErr || !strings.Contains(txt, "no thread") {
			t.Fatalf("resume(%q) = %q (err=%v), want no thread", ref, txt, isErr)
		}
	}
	// Allowed thread works.
	txt, isErr = callToolText(t, cRest, "chats__get_thread", map[string]any{"thread": fmt.Sprint(storedClaude.ID)})
	if isErr || !strings.Contains(txt, "claude_only_note") {
		t.Fatalf("get_thread allowed = %q (err=%v)", txt, isErr)
	}

	// 5. chats__status & ithil__status do not leak codex counts, codex-only project, or last_sync.
	txt, isErr = callToolText(t, cRest, "chats__status", nil)
	if isErr {
		t.Fatalf("chats__status error: %s", txt)
	}
	var stResp map[string]any
	if err := json.Unmarshal([]byte(txt), &stResp); err != nil {
		t.Fatal(err)
	}
	if _, hasSync := stResp["last_sync"]; hasSync {
		t.Fatalf("chats__status leaked last_sync: %s", txt)
	}
	arch := stResp["archive"].(map[string]any)
	if arch["threads"].(float64) != 1 || arch["projects"].(float64) != 1 {
		t.Fatalf("chats__status archive = %v, want 1 thread, 1 project", arch)
	}
	bySrc := arch["by_source"].(map[string]any)
	if _, hasCodex := bySrc["codex"]; hasCodex || bySrc["claude"].(float64) != 1 {
		t.Fatalf("chats__status by_source = %v", bySrc)
	}

	txt, isErr = callToolText(t, cRest, "ithil__status", nil)
	if isErr {
		t.Fatalf("ithil__status error: %s", txt)
	}
	var ithResp map[string]any
	if err := json.Unmarshal([]byte(txt), &ithResp); err != nil {
		t.Fatal(err)
	}
	boxChats := ithResp["box"].(map[string]any)["chats"].(map[string]any)
	if _, hasSync := boxChats["last_sync"]; hasSync {
		t.Fatalf("ithil__status leaked last_sync: %s", txt)
	}
	if boxChats["threads"].(float64) != 1 || boxChats["projects"].(float64) != 1 {
		t.Fatalf("ithil__status box.chats = %v", boxChats)
	}
	if _, hasCodex := boxChats["by_source"].(map[string]any)["codex"]; hasCodex {
		t.Fatalf("ithil__status leaked codex in by_source: %v", boxChats["by_source"])
	}

	// Legacy token sees both projects and both sources.
	txt, isErr = callToolText(t, cLegacy, "chats__list_projects", nil)
	if isErr || !strings.Contains(txt, "codex-only") || !strings.Contains(txt, "shared") {
		t.Fatalf("legacy list_projects = %q (err=%v)", txt, isErr)
	}

	// 6. PUT /api/agents/{id}/chat-sources updates policy and records audit event.
	var updated vault.Agent
	if code := e.api(t, "PUT", "/api/agents/"+created.Agent.ID+"/chat-sources", map[string]any{
		"chat_sources": []string{"claude"},
	}, &updated); code != 200 {
		t.Fatalf("PUT chat-sources = %d", code)
	}
	if !slices.Equal(updated.ChatSources, []string{"claude"}) {
		t.Fatalf("updated chat_sources = %v, want [claude]", updated.ChatSources)
	}
	auditEvents := e.d.Audit.Recent(20)
	foundAudit := false
	for _, ev := range auditEvents {
		if ev.Tool == "agent.chat_sources" && ev.Agent == "claude-restricted" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected audit event agent.chat_sources, got %+v", auditEvents)
	}
}

func TestSourceScopedLiveSessionsSSEAndChildInheritance(t *testing.T) {
	origStep := eventStep
	eventStep = 30 * time.Millisecond
	t.Cleanup(func() { eventStep = origStep })

	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)

	projRoot := filepath.Join(home, "work", "a")
	for _, d := range []string{
		filepath.Join(projRoot, ".git"),
		filepath.Join(home, ".claude", "sessions"),
		filepath.Join(home, ".qwen", "projects", "a", "chats"),
		filepath.Join(home, ".codex", "sessions"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Claude live session.
	reg, _ := json.Marshal(map[string]any{
		"pid": os.Getpid(), "sessionId": "s-cl", "cwd": projRoot, "status": "busy", "procStart": "unknown",
	})
	if err := os.WriteFile(filepath.Join(home, ".claude", "sessions", "s-cl.json"), reg, 0o644); err != nil {
		t.Fatal(err)
	}
	// Qwen live session.
	if err := os.WriteFile(filepath.Join(home, ".qwen", "projects", "a", "chats", "s-qw.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Codex live session via CodexOpen hook.
	codexRollout := filepath.Join(home, ".codex", "sessions", "rollout-s-cx.jsonl")
	codexLine, _ := json.Marshal(map[string]any{
		"type":    "session_meta",
		"payload": map[string]any{"id": "s-cx", "cwd": projRoot, "timestamp": time.Now().UTC().Format(time.RFC3339)},
	})
	if err := os.WriteFile(codexRollout, append(codexLine, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	e.d.Live.CodexOpen = func(context.Context) map[string]int { return map[string]int{codexRollout: 0} }

	// Root token without source restriction, plus pre-existing child token.
	parent, _, err := e.d.Store.AddAgent("parent-sse", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, childTok, err := e.d.Store.AddChild(parent.ID, "child", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Narrow parent to deny codex -> pre-existing child immediately inherits -codex.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/chat-sources", map[string]any{
		"chat_sources": []string{"-codex"},
	}, nil); code != 200 {
		t.Fatalf("PUT parent chat-sources = %d", code)
	}

	cChild := e.client(t, childTok)
	txt, isErr := callToolText(t, cChild, "chats__active", nil)
	if isErr {
		t.Fatalf("chats__active error: %s", txt)
	}
	if !strings.Contains(txt, "s-cl") || !strings.Contains(txt, "s-qw") || strings.Contains(txt, "s-cx") {
		t.Fatalf("chats__active = %q, want s-cl and s-qw only", txt)
	}

	// Open SSE stream with child token: snapshot must not include codex.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+childTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /events = %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	seen := map[string]bool{}
	for len(seen) < 2 && sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			var ev SessionEvent
			if json.Unmarshal([]byte(data), &ev) == nil && ev.Session != "" {
				if strings.HasPrefix(ev.Session, "codex:") {
					t.Fatalf("SSE leaked denied codex session: %+v", ev)
				}
				seen[ev.Session] = true
			}
		}
	}
	if !seen["claude:s-cl"] || !seen["qwen:s-qw"] {
		t.Fatalf("SSE snapshot missing expected sessions: %+v", seen)
	}

	// Narrow parent further to deny qwen -> open child SSE stream must close immediately.
	if code := e.api(t, "PUT", "/api/agents/"+parent.ID+"/chat-sources", map[string]any{
		"chat_sources": []string{"-codex", "-qwen"},
	}, nil); code != 200 {
		t.Fatalf("PUT parent chat-sources 2 = %d", code)
	}
	for sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, "qwen:") {
			t.Fatalf("SSE delivered revoked qwen event: %s", data)
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("SSE stream did not close on parent chat_sources change: %v", ctx.Err())
	}
}

func TestIntegrationReenablePreservesChatSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	e := setup(t)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}

	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("enable codex = %d", code)
	}
	if code := e.api(t, "PUT", "/api/agents/codex/chat-sources", map[string]any{
		"chat_sources": []string{"-claude"},
	}, nil); code != 200 {
		t.Fatalf("set codex chat-sources = %d", code)
	}

	// Unrelated PUT /api/settings must preserve IntegrationChatSources.
	if code := e.api(t, "PUT", "/api/settings", map[string]any{"fallback": "block"}, nil); code != 200 {
		t.Fatalf("PUT /api/settings = %d", code)
	}

	check := func(label string) {
		t.Helper()
		var list []vault.Agent
		if code := e.api(t, "GET", "/api/agents", nil, &list); code != 200 {
			t.Fatalf("%s GET /api/agents = %d", label, code)
		}
		for _, ag := range list {
			if ag.Name == "codex" {
				if !slices.Equal(ag.ChatSources, []string{"-claude"}) {
					t.Fatalf("%s codex chat_sources = %v, want [-claude]", label, ag.ChatSources)
				}
				return
			}
		}
		t.Fatalf("%s codex agent not found", label)
	}

	// Re-enable while already enabled (simulates repeated ithil connect).
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("re-enable codex = %d", code)
	}
	check("re-enable")

	// Disable and re-enable.
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": false}, nil); code != 200 {
		t.Fatalf("disable codex = %d", code)
	}
	if code := e.api(t, "POST", "/api/integrations/codex", map[string]bool{"enabled": true}, nil); code != 200 {
		t.Fatalf("enable codex again = %d", code)
	}
	check("disable+enable")
}

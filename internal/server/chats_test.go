package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestChatArchiveSearchOverMCP(t *testing.T) {
	home := t.TempDir()
	sess := filepath.Join(home, ".claude", "projects", "-work-boots")
	_ = os.MkdirAll(sess, 0o700)
	lines := []string{
		`{"type":"ai-title","aiTitle":"Ремонт обуви","sessionId":"s1"}`,
		`{"type":"user","sessionId":"s1","timestamp":"2025-03-01T10:00:00Z","cwd":"/work/boots","message":{"role":"user","content":"Где взять заклёпки на кожаные сапоги? Ключ магазина sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"}}`,
		`{"type":"assistant","sessionId":"s1","timestamp":"2025-03-01T10:00:05Z","cwd":"/work/boots","message":{"role":"assistant","model":"claude-x","content":[{"type":"text","text":"Заклепки продаются в фурнитуре."}]}}`,
	}
	_ = os.WriteFile(filepath.Join(sess, "s1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	t.Setenv("ITHIL_CHATS_HOME", home)

	e := setup(t)
	if e.d.Sync == nil {
		t.Fatal("chat archive off")
	}
	r := e.d.Sync.Run(context.Background())
	if r.Imported["claude"] != 1 || len(r.Errors) > 0 {
		t.Fatalf("sync %+v", r)
	}
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token)
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "chats__search",
		Arguments: map[string]any{"query": "клёпки для ботинок", "variants": []string{"заклепки сапоги"}}})
	if err != nil || res.IsError {
		t.Fatalf("%v %q", err, resultText(res))
	}
	out := resultText(res)
	if !strings.Contains(out, "Ремонт обуви") || !strings.Contains(out, "boots") {
		t.Fatalf("search result: %s", out)
	}
	if strings.Contains(out, "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789") {
		t.Fatal("secret returned to the agent")
	}
	res, _ = s.CallTool(context.Background(), &mcp.CallToolParams{Name: "chats__get_thread", Arguments: map[string]any{"thread": "claude:s1"}})
	out = resultText(res)
	if !strings.Contains(out, "claude --resume s1") || !strings.Contains(out, "Заклепки продаются") || strings.Contains(out, "AbCdEfGhIjKlMnOp") {
		t.Fatalf("get_thread: %s", out)
	}
	// The archive file is encrypted.
	raw, _ := os.ReadFile(filepath.Join(e.d.Dir, "chats.ith"))
	if strings.Contains(string(raw), "Ремонт") {
		t.Fatal("archive not encrypted")
	}
	_ = vault.ValidName
}

func TestClaudeProfileHistorySurvivesRemovalOfOriginal(t *testing.T) {
	// This is a separate profile directory under Ithildin, not the legacy Claude home.
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	env := setup(t)
	env.d.Sync.ClaudeProfilesDir = filepath.Join(dir, "claude-profiles")
	session := filepath.Join(env.d.Sync.ClaudeProfilesDir, "work", "config", "projects", "-work", "s-profile.jsonl")
	if err := os.MkdirAll(filepath.Dir(session), 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"user","sessionId":"s-profile","timestamp":"2025-03-01T10:00:00Z","cwd":"/work","message":{"role":"user","content":"Claude profile history fixture"}}`
	if err := os.WriteFile(session, []byte(transcript+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if report := env.d.Sync.Run(context.Background()); report.Imported["claude"] != 1 || len(report.Errors) != 0 {
		t.Fatalf("sync failed: %+v", report)
	}
	thread, err := env.d.Chats.FindThread(context.Background(), "claude:s-profile")
	if err != nil {
		t.Fatal(err)
	}
	if got := chats.ResumeCommand(thread); !strings.Contains(got, "ithil claude use 'work' -- --resume 's-profile'") {
		t.Fatalf("wrong resume command: %s", got)
	}
	if err := os.Remove(session); err != nil {
		t.Fatal(err)
	}
	env.d.Sync.Run(context.Background())
	thread, err = env.d.Chats.FindThread(context.Background(), "claude:s-profile")
	if err != nil {
		t.Fatal(err)
	}
	if got := chats.ResumeCommand(thread); got != "" {
		t.Fatalf("archived-only chat exposes resume: %s", got)
	}
	messages, err := env.d.Chats.Messages(context.Background(), thread.ID, chats.MessagesOpts{})
	if err != nil || len(messages) != 1 || messages[0].Text != "Claude profile history fixture" {
		t.Fatalf("could not read archived messages: %v, count %d", err, len(messages))
	}
}

// A running session the archive has not imported yet is told apart from a
// key that names nothing, but only to a token that may list sessions.
func TestGetThreadOfUnarchivedSession(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".qwen", "projects", "p", "chats")
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "q1.jsonl"), []byte(`{"type":"user","message":{"role":"user","parts":[{"text":"hi"}]}}`+"\n"), 0o600)
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	call := func(tok, tool, ref string) string {
		t.Helper()
		res, err := e.client(t, tok).CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"thread": ref}})
		if err != nil || !res.IsError {
			t.Fatalf("%s %s: %v %q", tool, ref, err, resultText(res))
		}
		return resultText(res)
	}
	_, full, _ := e.d.Store.AddAgent("office", []string{"chats"}, 0)
	for _, tool := range []string{"chats__get_thread", "chats__resume"} {
		for _, ref := range []string{"qwen:q1", "q1"} {
			if out := call(full, tool, ref); !strings.Contains(out, "not archived yet") {
				t.Errorf("%s %s: %s", tool, ref, out)
			}
		}
		if out := call(full, tool, "qwen:none"); !strings.Contains(out, `no thread "qwen:none"`) {
			t.Errorf("%s unknown: %s", tool, out)
		}
	}
	_, readOnly, _ := e.d.Store.AddAgent("reader", []string{"chats:get_thread"}, 0)
	if out := call(readOnly, "chats__get_thread", "qwen:q1"); !strings.Contains(out, `no thread "qwen:q1"`) {
		t.Errorf("a token without chats:active learns the session runs: %s", out)
	}
}

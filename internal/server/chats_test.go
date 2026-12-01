package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

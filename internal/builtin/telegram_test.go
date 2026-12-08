package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func TestTelegramReadsAndSends(t *testing.T) {
	const token = "123456789:AAtesttokentesttokentesttokentest12"
	var sent []string
	var offsets []string
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") {
			http.Error(w, `{"ok":false,"description":"Unauthorized"}`, 401)
			return
		}
		_ = r.ParseForm()
		switch strings.TrimPrefix(r.URL.Path, "/bot"+token+"/") {
		case "getUpdates":
			offsets = append(offsets, r.Form.Get("offset"))
			if r.Form.Get("offset") == "" {
				fmt.Fprint(w, `{"ok":true,"result":[{"update_id":10,"message":{"message_id":5,"date":1700000000,"text":"Привет, бот","chat":{"id":42,"type":"private"},"from":{"id":7,"first_name":"Анна","username":"anna"}}}]}`)
			} else {
				fmt.Fprint(w, `{"ok":true,"result":[]}`)
			}
		case "sendMessage":
			sent = append(sent, r.Form.Get("chat_id")+":"+r.Form.Get("text"))
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":6}}`)
		}
	}))
	defer bot.Close()
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	tg := &Telegram{Store: store, BaseURL: bot.URL}
	if _, err := tg.Call(context.Background(), vault.Agent{}, "get_me", nil); err == nil || !strings.Contains(err.Error(), "telegram/bot") {
		t.Fatalf("missing token not explained: %v", err)
	}
	_ = store.SetSecret("telegram/bot", token, "")
	r, err := tg.Call(context.Background(), vault.Agent{}, "get_updates", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Messages []Message `json:"messages"`
	}
	_ = json.Unmarshal([]byte(resultText(r)), &got)
	if len(got.Messages) != 1 || got.Messages[0].Text != "Привет, бот" || got.Messages[0].ChatID != 42 || got.Messages[0].From != "Анна (@anna)" {
		t.Fatalf("messages %+v", got.Messages)
	}
	r, _ = tg.Call(context.Background(), vault.Agent{}, "get_updates", nil)
	if !strings.Contains(resultText(r), `"count": 0`) || offsets[1] != "11" {
		t.Fatalf("not marked read: offsets %v, %s", offsets, resultText(r))
	}
	args, _ := json.Marshal(map[string]any{"chat_id": 42, "text": "Здравствуйте!"})
	r, err = tg.Call(context.Background(), vault.Agent{}, "send_message", args)
	if err != nil || len(sent) != 1 || sent[0] != "42:Здравствуйте!" {
		t.Fatalf("send: %v %v", err, sent)
	}
	if strings.Contains(resultText(r), token) {
		t.Fatal("token in result")
	}
	if tg.NeedsApproval("send_message") || tg.NeedsApproval("get_updates") {
		t.Fatal("a configured bot must send without asking")
	}
}

package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A permission prompt's arguments reach chats__active masked and shortened.
func TestSessionsMaskAsk(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	if err := e.d.Store.SetSecret("fake/ask", "ask-fake-secret-123", ""); err != nil {
		t.Fatal(err)
	}
	e.d.rebuildMasker()
	cfg := filepath.Join(home, ".claude")
	reg, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "s1", "status": "waiting",
		"waitingFor": "permission prompt", "procStart": "unknown"}) // an unknown format trusts the pid
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(cfg, "sessions", "s1.json"), string(reg))
	input := `{"command":"curl -H 'X-Token: ask-fake-secret-123' -d mail=ivan.fake@fakemail.ru","pad":"` + strings.Repeat("я", 2000) + `"}`
	write(filepath.Join(cfg, "projects", "-w", "s1.jsonl"),
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":`+input+`}]}}`+"\n")

	ss := e.d.sessions(context.Background())
	if len(ss) != 1 || ss[0].Ask == nil || ss[0].Ask.Tool != "Bash" {
		t.Fatalf("sessions %+v", ss)
	}
	args := ss[0].Ask.Args
	if strings.Contains(args, "ask-fake-secret") || !strings.Contains(args, "{{SECRET_") || !strings.Contains(args, "{{EMAIL_") || !strings.HasPrefix(args, `{"command":"curl`) {
		t.Errorf("args not masked: %.120s", args)
	}
	if n := len([]rune(args)); n != argsPreview+1 {
		t.Errorf("args not shortened: %d runes", n)
	}
}

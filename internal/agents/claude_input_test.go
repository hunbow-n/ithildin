package agents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestClaudeInputRefusesKeysAndCommands(t *testing.T) {
	c := &ClaudeEngine{}
	// An escape could end the bracketed paste and turn the rest into keys.
	for text, why := range map[string]string{"hi\x1b[201~\r1": "control characters", "!touch /tmp/x": "may not start",
		"/rename x": "may not start", " \n/clear": "may not start", "read @/etc/hosts": `starting with "@"`, "@notes.md": `starting with "@"`} {
		if err := c.Input(context.Background(), vault.Session{EngineID: "x"}, text); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("Input(%q) = %v, want a refusal for %s", text, err, why)
		}
	}
}

func TestClaudeInputLetsAnAddressThrough(t *testing.T) {
	if mentionRe.MatchString("write to owner@example.com about it") {
		t.Fatal("an e-mail address counted as a file mention")
	}
}

func TestUserMessageAfter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	old := `{"type":"user","message":{"content":"next task"}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { confirmWithin = d }(confirmWithin)
	confirmWithin = 300 * time.Millisecond
	if userMessageAfter(context.Background(), path, int64(len(old)), "next task") {
		t.Fatal("a message before the offset confirmed the input")
	}
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"assistant","message":{"content":[{"type":"text","text":"next task"}]}}` + "\n" +
		`{"type":"user","message":{"content":[{"type":"text","text":"next task\n"}]}}` + "\n")
	f.Close()
	if !userMessageAfter(context.Background(), path, int64(len(old)), "next task") {
		t.Fatal("the new user message did not confirm the input")
	}
	long := "line 1\nline 2"
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"user","message":{"content":"\n\n<pasted_content id=\"1d5d\">\nline 1\nline 2\n</pasted_content id=\"1d5d\">\n"}}` + "\n")
	f.Close()
	if !userMessageAfter(context.Background(), path, int64(len(old)), long) {
		t.Fatal("a long paste Claude wrapped did not confirm the input")
	}
	if userMessageAfter(context.Background(), path, int64(len(old)), "line 1") {
		t.Fatal("part of a wrapped paste confirmed another input")
	}
}

package agents

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestClaudeTrusts(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".claude.json")
	os.WriteFile(p, []byte(`{"projects":{"/w/trusted":{"hasTrustDialogAccepted":true},"/w/asked":{"hasTrustDialogAccepted":false}}}`), 0o600)
	for dir, ok := range map[string]bool{"/w/trusted": true, "/w/trusted/sub/deep": true, "/w/asked": false, "/w/asked/sub": false, "/w": false, "/w/trustedness": false} {
		if err := claudeTrusts(p, dir); (err == nil) != ok {
			t.Errorf("%s: err = %v, want trusted %v", dir, err, ok)
		}
	}
	if err := claudeTrusts(filepath.Join(t.TempDir(), "none.json"), "/w/trusted"); err == nil {
		t.Error("a missing state file must refuse")
	}
}

func TestPluginHookEvents(t *testing.T) {
	for _, tc := range []struct {
		details string
		want    []string
		err     bool
	}{
		{"x 1\n\nComponent inventory\n  Skills (1)  a\n  Hooks (2)  PermissionRequest, Stop  (harness-only — no model context cost)\n", []string{"PermissionRequest", "Stop"}, false},
		{"  Hooks (0)\n", nil, false},
		{"  Hooks (1)  SessionStart\n", []string{"SessionStart"}, false},
		{"  Hooks (2)  SessionStart\n", nil, true}, // a count that does not match
		{"  Skills (1)  a\n", nil, true},
		{"  Hooks (x)  a\n", nil, true},
	} {
		got, err := pluginHookEvents(tc.details)
		if (err != nil) != tc.err || !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, %v; want %q, error %v", strings.TrimSpace(tc.details), got, err, tc.want, tc.err)
		}
	}
}

func TestClaudeEngineChat(t *testing.T) {
	c, log := fakeClaude(t, `case "$1" in
plugin) case "$2" in
  list) echo '[{"id":"a@m","enabled":true},{"id":"off@m","enabled":false}]';;
  details) [ "$3" = off@m ] && exit 1; printf 'a\n  Hooks (1)  %s  (harness-only)\n' "${FAKE_PLUGIN_HOOK:-Stop}";;
  esac;;
-p) exec "$FAKE_CHAT_BIN" -test.run='^$';;
esac`)
	t.Setenv("FAKE_CHAT_BIN", os.Args[0])
	t.Setenv("ITHIL_FAKE_CHAT", "1")
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(c.Env.Home, ".claude.json"), []byte(`{"projects":{`+strconv.Quote(work)+`:{"hasTrustDialogAccepted":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := vault.Session{ID: "c1", Token: "ith_secret", Mode: "default", Dir: work}
	h := ChatHandler{Event: func(json.RawMessage) {}, Permission: func(context.Context, ChatPermission) (json.RawMessage, error) { return nil, nil }}
	chat, err := c.Chat(context.Background(), s, "thread-1", false, h)
	if err != nil {
		t.Fatal(err)
	}
	mcp := filepath.Join(c.Dir, "sessions", "c1.mcp.json")
	if fi, err := os.Stat(mcp); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v, %v", fi, err)
	}
	if err := chat.Send("hi"); err != nil {
		t.Fatal(err)
	}
	_ = chat.Close()
	calls, _ := os.ReadFile(log)
	if !strings.Contains(string(calls), "--name ithildin-c1 --session-id thread-1") || strings.Contains(string(calls), "ith_secret") {
		t.Errorf("calls:\n%s", calls)
	}
	if err := c.ForgetChat(s); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mcp); !os.IsNotExist(err) {
		t.Errorf("token file kept: %v", err)
	}

	t.Setenv("FAKE_PLUGIN_HOOK", "PermissionRequest")
	if _, err := c.Chat(context.Background(), s, "thread-1", false, h); err == nil || !strings.Contains(err.Error(), "plugin a@m has a PermissionRequest hook") {
		t.Errorf("plugin hook: %v", err)
	}
	t.Setenv("FAKE_PLUGIN_HOOK", "")
	s.Dir = t.TempDir()
	if _, err := c.Chat(context.Background(), s, "thread-1", false, h); err == nil || !strings.Contains(err.Error(), "does not trust") {
		t.Errorf("untrusted folder: %v", err)
	}
	s.Dir, s.Protected = work, true
	if _, err := c.Chat(context.Background(), s, "thread-1", false, h); err == nil {
		t.Error("a protected chat started")
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAgentTokenListsIntegrationsWithoutSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	e := setup(t)
	var qwen, office, chatsOnly struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "qwen", "scopes": []string{"*"}}, &qwen)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "office", "scopes": []string{"chats", "ithil:integrations"}}, &office)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "reader", "scopes": []string{"chats"}}, &chatsOnly)

	// Qwen is connected with a valid token and switched on.
	cfg := filepath.Join(home, ".qwen", "settings.json")
	_ = os.MkdirAll(filepath.Dir(cfg), 0o700)
	entry := `{"mcpServers":{"ithildin":{"httpUrl":"http://x/mcp","headers":{"Authorization":"Bearer ` + qwen.Token + `"}}}}`
	if err := os.WriteFile(cfg, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = e.d.Store.Update(func(st *vault.State) error {
		st.Settings.Integrations = map[string]bool{"qwen": true}
		return nil
	})

	r, err := e.client(t, office.Token).CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__integrations"})
	if err != nil || r.IsError {
		t.Fatalf("integrations: %v %q", err, resultText(r))
	}
	out := resultText(r)
	for _, leak := range []string{qwen.Token, home, "error", "masking_note", "archive"} {
		if strings.Contains(out, leak) {
			t.Fatalf("result leaks %q: %s", leak, out)
		}
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(m map[string]any) bool { return m["name"] == "qwen" })
	if i < 0 {
		t.Fatalf("no qwen in %s", out)
	}
	want := map[string]any{"name": "qwen", "title": "Qwen Code", "installed": true, "enabled": true, "mcp": true, "masking": false, "can_mask": false}
	for k, v := range want {
		if list[i][k] != v {
			t.Fatalf("qwen %s = %v, want %v: %s", k, list[i][k], v, out)
		}
	}
	if len(list[i]) != len(want) {
		t.Fatalf("unexpected fields: %v", list[i])
	}

	// A token without the scope does not see the tool.
	if names := toolNames(t, e.client(t, chatsOnly.Token)); slices.Contains(names, "ithil__integrations") {
		t.Fatalf("chats-only token sees %v", names)
	}

	// Switching stays admin-only.
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/integrations/qwen", strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Authorization", "Bearer "+office.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("agent token switched an integration: HTTP %d", resp.StatusCode)
	}
}

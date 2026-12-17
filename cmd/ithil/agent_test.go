package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/server"
)

// stdout runs fn and returns what it printed to os.Stdout.
func stdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	runErr := fn()
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out), runErr
}

func TestAgentAddSave(t *testing.T) {
	created := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/agents" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		created++
		fmt.Fprintf(w, `{"agent":{"ID":"a%d","Name":"office"},"token":"ith_secret_%d"}`, created, created)
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("ITHIL_HOME", home)
	info, _ := json.Marshal(server.Info{Listen: strings.TrimPrefix(srv.URL, "http://")})
	for p, b := range map[string][]byte{server.AdminTokenPath(home): []byte("admin"), server.InfoPath(home): info} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, "client", "token")
	add := func(extra ...string) (string, error) {
		return stdout(t, func() error {
			return cmdAgent(append([]string{"add", "office", "--scopes", "chats", "--save", path}, extra...))
		})
	}
	check := func(token string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil || string(b) != token {
			t.Fatalf("token file = %q, %v; want %q", b, err, token)
		}
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode %v", st.Mode().Perm())
		}
	}

	out, err := add()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ith_secret") {
		t.Fatalf("token printed to stdout: %q", out)
	}
	check("ith_secret_1")
	if st, _ := os.Stat(filepath.Dir(path)); st.Mode().Perm() != 0o700 {
		t.Fatalf("token dir mode %v", st.Mode().Perm())
	}

	if _, err := add(); err == nil || created != 1 {
		t.Fatalf("existing file without --force: err %v, tokens issued %d", err, created)
	}
	check("ith_secret_1")

	if out, err := stdout(t, func() error { return cmdAgent([]string{"add", "office", "--save="}) }); err == nil || out != "" || created != 1 {
		t.Fatalf("empty --save=: %q, %v, tokens issued %d", out, err, created)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := add("--force"); err != nil || strings.Contains(out, "ith_secret") {
		t.Fatalf("--force: %q, %v", out, err)
	}
	check("ith_secret_2")
}

func TestAgentScopesDenyAllowAndLs(t *testing.T) {
	agents := []map[string]any{
		{"id": "p1", "name": "claude", "scopes": []string{"*"}},
		{"id": "c1", "name": "claude/w1", "parent": "p1", "scopes": []string{"*"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/agents":
			_ = json.NewEncoder(w).Encode(agents)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/agents/") && strings.HasSuffix(r.URL.Path, "/scopes"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/agents/"), "/scopes")
			var body struct {
				Scopes []string `json:"scopes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for i := range agents {
				if agents[i]["id"] == id {
					agents[i]["scopes"] = body.Scopes
					_ = json.NewEncoder(w).Encode(agents[i])
					return
				}
			}
			http.NotFound(w, r)
		case r.Method == "GET" && r.URL.Path == "/api/activity":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"time":    "2026-12-17T10:00:00Z",
					"kind":    "system",
					"agent":   "claude",
					"tool":    "agent.scopes",
					"outcome": "ok",
					"actor":   "admin",
					"before":  []string{"*"},
					"after":   []string{"*", "-gitlab"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Setenv("ITHIL_HOME", home)
	info, _ := json.Marshal(server.Info{Listen: strings.TrimPrefix(srv.URL, "http://")})
	for p, b := range map[string][]byte{server.AdminTokenPath(home): []byte("admin"), server.InfoPath(home): info} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// deny with leading '-' is rejected
	if _, err := stdout(t, func() error { return cmdAgent([]string{"deny", "claude", "-gitlab"}) }); err == nil {
		t.Fatal("deny with leading '-' should fail")
	}

	// allow when no deny exists is a clean no-op
	out, err := stdout(t, func() error { return cmdAgent([]string{"allow", "claude", "gitlab"}) })
	if err != nil || !strings.Contains(out, "no deny for gitlab") {
		t.Fatalf("allow without deny: out=%q err=%v", out, err)
	}

	// deny server
	out, err = stdout(t, func() error { return cmdAgent([]string{"deny", "claude", "gitlab"}) })
	if err != nil || strings.TrimSpace(out) != "claude: *,-gitlab" {
		t.Fatalf("deny gitlab: out=%q err=%v", out, err)
	}

	// ls shows denies and inherited denies on child
	out, err = stdout(t, func() error { return cmdAgent([]string{"ls"}) })
	if err != nil || !strings.Contains(out, "*,-gitlab") || !strings.Contains(out, "inherited: -gitlab") {
		t.Fatalf("ls: out=%q err=%v", out, err)
	}

	// allow a single tool while whole server is denied returns a clear error
	if _, err := stdout(t, func() error { return cmdAgent([]string{"allow", "claude", "gitlab:get_issue"}) }); err == nil {
		t.Fatal("allow tool under server deny should fail")
	}

	// allow server removes -gitlab
	out, err = stdout(t, func() error { return cmdAgent([]string{"allow", "claude", "gitlab"}) })
	if err != nil || strings.TrimSpace(out) != "claude: *" {
		t.Fatalf("allow gitlab: out=%q err=%v", out, err)
	}

	// scopes replaces scopes on child (by name with slash, resolved to ID)
	out, err = stdout(t, func() error { return cmdAgent([]string{"scopes", "claude/w1", "*", "-sentry:delete_project"}) })
	if err != nil || strings.TrimSpace(out) != "claude/w1: *,-sentry:delete_project" {
		t.Fatalf("scopes child: out=%q err=%v", out, err)
	}

	// activity renders actor, before, after
	out, err = stdout(t, func() error { return cmdActivity(nil) })
	if err != nil || !strings.Contains(out, "by admin: [*] -> [*,-gitlab]") {
		t.Fatalf("activity: out=%q err=%v", out, err)
	}
}

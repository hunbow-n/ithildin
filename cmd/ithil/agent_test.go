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

func TestAgentProjectsCLI(t *testing.T) {
	var createdProjects []string
	agents := []map[string]any{
		{"id": "p1", "name": "helper", "scopes": []string{"chats"}},
		{"id": "c1", "name": "helper/w1", "parent": "p1", "scopes": []string{"chats"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/agents":
			var body struct {
				Name     string   `json:"name"`
				Projects []string `json:"projects"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdProjects = body.Projects
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agent": map[string]any{"id": "new1", "name": body.Name, "projects": body.Projects},
				"token": "ith_proj_tok",
			})
		case r.Method == "GET" && r.URL.Path == "/api/agents":
			_ = json.NewEncoder(w).Encode(agents)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/agents/") && strings.HasSuffix(r.URL.Path, "/projects"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/agents/"), "/projects")
			var body struct {
				Projects []string `json:"projects"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for i := range agents {
				if agents[i]["id"] == id {
					agents[i]["projects"] = body.Projects
					_ = json.NewEncoder(w).Encode(agents[i])
					return
				}
			}
			http.NotFound(w, r)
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

	// agent add --project resolves relative/absolute paths.
	out, err := stdout(t, func() error {
		return cmdAgent([]string{"add", "proj-helper", "--scopes", "chats", "--project", "/work/alpha", "--project", "/work/beta"})
	})
	if err != nil || strings.TrimSpace(out) != "ith_proj_tok" {
		t.Fatalf("add --project: out=%q err=%v", out, err)
	}
	if len(createdProjects) != 2 || createdProjects[0] != "/work/alpha" || createdProjects[1] != "/work/beta" {
		t.Fatalf("createdProjects = %v", createdProjects)
	}

	// agent projects sets paths; ls shows own and inherited projects.
	out, err = stdout(t, func() error { return cmdAgent([]string{"projects", "helper", "/work/alpha"}) })
	if err != nil || strings.TrimSpace(out) != "helper: /work/alpha" {
		t.Fatalf("projects set: out=%q err=%v", out, err)
	}
	out, err = stdout(t, func() error { return cmdAgent([]string{"ls"}) })
	if err != nil || !strings.Contains(out, "/work/alpha") || !strings.Contains(out, "inherited: /work/alpha") {
		t.Fatalf("ls with projects: out=%q err=%v", out, err)
	}

	// agent projects --clear removes restriction.
	out, err = stdout(t, func() error { return cmdAgent([]string{"projects", "helper", "--clear"}) })
	if err != nil || strings.TrimSpace(out) != "helper: *" {
		t.Fatalf("projects clear: out=%q err=%v", out, err)
	}

	// invalid combinations rejected.
	if _, err := stdout(t, func() error { return cmdAgent([]string{"projects", "helper"}) }); err == nil {
		t.Fatal("projects without paths or --clear should fail")
	}
	if _, err := stdout(t, func() error { return cmdAgent([]string{"projects", "helper", "--clear", "/work/alpha"}) }); err == nil {
		t.Fatal("projects with both --clear and path should fail")
	}
}

func TestAgentChatSourcesCLI(t *testing.T) {
	var createdSources []string
	agents := []map[string]any{
		{"id": "p1", "name": "claude", "scopes": []string{"*"}},
		{"id": "c1", "name": "claude/w1", "parent": "p1", "scopes": []string{"*"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/agents":
			var body struct {
				Name        string   `json:"name"`
				ChatSources []string `json:"chat_sources"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdSources = body.ChatSources
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agent": map[string]any{"id": "new1", "name": body.Name, "chat_sources": body.ChatSources},
				"token": "ith_src_tok",
			})
		case r.Method == "GET" && r.URL.Path == "/api/agents":
			_ = json.NewEncoder(w).Encode(agents)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/agents/") && strings.HasSuffix(r.URL.Path, "/chat-sources"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/agents/"), "/chat-sources")
			var body struct {
				ChatSources []string `json:"chat_sources"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for i := range agents {
				if agents[i]["id"] == id {
					agents[i]["chat_sources"] = body.ChatSources
					_ = json.NewEncoder(w).Encode(agents[i])
					return
				}
			}
			http.NotFound(w, r)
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

	out, err := stdout(t, func() error {
		return cmdAgent([]string{"add", "src-helper", "--scopes", "chats", "--chat-source", "-codex", "--chat-source", "-dsh"})
	})
	if err != nil || strings.TrimSpace(out) != "ith_src_tok" {
		t.Fatalf("add --chat-source: out=%q err=%v", out, err)
	}
	if len(createdSources) != 2 || createdSources[0] != "-codex" || createdSources[1] != "-dsh" {
		t.Fatalf("createdSources = %v", createdSources)
	}

	out, err = stdout(t, func() error { return cmdAgent([]string{"chat-sources", "claude", "-codex"}) })
	if err != nil || strings.TrimSpace(out) != "claude: -codex" {
		t.Fatalf("chat-sources set: out=%q err=%v", out, err)
	}
	out, err = stdout(t, func() error { return cmdAgent([]string{"ls"}) })
	if err != nil || !strings.Contains(out, "-codex") || !strings.Contains(out, "inherited: -codex") {
		t.Fatalf("ls with chat-sources: out=%q err=%v", out, err)
	}

	out, err = stdout(t, func() error { return cmdAgent([]string{"chat-sources", "claude", "--clear"}) })
	if err != nil || strings.TrimSpace(out) != "claude: *" {
		t.Fatalf("chat-sources clear: out=%q err=%v", out, err)
	}

	if _, err := stdout(t, func() error { return cmdAgent([]string{"chat-sources", "claude"}) }); err == nil {
		t.Fatal("chat-sources without args or --clear should fail")
	}
	if _, err := stdout(t, func() error { return cmdAgent([]string{"chat-sources", "claude", "--clear", "-codex"}) }); err == nil {
		t.Fatal("chat-sources with both --clear and source should fail")
	}
}

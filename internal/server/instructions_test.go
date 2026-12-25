package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSharedInstructionsReachEveryClaudeAccountAndCodex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	env := setup(t)
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(codex), 0o700)
	if err := os.WriteFile(codex, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Two accounts without Tunlock.
	for _, n := range []string{"home", "work"} {
		if s := env.api(t, http.MethodPut, "/api/claude-profiles", vault.ClaudeProfile{Name: n, Email: n + "@example.org"}, nil); s != http.StatusOK {
			t.Fatalf("save %s: HTTP %d", n, s)
		}
		_ = os.MkdirAll(vault.ClaudeProfileDir(env.d.Dir, n), 0o700) // made when the account is first used
	}
	var v instructionsView
	// Every agent starts turned on; switch them off to see that saving the
	// text alone touches none.
	for _, a := range instructionAgents {
		env.api(t, http.MethodPost, "/api/instructions/"+a, map[string]bool{"enabled": false}, nil)
	}
	if env.d.instructionsView().History == nil {
		t.Fatal("history is null; the app cannot decode it")
	}
	if s := env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": "Answer briefly."}, &v); s != http.StatusOK {
		t.Fatalf("save text: HTTP %d %s", s, v.Error)
	}
	// Saving the text alone touches no agent.
	if b, _ := os.ReadFile(codex); string(b) != "mine\n" {
		t.Fatalf("codex changed without a switch: %q", b)
	}
	for _, a := range []string{"codex", "claude"} {
		if s := env.api(t, http.MethodPost, "/api/instructions/"+a, map[string]bool{"enabled": true}, &v); s != http.StatusOK {
			t.Fatalf("enable %s: HTTP %d %s", a, s, v.Error)
		}
	}
	rules := func(n string) string {
		b, _ := os.ReadFile(filepath.Join(vault.ClaudeProfileDir(env.d.Dir, n), "rules", "ithildin.md"))
		return string(b)
	}
	if b, _ := os.ReadFile(codex); !strings.HasPrefix(string(b), "mine\n") || !strings.Contains(string(b), "Answer briefly.") {
		t.Fatalf("codex = %q", b)
	}
	if !strings.Contains(rules("home"), "Answer briefly.") || !strings.Contains(rules("work"), "Answer briefly.") {
		t.Fatalf("accounts did not get the rules")
	}
	for _, a := range v.Agents {
		if a.Name == "claude" && (len(a.Targets) != 2 || !a.Targets[0].Connected) {
			t.Fatalf("claude view = %+v", a)
		}
	}
	for _, a := range []string{"codex", "claude"} {
		env.api(t, http.MethodPost, "/api/instructions/"+a, map[string]bool{"enabled": false}, &v)
	}
	if b, _ := os.ReadFile(codex); string(b) != "mine\n" || rules("home") != "" {
		t.Fatalf("not removed: codex %q, home %q", b, rules("home"))
	}
	if s := env.api(t, http.MethodPost, "/api/instructions/cursor", map[string]bool{"enabled": true}, nil); s != http.StatusNotFound {
		t.Fatalf("unknown agent: HTTP %d", s)
	}
}

func TestAgentTurnedOffKeepsBlockOfAgentSharingItsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	env := setup(t)
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(codex), 0o700)
	_ = os.MkdirAll(filepath.Join(home, ".qwen"), 0o700)
	if err := os.WriteFile(codex, []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(codex, filepath.Join(home, ".qwen", "QWEN.md")); err != nil {
		t.Fatal(err)
	}
	env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": "Answer briefly."}, nil)
	env.api(t, http.MethodPost, "/api/instructions/codex", map[string]bool{"enabled": true}, nil)
	if err := env.d.syncInstructions(); err != nil { // Qwen stays off
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(codex); !strings.Contains(string(b), "Answer briefly.") {
		t.Fatalf("Qwen's switch removed Codex's block: %q", b)
	}
}

func TestAgentProposesRulesAndUserApplies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	env := setup(t)
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(codex), 0o700)
	if err := os.WriteFile(codex, []byte("Codex's own rule.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Claude reads the same file through a symlink: its text is sent once.
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o700)
	if err := os.Symlink(codex, filepath.Join(home, ".claude", "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": "Old rule."}, nil)
	var created struct {
		Token string `json:"token"`
	}
	env.api(t, http.MethodPost, "/api/agents", map[string]any{"name": "opencode", "scopes": []string{"*"}}, &created)
	s := env.client(t, created.Token)
	call := func(name string, args map[string]any) string {
		r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || r.IsError {
			t.Fatalf("%s: %v %s", name, err, resultText(r))
		}
		return resultText(r)
	}
	// The outline names sections without their text; one file behind a
	// symlink is one section with two sources.
	var outline struct {
		Shared   string `json:"shared_rules"`
		Sections []struct {
			ID      string   `json:"id"`
			Sources []string `json:"sources"`
		} `json:"sections"`
	}
	got := call("ithil__get_instructions", nil)
	if err := json.Unmarshal([]byte(got), &outline); err != nil || outline.Shared != "Old rule." || strings.Contains(got, "Codex's own rule.") ||
		len(outline.Sections) != 1 || len(outline.Sections[0].Sources) != 2 {
		t.Fatalf("outline = %s", got)
	}
	if got := call("ithil__get_instructions", map[string]any{"sections": []string{outline.Sections[0].ID}}); !strings.Contains(got, "Codex's own rule.") {
		t.Fatalf("section = %s", got)
	}
	call("ithil__propose_instructions", map[string]any{"text": "New rule.", "note": "merged"})
	var v instructionsView
	env.api(t, http.MethodGet, "/api/instructions", nil, &v)
	if v.Text != "Old rule." || v.Draft == nil || v.Draft.By != "opencode" || v.Draft.Text != "New rule." {
		t.Fatalf("a proposal changed the set or got lost: %+v", v)
	}
	v = instructionsView{}
	if s := env.api(t, http.MethodPost, "/api/instructions/draft/apply", nil, &v); s != http.StatusOK {
		t.Fatalf("apply: HTTP %d %s", s, v.Error)
	}
	if v.Text != "New rule." || v.Draft != nil || len(v.History) != 1 || v.History[0].Text != "Old rule." {
		t.Fatalf("after apply: %+v", v)
	}
}

func TestSharedRulesInMCPInstructions(t *testing.T) {
	t.Setenv("ITHIL_AGENTS_HOME", t.TempDir())
	env := setup(t)
	token := func(name string) string {
		var created struct {
			Token string `json:"token"`
		}
		env.api(t, http.MethodPost, "/api/agents", map[string]any{"name": name, "scopes": []string{"*"}}, &created)
		return created.Token
	}
	instr := func(tok string) string { return env.client(t, tok).InitializeResult().Instructions }
	env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": "Answer briefly."}, nil)
	other, codex := token("opencode"), token("codex")
	if strings.Contains(instr(other), "Answer briefly.") {
		t.Fatal("rules served over MCP while the switch is off")
	}
	env.api(t, http.MethodPut, "/api/instructions/mcp", map[string]bool{"enabled": true}, nil)
	env.api(t, http.MethodPost, "/api/instructions/codex", map[string]bool{"enabled": true}, nil)
	if !strings.Contains(instr(other), "Answer briefly.") {
		t.Fatal("rules missing from MCP instructions")
	}
	if strings.Contains(instr(codex), "Answer briefly.") {
		t.Fatal("Codex gets the rules twice: in its file and over MCP")
	}
	if n := len(instr(other)) - len("Answer briefly."); n+mcpInlineLimit > 4096 {
		t.Fatalf("Ithildin's own text (%d) leaves no room for %d characters of rules", n, mcpInlineLimit)
	}
	env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": strings.Repeat("Rule. ", mcpInlineLimit)}, nil)
	if got := instr(other); strings.Contains(got, "Rule. Rule.") || !strings.Contains(got, "ithil__get_instructions") {
		t.Fatalf("a long set must be pointed to, not inlined: %d chars", len(got))
	}
	var scoped struct {
		Token string `json:"token"`
	}
	env.api(t, http.MethodPost, "/api/agents", map[string]any{"name": "ro", "scopes": []string{"fake:search"}}, &scoped)
	if strings.Contains(instr(scoped.Token), "ithil__get_instructions") {
		t.Fatal("pointed to a tool the agent cannot call")
	}
}

func TestInstructionsHistoryKeepsLastVersions(t *testing.T) {
	t.Setenv("ITHIL_AGENTS_HOME", t.TempDir())
	env := setup(t)
	for i := 0; i < instructionsKeep+3; i++ {
		if err := env.d.saveInstructions(strings.Repeat("v", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	h := env.d.instructionsHistory()
	if len(h) != instructionsKeep || h[0].Text != strings.Repeat("v", instructionsKeep+2) {
		t.Fatalf("history: %d versions, newest %q", len(h), h[0].Text)
	}
}

func TestSplitSectionsKeepsCodeFences(t *testing.T) {
	titles, texts := splitSections("intro\n# Git\nrule\n```sh\n# not a heading\n```\n## Logs\nlogs\n")
	if strings.Join(titles, "|") != "(top)|Git|Logs" || !strings.Contains(texts[1], "# not a heading") {
		t.Fatalf("titles %q texts %q", titles, texts)
	}
}

func TestRememberReachesEveryAgentAfterApproval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	env := setup(t)
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(codex), 0o700)
	for _, n := range []string{"home", "work"} {
		env.api(t, http.MethodPut, "/api/claude-profiles", vault.ClaudeProfile{Name: n, Email: n + "@example.org"}, nil)
		_ = os.MkdirAll(vault.ClaudeProfileDir(env.d.Dir, n), 0o700)
	}
	// On by default, yet nothing is written while the set is empty.
	var v instructionsView
	env.api(t, http.MethodGet, "/api/instructions", nil, &v)
	for _, a := range v.Agents {
		if !a.Enabled {
			t.Fatalf("%s is off by default", a.Name)
		}
	}
	if _, err := os.Stat(codex); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty set wrote to Codex: %v", err)
	}

	var created struct {
		Token string `json:"token"`
	}
	env.api(t, http.MethodPost, "/api/agents", map[string]any{"name": "claude-code", "scopes": []string{"*"}}, &created)
	s := env.client(t, created.Token)
	if !strings.Contains(s.InitializeResult().Instructions, "ithil__remember") {
		t.Fatal("agents are not told about ithil__remember")
	}
	remember := func(rule string, allow bool) string {
		done := make(chan *mcp.CallToolResult, 1)
		go func() {
			r, _ := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__remember", Arguments: map[string]any{"rule": rule}})
			done <- r
		}()
		var pending []struct{ ID, Tool string }
		for deadline := time.Now().Add(5 * time.Second); len(pending) == 0 && time.Now().Before(deadline); {
			env.api(t, http.MethodGet, "/api/approvals", nil, &pending)
			time.Sleep(20 * time.Millisecond)
		}
		if len(pending) != 1 || pending[0].Tool != "remember" {
			t.Fatalf("remember did not wait for approval: %+v", pending)
		}
		env.api(t, http.MethodPost, "/api/approvals/"+pending[0].ID, map[string]bool{"allow": allow}, nil)
		return resultText(<-done)
	}
	if remember("Never add AI co-author lines.", false); func() bool { s, _ := env.d.sharedInstructions(); return s != "" }() {
		t.Fatal("a denied call changed the set")
	}
	remember("Never add AI co-author lines.", true)
	if got := remember("Never add AI co-author lines.", true); !strings.Contains(got, "already") {
		t.Fatalf("duplicate: %q", got)
	}
	for _, p := range []string{codex,
		filepath.Join(vault.ClaudeProfileDir(env.d.Dir, "home"), "rules", "ithildin.md"),
		filepath.Join(vault.ClaudeProfileDir(env.d.Dir, "work"), "rules", "ithildin.md")} {
		if b, _ := os.ReadFile(p); strings.Count(string(b), "- Never add AI co-author lines.") != 1 {
			t.Fatalf("%s = %q", p, b)
		}
	}
	// A user who turned an agent off keeps it off after a restart.
	env.api(t, http.MethodPost, "/api/instructions/codex", map[string]bool{"enabled": false}, nil)
	if env.d.Store.Snapshot().Settings.Instructions["codex"] || !env.d.Store.Snapshot().Settings.InstructionsDefaulted {
		t.Fatal("switch lost")
	}
}

func TestAddRemembered(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"", "## Remembered\n\n- b\n"},
		{"Be brief.\n", "Be brief.\n\n## Remembered\n\n- b\n"},
		{"## Remembered\n\n- a\n\n## Style\n\nx\n", "## Remembered\n\n- a\n- b\n\n## Style\n\nx\n"},
		{"top\n\n## Remembered\n\n- a\n", "top\n\n## Remembered\n\n- a\n- b\n"},
	} {
		if ok, got := addRemembered(tt.in, "- b"); !ok || got != tt.want {
			t.Errorf("addRemembered(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if ok, _ := addRemembered("## Remembered\n\n- b\n", "- b"); ok {
		t.Error("duplicate added")
	}
}

func TestSessionAgentGetsRulesByItsEngine(t *testing.T) {
	t.Setenv("ITHIL_AGENTS_HOME", t.TempDir())
	env := setup(t)
	env.api(t, http.MethodPut, "/api/instructions", map[string]string{"text": "Answer briefly."}, nil)
	env.api(t, http.MethodPut, "/api/instructions/mcp", map[string]bool{"enabled": true}, nil)
	env.api(t, http.MethodPost, "/api/instructions/claude", map[string]bool{"enabled": true}, nil)
	office, _, err := env.d.Store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	session, tok, err := env.d.Store.AddChild(office.ID, "s-1", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	instr := func() string { return env.client(t, tok).InitializeResult().Instructions }
	if !strings.Contains(instr(), "Answer briefly.") {
		t.Fatal("a token without a session gets the rules over MCP")
	}
	if err := env.d.Store.Update(func(st *vault.State) error {
		st.Sessions = append(st.Sessions, vault.Session{ID: "1", Owner: office.ID, Agent: session.ID, Engine: "claude"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(instr(), "Answer briefly.") {
		t.Fatal("a Claude session already has the rules in its files; MCP must not repeat them")
	}
}

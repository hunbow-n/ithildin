package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// promptEngine runs one conversation and passes the route check.
type promptEngine struct{ run string }

func (promptEngine) Start(context.Context, *vault.Session, string) error  { return nil }
func (promptEngine) Resume(context.Context, vault.Session, string) error  { return nil }
func (promptEngine) Stop(context.Context, vault.Session) error            { return nil }
func (promptEngine) Running(context.Context, vault.Session) (bool, error) { return true, nil }
func (promptEngine) Input(context.Context, vault.Session, string) error   { return nil }
func (promptEngine) CheckRoute(context.Context, vault.Session) error      { return nil }
func (promptEngine) Locate(context.Context, *vault.Session) error         { return nil }
func (promptEngine) Forget(vault.Session) error                           { return nil }
func (p promptEngine) Waiting(_ context.Context, _ vault.Session, run string) (bool, error) {
	if run != p.run {
		return false, context.Canceled
	}
	return true, nil
}

// hookEnv is a daemon with a secret to mask and one Claude session Ithildin
// started, and a call of the session's PermissionRequest hook.
func hookEnv(t *testing.T) (*env, func(string) (int, map[string]any)) {
	t.Helper()
	e := setup(t)
	if err := e.d.Store.SetSecret("deploy/token", "fake-deploy-token-42", ""); err != nil {
		t.Fatal(err)
	}
	e.d.rebuildMasker()
	e.d.Sessions.Engines["claude"] = promptEngine{run: "run-1"}
	office, _, err := e.d.Store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, tok, err := e.d.Store.AddChild(office.ID, "s-1", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Store.Update(func(st *vault.State) error {
		st.Sessions = append(st.Sessions, vault.Session{ID: "s1", Owner: office.ID, Agent: child.ID, Engine: "claude", EngineID: "ab12cd34", State: "running"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hook := func(body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", e.srv.URL+claudeHookPath, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Out struct {
				Event    string         `json:"hookEventName"`
				Decision map[string]any `json:"decision"`
			} `json:"hookSpecificOutput"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode == 200 && out.Out.Event != "PermissionRequest" {
			t.Fatalf("answer for event %q", out.Out.Event)
		}
		return resp.StatusCode, out.Out.Decision
	}
	return e, hook
}

func TestClaudePermissionHook(t *testing.T) {
	e, hook := hookEnv(t)
	// Input of Claude Code 2.1.352, shortened.
	in := `{"session_id":"run-1","hook_event_name":"PermissionRequest","permission_mode":"default","tool_name":"Bash",` +
		`"tool_input":{"command":"curl -H 'X-Token: fake-deploy-token-42' https://example.test","description":"Deploy"},"prompt_id":"p1"}`

	go func() {
		for range 1000 {
			if l := e.d.Hub.Approvals.List(); len(l) > 0 {
				p := l[0]
				if strings.Contains(p.Args, "fake-deploy-token-42") || !strings.Contains(p.Args, "curl") || p.Session != "claude:run-1" {
					t.Errorf("queued = %+v", p)
				}
				e.d.Hub.EnforceScopes() // the session token reaches no server; a prompt needs none
				e.d.Hub.Approvals.Decide(p.ID, true)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if code, d := hook(in); code != 200 || d["behavior"] != "allow" || d["updatedInput"] != nil {
		t.Fatalf("allowed = %d %v", code, d)
	}

	e.d.Hub.Approvals.Timeout = 20 * time.Millisecond
	if code, d := hook(in); code != 200 || d["behavior"] != "deny" || !strings.Contains(d["message"].(string), "timeout") {
		t.Fatalf("no decision = %d %v", code, d)
	}
	// Claude denies on any answer but 200 (onFailure: block).
	for _, bad := range []string{`{`, `{"hook_event_name":"PreToolUse","session_id":"run-1","tool_name":"Bash","tool_input":{}}`,
		`{"hook_event_name":"PermissionRequest","session_id":"run-1","tool_name":"Bash","tool_input":"rm"}`} {
		if code, _ := hook(bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d", bad, code)
		}
	}
}

func TestClaudePermissionHookAnswersQuestions(t *testing.T) {
	e, hook := hookEnv(t)
	key := "ghp_" + strings.Repeat("a1B2", 9) // made up, but shaped as a GitHub token
	// AskUserQuestion input of Claude Code 2.1.352, with a field Ithildin does
	// not know. The app gets the questions masked as approval arguments are.
	in := `{"session_id":"run-1","hook_event_name":"PermissionRequest","tool_name":"AskUserQuestion","tool_input":{"questions":[` +
		`{"question":"Which key?","header":"Key","multiSelect":false,"options":[{"label":"` + key + `","description":"deploy"},{"label":"none","preview":"x"}]},` +
		`{"question":"Which parts?","header":"Parts","multiSelect":true,"options":[{"label":"api"},{"label":"app"}]}]}}`

	go func() {
		var p struct {
			ID        string          `json:"id"`
			Questions json.RawMessage `json:"questions"`
		}
		for range 1000 {
			var l []json.RawMessage
			if e.api(t, "GET", "/api/approvals", nil, &l); len(l) > 0 {
				_ = json.Unmarshal(l[0], &p)
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if strings.Contains(string(p.Questions), key) || !strings.Contains(string(p.Questions), "Which parts?") {
			t.Errorf("questions for the app = %s", p.Questions)
		}
		if code := e.api(t, "POST", "/api/approvals/"+p.ID, map[string]bool{"allow": true}, nil); code != 400 {
			t.Errorf("a plain allow of a question = %d", code)
		}
		if code := e.api(t, "POST", "/api/approvals/"+p.ID+"/answer", map[string]any{"answers": []any{map[string]any{"options": []int{0, 1}}, map[string]any{"options": []int{1}}}}, nil); code != 400 {
			t.Errorf("two answers to a single choice = %d", code)
		}
		if code := e.api(t, "POST", "/api/approvals/"+p.ID+"/answer", map[string]any{"answers": []any{map[string]any{"options": []int{0}}, map[string]any{"options": []int{1}, "text": "docs"}}}, nil); code != 200 {
			t.Errorf("answer = %d", code)
		}
	}()
	code, d := hook(in)
	up, _ := d["updatedInput"].(map[string]any)
	if code != 200 || d["behavior"] != "allow" || up == nil {
		t.Fatalf("answered = %d %v", code, d)
	}
	got, _ := json.Marshal(up)
	if a, _ := json.Marshal(up["answers"]); string(a) != `{"Which key?":"`+key+`","Which parts?":"app, docs"}` {
		t.Errorf("answers = %s", a)
	}
	if !strings.Contains(string(got), `"preview":"x"`) {
		t.Errorf("the questions did not go back as Claude sent them: %s", got)
	}
}

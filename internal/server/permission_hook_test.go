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

func TestClaudePermissionHook(t *testing.T) {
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

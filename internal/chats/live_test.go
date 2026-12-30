package chats

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func jsonl(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

func reg(t *testing.T, dir string, pid int, id, status, start string) {
	b, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": id, "cwd": "/work/demo", "status": status,
		"statusUpdatedAt": 1000, "startedAt": 1000, "procStart": start})
	writeFile(t, filepath.Join(dir, "sessions", fmt.Sprintf("%d-%s.json", pid, id)), string(b))
}

func TestLiveCodex(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".codex", "sessions", "2026", "12", "10")
	head := `{"type":"session_meta","payload":{"id":"c1","cwd":"/work/app","timestamp":"2026-12-10T10:00:00Z","base_instructions":"long"}}`
	running := filepath.Join(dir, "rollout-1.jsonl")
	writeFile(t, running, jsonl(head,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"response_item","payload":{"type":"function_call","namespace":"mcp__ithildin","name":"chats__search"}}`,
		`{"type":"event_msg","payload":{"type":"token_count"}}`))
	done := filepath.Join(dir, "rollout-2.jsonl")
	writeFile(t, done, jsonl(strings.Replace(head, `"c1"`, `"c2"`, 1),
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant"}}`,
		`{"type":"event_msg","timestamp":"2026-12-10T10:05:00Z","payload":{"type":"task_complete"}}`))

	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return map[string]int{running: 0, done: 0} }}
	ss := l.Sessions(context.Background())
	if len(ss) != 2 || ss[0].ID != "c1" || ss[1].ID != "c2" {
		t.Fatalf("sessions %+v", ss)
	}
	if s := ss[0]; s.State != "working" || s.Tool != "mcp__ithildin__chats__search" || s.Cwd != "/work/app" {
		t.Errorf("running = %+v", s)
	}
	if s := ss[1]; s.State != "paused" || s.Activity != "" || s.WaitingFor != WaitInput ||
		!s.StateSince.Equal(time.Date(2026, 12, 10, 10, 5, 0, 0, time.UTC)) {
		t.Errorf("done = %+v", s)
	}
}

func TestTailWidensPastLongLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	big := `{"type":"progress","data":"` + strings.Repeat("x", 200<<10) + `"}`
	writeFile(t, path, jsonl(
		`{"type":"assistant","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"Read"}]}}`, big))
	l := &Live{tails: map[string]tailState{}}
	if st, ok := l.tail(path, tailLines, claudeTail); !ok || st.tool != "Read" {
		t.Fatalf("tail = %+v %v", st, ok)
	}
}

func TestParseLsof(t *testing.T) {
	dir := "/h/.codex/sessions"
	out := "p42\nfcwd\nn/h\nf31\nn/h/.codex/sessions/a.jsonl\np43\nf9\nn/h/.codex/sessions/a.jsonl\nn/h/.codex/state.sqlite\n"
	got := parseLsof([]byte(out), func(p string) bool { return strings.HasPrefix(p, dir+"/") && strings.HasSuffix(p, ".jsonl") })
	if len(got) != 1 || got[dir+"/a.jsonl"] != 42 {
		t.Fatalf("parseLsof = %v", got)
	}
}

func regWaiting(t *testing.T, dir string, id, status, waitingFor string) {
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": id, "cwd": "/work/demo", "status": status,
		"waitingFor": waitingFor, "statusUpdatedAt": 1000, "startedAt": 1000, "procStart": "unknown"}) // an unknown format trusts the pid
	writeFile(t, filepath.Join(dir, "sessions", id+".json"), string(b))
}

func toolUse(name, input string) string {
	return `{"type":"assistant","timestamp":"2026-12-10T10:00:00Z","message":{"content":[{"type":"tool_use","name":"` + name + `","input":` + input + `}]}}`
}

// Claude rewrites its registry in place: a read that catches it empty or
// half written keeps the session as it was (#276).
func TestLiveClaudeTornRegistry(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	reg := filepath.Join(cfg, "sessions", "s1.json")
	regWaiting(t, cfg, "s1", "idle", "")
	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return nil }}
	state := func() string {
		t.Helper()
		ss := l.Sessions(context.Background())
		if len(ss) == 0 {
			return "gone"
		}
		return ss[0].State
	}
	if got := state(); got != "paused" {
		t.Fatalf("readable = %s", got)
	}
	for _, torn := range []string{"", `{"pid":`} {
		writeFile(t, reg, torn)
		if got := state(); got != "paused" {
			t.Fatalf("torn %q = %s, want the state read before", torn, got)
		}
	}
	if err := os.Remove(reg); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "gone" {
		t.Fatalf("removed = %s", got)
	}
	// A file never read whole shows nothing until it is.
	writeFile(t, reg, "")
	if got := state(); got != "gone" {
		t.Fatalf("new torn = %s", got)
	}
}

func TestLiveClaudeWaitingFor(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	proj := filepath.Join(cfg, "projects", "-work-demo")
	regWaiting(t, cfg, "perm", "waiting", "permission prompt")
	writeFile(t, filepath.Join(proj, "perm.jsonl"), jsonl(toolUse("Bash", `{"command":"ls -la"}`)))
	regWaiting(t, cfg, "question", "waiting", "input needed")
	writeFile(t, filepath.Join(proj, "question.jsonl"), jsonl(toolUse("AskUserQuestion", `{"questions":[]}`)))
	regWaiting(t, cfg, "old-question", "waiting", "") // a Claude Code without waitingFor
	writeFile(t, filepath.Join(proj, "old-question.jsonl"), jsonl(toolUse("AskUserQuestion", `{"questions":[]}`)))
	regWaiting(t, cfg, "sub-perm", "waiting", "permission prompt")
	writeFile(t, filepath.Join(proj, "sub-perm.jsonl"), jsonl(toolUse("Agent", `{"description":"review"}`)))
	sub := filepath.Join(proj, "sub-perm", "subagents", "agent-a1.jsonl")
	writeFile(t, sub, jsonl(toolUse("Edit", `{"file_path":"/work/demo/a.go"}`)))
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	regWaiting(t, cfg, "dialog", "waiting", "dialog open")
	regWaiting(t, cfg, "done", "idle", "")

	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return nil }}
	got := map[string]Session{}
	for _, s := range l.Sessions(context.Background()) {
		got[s.ID] = s
	}
	want := map[string]struct{ waiting, tool, args string }{
		"perm":         {WaitPermission, "Bash", `{"command":"ls -la"}`},
		"question":     {WaitQuestion, "", ""},
		"old-question": {WaitQuestion, "", ""},
		"sub-perm":     {WaitPermission, "Edit", `{"file_path":"/work/demo/a.go"}`},
		"dialog":       {"", "", ""},
		"done":         {WaitInput, "", ""},
	}
	for id, w := range want {
		s, ok := got[id]
		var tool, args string
		if s.Ask != nil {
			tool, args = s.Ask.Tool, s.Ask.Args
		}
		if !ok || s.WaitingFor != w.waiting || tool != w.tool || args != w.args {
			t.Errorf("%s = %q ask %q %q, want %q %q %q", id, s.WaitingFor, tool, args, w.waiting, w.tool, w.args)
		}
	}
}

func TestLiveStateSince(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	path := filepath.Join(cfg, "projects", "-work-demo", "s.jsonl")
	regWaiting(t, cfg, "s", "busy", "")
	lines := []string{toolUse("Bash", `{}`)}
	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return nil }}
	poll := func(add string) time.Time {
		if add != "" {
			lines = append(lines, add)
		}
		writeFile(t, path, jsonl(lines...))
		ss := l.Sessions(context.Background())
		if len(ss) != 1 {
			t.Fatalf("sessions %+v", ss)
		}
		return ss[0].StateSince
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	if got := poll(""); !got.Equal(at("2026-12-10T10:00:00Z")) {
		t.Errorf("tool since %v", got)
	}
	if got := poll(`{"type":"user","timestamp":"2026-12-10T10:01:00Z","message":{"content":[]}}`); !got.Equal(at("2026-12-10T10:01:00Z")) {
		t.Errorf("model since %v, want the change to model", got)
	}
	if got := poll(`{"type":"api-request","timestamp":"2026-12-10T10:02:00Z"}`); !got.Equal(at("2026-12-10T10:01:00Z")) {
		t.Errorf("model since %v, want it kept while the state stays", got)
	}
}

// A background subagent writing on does not take the main session's prompt.
func TestLiveClaudeAskIgnoresBackgroundSubagent(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	proj := filepath.Join(cfg, "projects", "-work-demo")
	regWaiting(t, cfg, "s", "waiting", "permission prompt")
	writeFile(t, filepath.Join(proj, "s.jsonl"), jsonl(toolUse("Bash", `{"command":"make"}`)))
	sub := filepath.Join(proj, "s", "subagents", "agent-bg.jsonl")
	writeFile(t, sub, jsonl(toolUse("Read", `{}`)))
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return nil }}
	if ss := l.Sessions(context.Background()); len(ss) != 1 || ss[0].Ask == nil || ss[0].Ask.Tool != "Bash" {
		t.Fatalf("sessions %+v", ss)
	}
}

// A session not yet archived asks for a sync once per write: not before a
// Claude session has a transcript, not again for an unchanged one, and never
// once its thread is archived.
func TestSessionsWakeSyncOncePerWrite(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".claude")
	reg, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "c1", "status": "idle", "procStart": "unknown", "cwd": "/work/p"})
	if err := os.MkdirAll(filepath.Join(cfg, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "sessions", "1.json"), reg, 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := openTest(t)
	wakes := 0
	l := &Live{Home: home, Store: st, Wake: func() { wakes++ },
		CodexOpen: func(context.Context) map[string]int { return nil },
		DSHOpen:   func(context.Context, []string) map[string]int { return nil }}
	read := func() Session {
		t.Helper()
		ss := l.Sessions(context.Background())
		if len(ss) != 1 || ss[0].Key != "claude:c1" {
			t.Fatalf("sessions = %+v", ss)
		}
		return ss[0]
	}
	read()
	if wakes != 0 {
		t.Fatal("woke for a session without a transcript")
	}
	tr := filepath.Join(cfg, "projects", "-work-p", "c1.jsonl")
	if err := os.MkdirAll(filepath.Dir(tr), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(at time.Time) {
		t.Helper()
		if err := os.WriteFile(tr, []byte(`{"type":"user","message":{"content":"hi"}}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tr, at, at); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write(now)
	read()
	read()
	if wakes != 1 {
		t.Fatalf("wakes after a write and two reads = %d", wakes)
	}
	write(now.Add(time.Second))
	read()
	if wakes != 2 {
		t.Fatalf("wakes after a second write = %d", wakes)
	}
	if err := st.Put(context.Background(), thread("claude", "c1", "hi", Message{Role: "user", Text: "hi"}), "/work/p", "p", nil); err != nil {
		t.Fatal(err)
	}
	write(now.Add(2 * time.Second))
	if s := read(); s.Thread == 0 || s.Title != "hi" || wakes != 2 {
		t.Fatalf("archived session %+v, wakes %d", s, wakes)
	}
}

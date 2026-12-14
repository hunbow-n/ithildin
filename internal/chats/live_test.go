package chats

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// ownStart is this test process's start in the ps lstart format Claude writes.
func ownStart(t *testing.T) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(kp.Proc.P_starttime.Sec, 0).Format("Mon Jan _2 15:04:05 2006")
}

// shift moves an lstart time, as another time zone or another process would.
func shift(t *testing.T, start string, d time.Duration) string {
	v, err := time.Parse("Mon Jan _2 15:04:05 2006", start)
	if err != nil {
		t.Fatal(err)
	}
	return v.Add(d).Format("Mon Jan _2 15:04:05 2006")
}

func reg(t *testing.T, dir string, pid int, id, status, start string) {
	b, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": id, "cwd": "/work/demo", "status": status,
		"statusUpdatedAt": 1000, "startedAt": 1000, "procStart": start})
	writeFile(t, filepath.Join(dir, "sessions", fmt.Sprintf("%d-%s.json", pid, id)), string(b))
}

func TestLiveClaude(t *testing.T) {
	home := t.TempDir()
	profiles := filepath.Join(home, "profiles")
	cfg := filepath.Join(home, ".claude")
	me, start := os.Getpid(), ownStart(t)

	reg(t, cfg, me, "busy-tool", "busy", start)
	writeFile(t, filepath.Join(cfg, "projects", "-work-demo", "busy-tool.jsonl"), jsonl(
		`{"type":"user","message":{"content":"secret question"}}`,
		`{"type":"assistant","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"mcp__ithildin__gitlab__create_issue"}]}}`,
		`{"type":"mode"}`,
		`{"type":"user","message":{"content":[{"type":"tool_res`)) // still being written
	reg(t, cfg, me, "idle", "idle", start)
	reg(t, cfg, me, "asks", "waiting", start)
	reg(t, cfg, me, "reused-pid", "busy", "Mon Jan  1 00:00:00 2001")
	reg(t, cfg, me, "other-start", "busy", shift(t, start, 7*time.Minute))
	reg(t, cfg, me, "zone-shift", "idle", shift(t, start, 5*time.Hour+30*time.Minute))
	reg(t, cfg, 0, "no-pid", "busy", start)
	reg(t, cfg, 99999, "dead-pid", "busy", start) // above macOS pid_max
	reg(t, filepath.Join(profiles, "work", "config"), me, "in-profile", "busy", start)
	writeFile(t, filepath.Join(profiles, "work", "config", "projects", "-p", "in-profile.jsonl"), jsonl(
		`{"type":"assistant","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"Bash"}]}}`,
		`{"type":"api-request"}`))

	l := &Live{Home: home, ClaudeProfilesDir: profiles, CodexOpen: func(context.Context) []string { return nil }}
	got := map[string]Session{}
	for _, s := range l.Sessions(context.Background()) {
		got[s.ID] = s
	}
	if len(got) != 5 || got["zone-shift"].ID == "" {
		t.Fatalf("sessions %v, want busy-tool, idle, asks, in-profile, zone-shift", got)
	}
	if s := got["busy-tool"]; s.State != "working" || s.Activity != ActTool || s.Tool != "mcp__ithildin__gitlab__create_issue" || s.Project != "demo" {
		t.Errorf("busy-tool = %+v", s)
	}
	if s := got["idle"]; s.State != "paused" || s.Activity != "" {
		t.Errorf("idle = %+v", s)
	}
	if s := got["asks"]; s.State != "waiting" || s.Activity != ActUser {
		t.Errorf("asks = %+v", s)
	}
	if s := got["in-profile"]; s.Profile != "work" || s.Activity != ActModel || s.Tool != "" {
		t.Errorf("in-profile = %+v", s)
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "secret") {
		t.Errorf("message text leaked: %s", b)
	}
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

	l := &Live{Home: home, CodexOpen: func(context.Context) []string { return []string{running, done} }}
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
	if got := parseLsof([]byte(out), dir); len(got) != 1 || got[0] != dir+"/a.jsonl" {
		t.Fatalf("parseLsof = %v", got)
	}
}

func TestProcAliveSkipsZombie(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	pid := cmd.Process.Pid
	for i := 0; i < 100; i++ { // not reaped, so it turns into a zombie once it exits
		if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil && kp.Proc.P_stat == 5 {
			if procAlive(pid, "") {
				t.Fatal("a zombie counts as alive")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the child never became a zombie")
}

func regWaiting(t *testing.T, dir string, id, status, waitingFor string) {
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": id, "cwd": "/work/demo", "status": status,
		"waitingFor": waitingFor, "statusUpdatedAt": 1000, "startedAt": 1000, "procStart": ownStart(t)})
	writeFile(t, filepath.Join(dir, "sessions", id+".json"), string(b))
}

func toolUse(name, input string) string {
	return `{"type":"assistant","timestamp":"2026-12-10T10:00:00Z","message":{"content":[{"type":"tool_use","name":"` + name + `","input":` + input + `}]}}`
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

	l := &Live{Home: home, CodexOpen: func(context.Context) []string { return nil }}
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
	l := &Live{Home: home, CodexOpen: func(context.Context) []string { return nil }}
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
	l := &Live{Home: home, CodexOpen: func(context.Context) []string { return nil }}
	if ss := l.Sessions(context.Background()); len(ss) != 1 || ss[0].Ask == nil || ss[0].Ask.Tool != "Bash" {
		t.Fatalf("sessions %+v", ss)
	}
}

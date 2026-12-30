package server

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents/chattest"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// The test binary plays claude -p for the native chat when ITHIL_FAKE_CHAT
// is set.
func TestMain(m *testing.M) {
	if os.Getenv("ITHIL_FAKE_CHAT") != "" {
		chattest.Fake()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type chatEnv struct {
	*env
	home, work string
}

// chatSetup is a daemon whose Claude (a fake in the home's PATH) is
// connected to Ithildin and trusts work.
func chatSetup(t *testing.T) *chatEnv {
	home := t.TempDir()
	t.Setenv("ITHIL_AGENTS_HOME", home)
	t.Setenv("ITHIL_CHATS_HOME", home)
	t.Setenv("ITHIL_FAKE_CHAT", "1")
	t.Setenv("FAKE_CHAT_BIN", os.Args[0])
	e := setup(t)
	t.Cleanup(e.d.closeChats)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1\" in\nplugin) echo '[]';;\n-p) exec \"$FAKE_CHAT_BIN\" -test.run='^$' \"$@\";;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, tok, err := e.d.Store.AddAgent("claude", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	work, _ := filepath.EvalSymlinks(t.TempDir())
	cfg, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{"ithildin": map[string]any{"type": "http", "url": "http://x/mcp", "headers": map[string]string{"Authorization": "Bearer " + tok}}},
		"projects":   map[string]any{work: map[string]any{"hasTrustDialogAccepted": true}}})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return &chatEnv{env: e, home: home, work: work}
}

// chatEvents reads a chat's stream into a channel until it ends.
func (e *chatEnv) chatEvents(t *testing.T, id string) <-chan map[string]any {
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/chat/"+id+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	ch := make(chan map[string]any, 1000)
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				_ = json.Unmarshal([]byte(data), &m)
				ch <- m
			}
		}
	}()
	t.Cleanup(func() { resp.Body.Close() })
	return ch
}

// until returns the first event of type typ, failing after a while.
func until(t *testing.T, ch <-chan map[string]any, typ string, seen func(map[string]any)) map[string]any {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-ch:
			if !ok {
				t.Fatalf("the stream ended before %s", typ)
			}
			if seen != nil {
				seen(m)
			}
			if m["type"] == typ {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s", typ)
		}
	}
}

func (e *chatEnv) pending(t *testing.T, tool string) hub.Pending {
	t.Helper()
	for range 200 {
		for _, p := range e.d.Hub.Approvals.List() {
			if p.Tool == tool {
				return p
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s in the queue", tool)
	return hub.Pending{}
}

func TestNativeChat(t *testing.T) {
	e := chatSetup(t)
	if err := e.d.Store.SetSecret("chat/key", "correcthorsebatterystaple", ""); err != nil {
		t.Fatal(err)
	}
	e.d.rebuildMasker()
	var c map[string]any
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work}, &c); code != 200 || c["state"] != "running" {
		t.Fatalf("start = %d %v", code, c)
	}
	id, thread := c["id"].(string), c["thread"].(string)
	if !threadRe.MatchString(thread) || c["agent"] != "claude/chat-"+id {
		t.Fatalf("chat %v", c)
	}
	rec, _ := e.d.chatRecord(id)
	if a, ok := e.d.Store.ActiveAgent(rec.Agent); !ok || a.Parent == "" {
		t.Fatalf("the chat's token is not a child: %v", a)
	}
	ev := e.chatEvents(t, id)
	input := func(text string) {
		t.Helper()
		if code := e.api(t, "POST", "/api/chat/"+id+"/input", map[string]any{"text": text}, nil); code != 200 {
			t.Fatalf("input %q = %d", text, code)
		}
	}

	// Two turns: the owner's message echoed in order, then the answer.
	for _, text := range []string{"hi", "again"} {
		input(text)
		if u := until(t, ev, "user", nil); u["session_id"] != thread {
			t.Fatalf("echo %v", u)
		}
		if r := until(t, ev, "result", nil); r["result"] != "echo:"+text {
			t.Fatalf("result %v", r)
		}
	}

	// A permission prompt waits in the queue, bound to the chat's session.
	input("tool")
	p := e.pending(t, "Bash")
	if p.Session != "claude:"+thread || p.Server != "claude" || !strings.HasSuffix(p.Agent, "/chat-"+id) {
		t.Fatalf("pending %+v", p)
	}
	if code := e.api(t, "POST", "/api/chat/"+id+"/input", map[string]any{"text": "more"}, nil); code != http.StatusConflict {
		t.Errorf("input during a turn = %d", code)
	}
	e.api(t, "POST", "/api/approvals/"+p.ID, map[string]any{"allow": false}, nil)
	if r := until(t, ev, "result", nil); !strings.Contains(r["result"].(string), `"deny"`) {
		t.Fatalf("deny %v", r)
	}
	input("tool")
	p = e.pending(t, "Bash")
	e.api(t, "POST", "/api/approvals/"+p.ID, map[string]any{"allow": true}, nil)
	if r := until(t, ev, "result", nil); !strings.Contains(r["result"].(string), `"allow"`) || !strings.Contains(r["result"].(string), "touch x") {
		t.Fatalf("allow %v", r)
	}

	// A question comes back with the owner's answer.
	input("ask")
	p = e.pending(t, "AskUserQuestion")
	if len(p.Questions) != 1 {
		t.Fatalf("questions %+v", p)
	}
	if code := e.api(t, "POST", "/api/approvals/"+p.ID+"/answer", map[string]any{"answers": []hub.Reply{{Options: []int{1}}}}, nil); code != 200 {
		t.Fatalf("answer = %d", code)
	}
	if r := until(t, ev, "result", nil); !strings.Contains(r["result"].(string), `"Which color?":"blue"`) {
		t.Fatalf("answer %v", r)
	}

	// An interrupt withdraws the prompt; the process stays for the next turn.
	input("hang")
	p = e.pending(t, "Bash")
	if code := e.api(t, "POST", "/api/chat/"+id+"/interrupt", nil, nil); code != 200 {
		t.Fatalf("interrupt = %d", code)
	}
	if r := until(t, ev, "result", nil); r["subtype"] != "error_during_execution" {
		t.Fatalf("interrupt %v", r)
	}
	for range 100 {
		if len(e.d.Hub.Approvals.List()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if l := e.d.Hub.Approvals.List(); len(l) != 0 {
		t.Fatalf("withdrawn prompt still queued: %+v", l)
	}

	// Streamed text: a secret never shows, not even in part.
	input("stream:the key is correcthorsebatterystaple, keep it")
	var text string
	until(t, ev, "result", func(m map[string]any) {
		b, _ := json.Marshal(m)
		if strings.Contains(string(b), "correcth") {
			t.Fatalf("a secret leaked: %s", b)
		}
		if m["type"] == "chat_text" {
			if r, ok := m["replace"].(string); ok {
				text = r
			}
			a, _ := m["append"].(string)
			text += a
			if strings.Contains(text, "corr") {
				t.Fatalf("a secret shows in part: %q", text)
			}
		}
	})
	if !strings.HasPrefix(text, "the key is ") || !strings.HasSuffix(text, ", keep it") {
		t.Errorf("streamed %q", text)
	}

	// A second chat on the same thread is refused while this one runs.
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "thread": thread}, &c); code != http.StatusConflict ||
		!strings.Contains(c["error"].(string), "another Ithildin chat") {
		t.Errorf("second writer = %d %v", code, c)
	}

	// Stop ends the process and the token's file; resume continues the thread.
	if code := e.api(t, "POST", "/api/chat/"+id+"/stop", nil, &c); code != 200 || c["state"] != "stopped" {
		t.Fatalf("stop = %d %v", code, c)
	}
	until(t, ev, "chat_ended", nil)
	if _, err := os.Stat(filepath.Join(e.d.Dir, "sessions", id+".mcp.json")); !os.IsNotExist(err) {
		t.Errorf("token file after stop: %v", err)
	}
	if code := e.api(t, "POST", "/api/chat/"+id+"/input", map[string]any{"text": "hi"}, nil); code != http.StatusConflict {
		t.Errorf("input to a stopped chat = %d", code)
	}
	if code := e.api(t, "POST", "/api/chat/"+id+"/resume", nil, &c); code != 200 || c["state"] != "running" || c["thread"] != thread {
		t.Fatalf("resume = %d %v", code, c)
	}
	ev = e.chatEvents(t, id)
	input("hi")
	if u := until(t, ev, "user", nil); u["session_id"] != thread {
		t.Fatalf("resumed on another thread: %v", u)
	}
}

// A thread live in another process is not continued: Claude would let both
// write, and the transcript would fork.
func TestNativeChatRefusesASecondWriter(t *testing.T) {
	e := chatSetup(t)
	thread := newUUID()
	reg, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": thread, "cwd": e.work, "status": "idle", "procStart": "unknown"})
	path := filepath.Join(e.home, ".claude", "sessions", strconv.Itoa(os.Getpid())+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, reg, 0o644); err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "thread": thread}, &c); code != http.StatusConflict ||
		!strings.Contains(c["error"].(string), "this thread is open in") {
		t.Fatalf("start on a live thread = %d %v", code, c)
	}
	if len(e.d.Store.Snapshot().Chats) != 0 {
		t.Error("a refused start left a record")
	}
	os.Remove(path)
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "thread": thread}, &c); code != 200 {
		t.Fatalf("start on a free thread = %d %v", code, c)
	}
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "thread": "--help"}, &c); code != http.StatusConflict {
		t.Errorf("a thread that is not an id = %d", code)
	}
}

// A daemon restart leaves no chat running in the record, and an old one is
// forgotten with its token.
func TestRecoverChats(t *testing.T) {
	e := setup(t)
	a, _, _ := e.d.Store.AddAgent("claude", []string{"*"}, 0)
	old := time.Now().Add(-chatRetention - time.Hour)
	_ = e.d.Store.Update(func(st *vault.State) error {
		child, _, err := st.AddChild(a.ID, "chat-old", []string{"*"}, nil, nil, 0)
		st.Chats = []vault.Session{{ID: "run", Engine: chatEngine, State: chatRunning, Updated: time.Now()},
			{ID: "old", Engine: chatEngine, Agent: child.ID, State: chatStopped, Updated: old}}
		return err
	})
	if err := e.d.recoverChats(); err != nil {
		t.Fatal(err)
	}
	st := e.d.Store.Snapshot()
	if len(st.Chats) != 1 || st.Chats[0].State != chatStopped || st.Chats[0].Error == "" {
		t.Fatalf("chats %+v", st.Chats)
	}
	for _, ag := range st.Agents {
		if _, ok := e.d.Store.ActiveAgent(ag.ID); ok && ag.Name == "claude/chat-old" {
			t.Error("the old chat's token is still active")
		}
	}
}

// A tool's input does not stream in part: it comes whole with the message.
func TestChatLogSkipsPartialToolInput(t *testing.T) {
	l := newChatLog(func(s string) string { return s }, func(s string) int { return len(s) })
	for _, line := range []string{
		`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"co"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`,
	} {
		l.add([]byte(line))
	}
	evs, _, _, _, _ := l.since(0)
	if len(evs) != 2 || strings.Contains(string(evs[0])+string(evs[1]), "chat_text") || strings.Contains(string(evs[1]), "partial_json") {
		t.Fatalf("events %q", evs)
	}
}

// A start that fails leaves no record and no token; a value that reads as
// a flag is refused before anything runs.
func TestNativeChatFailedStartLeavesNothing(t *testing.T) {
	e := chatSetup(t)
	agentsBefore := len(e.d.Store.Snapshot().Agents)
	var c map[string]any
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": t.TempDir()}, &c); code != http.StatusConflict ||
		!strings.Contains(c["error"].(string), "does not trust") {
		t.Fatalf("untrusted = %d %v", code, c)
	}
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "model": "--dangerously-skip-permissions"}, &c); code != http.StatusConflict {
		t.Fatalf("flag as model = %d %v", code, c)
	}
	st := e.d.Store.Snapshot()
	active := 0
	for _, a := range st.Agents {
		if _, ok := e.d.Store.ActiveAgent(a.ID); ok {
			active++
		}
	}
	if len(st.Chats) != 0 || active != agentsBefore {
		t.Fatalf("left %d chats, %d active tokens (was %d)", len(st.Chats), active, agentsBefore)
	}
}

// A resume right after the process died runs, and the old run's end does
// not mark the new one stopped.
func TestNativeChatResumeAfterACrash(t *testing.T) {
	e := chatSetup(t)
	var c map[string]any
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work}, &c); code != 200 {
		t.Fatalf("start = %d %v", code, c)
	}
	id := c["id"].(string)
	old := e.d.chat.run(id)
	e.api(t, "POST", "/api/chat/"+id+"/input", map[string]any{"text": "die"}, nil)
	for range 500 {
		if code := e.api(t, "POST", "/api/chat/"+id+"/resume", nil, &c); code != 200 {
			t.Fatalf("resume = %d %v", code, c)
		}
		if r := e.d.chat.run(id); r != nil && r != old {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	rec, _ := e.d.chatRecord(id)
	if r := e.d.chat.run(id); r == nil || r == old || rec.State != chatRunning {
		t.Fatalf("after the resume: run %v, state %s %q", r, rec.State, rec.Error)
	}
}

// A protected chat runs under a held anchor; a turn and an allow each pass
// the route check first, and a refused turn sends nothing (#151).
func TestNativeChatProtected(t *testing.T) {
	e := chatSetup(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	config := "EXPECTED_EGRESS=192.0.2.1\nPF_ANCHOR=tunlock\n"
	sum := sha256.Sum256([]byte(config))
	good := "mode=protected\nphase=open\negress_ok=1\nstale=0\nverdict=protected\nreason=ok\nconfig=" + hex.EncodeToString(sum[:]) + "\n"
	bad := strings.Replace(good, "verdict=protected\nreason=ok", "verdict=unprotected\nreason=config_mismatch", 1)
	setState := func(s string) {
		t.Helper()
		if err := os.WriteFile(state, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setState(good)
	c := e.d.claude
	c.Tunlock, c.TunlockConfig, c.Self = filepath.Join(dir, "tunlock"), filepath.Join(dir, "tunlock.conf"), filepath.Join(dir, "ithil")
	for path, body := range map[string]string{
		c.Tunlock: "#!/bin/sh\n# RUN_USAGE='tunlock run [--hold] -- command'\ncase $1 in\n" +
			"status) cat '" + state + "' ;;\nconfig) cat \"$TUNLOCK_CONF\" ;;\n" +
			"run) shift; [ \"$1\" = --hold ] && { echo hold >> '" + dir + "/holds'; shift; }; shift; exec \"$@\" ;;\nesac\n",
		c.TunlockConfig: config,
		c.Self:          "#!/bin/sh\necho held\nwhile :; do sleep 1; done\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.d.Store.Update(func(st *vault.State) error {
		if st.ClaudeProfiles == nil {
			st.ClaudeProfiles = map[string]vault.ClaudeProfile{}
		}
		st.ClaudeProfiles["work"] = vault.ClaudeProfile{Name: "work", TunlockConfigText: config}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg := vault.ClaudeProfileDir(e.d.Dir, "work")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(e.home, ".claude.json"))
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	var ch map[string]any
	if code := e.api(t, "POST", "/api/chat", map[string]any{"dir": e.work, "profile": "work", "protected": true}, &ch); code != 200 || ch["state"] != "running" {
		t.Fatalf("start = %d %v", code, ch)
	}
	id := ch["id"].(string)
	rec, _ := e.d.chatRecord(id)
	var hold struct{ PID int }
	b, _ = os.ReadFile(filepath.Join(c.Dir, "sessions", rec.ID+".hold"))
	if err := json.Unmarshal(b, &hold); err != nil || hold.PID <= 0 || syscall.Kill(hold.PID, 0) != nil {
		t.Fatalf("no live anchor: %s %v", b, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(hold.PID, syscall.SIGKILL) })
	if holds, _ := os.ReadFile(filepath.Join(dir, "holds")); string(holds) != "hold\n" {
		t.Fatalf("holds %q", holds)
	}
	ev := e.chatEvents(t, id)
	input := func(text string) int {
		return e.api(t, "POST", "/api/chat/"+id+"/input", map[string]any{"text": text}, nil)
	}
	if code := input("hi"); code != 200 {
		t.Fatalf("held input = %d", code)
	}
	if r := until(t, ev, "result", nil); r["result"] != "echo:hi" {
		t.Fatalf("result %v", r)
	}

	// The route goes away: the turn is refused and nothing reaches Claude.
	setState(bad)
	if code := input("lost"); code != http.StatusConflict {
		t.Fatalf("input without the route = %d", code)
	}
	setState(good)
	if code := input("back"); code != 200 {
		t.Fatalf("input with the route back = %d", code)
	}
	if u := until(t, ev, "user", nil); !strings.Contains(fmt.Sprint(u["message"]), "back") {
		t.Fatalf("the refused turn reached Claude: %v", u)
	}
	until(t, ev, "result", nil)

	// An allow while the route is gone denies the call.
	if code := input("tool"); code != 200 {
		t.Fatalf("tool input = %d", code)
	}
	p := e.pending(t, "Bash")
	setState(bad)
	e.api(t, "POST", "/api/approvals/"+p.ID, map[string]any{"allow": true}, nil)
	if r := until(t, ev, "result", nil); strings.Contains(r["result"].(string), `"allow"`) {
		t.Fatalf("allowed without the route: %v", r)
	}
	setState(good)

	// The anchor killed outright: the chat ends with the reason.
	if err := syscall.Kill(hold.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec, _ = e.d.chatRecord(id)
		if rec.State != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("an unheld chat runs on")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(rec.Error, "no longer holds") {
		t.Errorf("chat ended %s: %q", rec.State, rec.Error)
	}
}

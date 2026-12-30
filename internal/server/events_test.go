package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDiffSessions(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	a := chats.Session{Source: "claude", ID: "a", State: "working", Activity: chats.ActModel, StateSince: at, Last: at, Agent: "office/s-1"}
	b := chats.Session{Source: "codex", ID: "b", State: "paused", WaitingFor: chats.WaitInput, StateSince: at}
	prev, evs := diffSessions(nil, []chats.Session{a, b})
	if len(evs) != 2 {
		t.Fatalf("first poll: %+v", evs)
	}
	if !slices.ContainsFunc(evs, func(e SessionEvent) bool { return e.Agent == "office/s-1" }) {
		t.Fatalf("an event must name the session's agent: %+v", evs)
	}
	a.Last, a.Title = at.Add(time.Minute), "renamed"
	if _, evs = diffSessions(prev, []chats.Session{a, b}); len(evs) != 0 {
		t.Errorf("a write alone sent %+v", evs)
	}
	a.State, a.Activity, a.WaitingFor, a.StateSince = "waiting", chats.ActUser, chats.WaitPermission, at.Add(time.Minute)
	_, evs = diffSessions(prev, []chats.Session{a})
	want := []SessionEvent{
		{Session: "claude:a", Key: "claude:a", State: "waiting", Activity: chats.ActUser, WaitingFor: chats.WaitPermission, StateSince: at.Add(time.Minute), Agent: "office/s-1"},
		{Session: "codex:b", Key: "codex:b", State: "ended"},
	}
	if len(evs) != 2 || evs[0] != want[0] || evs[1] != want[1] {
		t.Errorf("events = %+v", evs)
	}
	// A thread bound after the session showed up is a change of its own:
	// Qwen stays working, so nothing else would tell the client.
	q := chats.Session{Source: "qwen", ID: "q", State: "working", StateSince: at}
	prev, _ = diffSessions(nil, []chats.Session{q})
	q.Thread = 7
	if _, evs = diffSessions(prev, []chats.Session{q}); len(evs) != 1 || evs[0].Thread != 7 || evs[0].Key != "qwen:q" {
		t.Errorf("late thread: %+v", evs)
	}
}

// One session open in two processes is one entry: the copy that sorts first
// in chats__active order, until the last copy ends (#271).
func TestDiffSessionsCopies(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	busy := chats.Session{Source: "claude", ID: "same", PID: 1, State: "working", Activity: chats.ActModel, StateSince: at, Started: at}
	idle := chats.Session{Source: "claude", ID: "same", PID: 2, State: "paused", WaitingFor: chats.WaitInput, StateSince: at, Started: at.Add(time.Minute)}
	prev, evs := diffSessions(nil, []chats.Session{idle, busy})
	if len(evs) != 1 || evs[0].State != "working" {
		t.Fatalf("first poll = %+v", evs)
	}
	for range 3 {
		if prev, evs = diffSessions(prev, []chats.Session{idle, busy}); len(evs) != 0 {
			t.Fatalf("unchanged copies sent %+v", evs)
		}
	}
	// markApprovals leaves a marked copy where it was: it wins all the same.
	asks := idle
	asks.State, asks.Activity, asks.WaitingFor, asks.Approval = "waiting", chats.ActApproval, "", "r1"
	if prev, evs = diffSessions(prev, []chats.Session{busy, asks}); len(evs) != 1 || evs[0].State != "waiting" || evs[0].Approval != "r1" {
		t.Fatalf("approval on the second copy = %+v", evs)
	}
	if prev, evs = diffSessions(prev, []chats.Session{idle}); len(evs) != 1 || evs[0].State != "paused" {
		t.Fatalf("one copy left = %+v", evs)
	}
	if _, evs = diffSessions(prev, nil); len(evs) != 1 || evs[0].State != "ended" || evs[0].Key != "claude:same" {
		t.Fatalf("all copies gone = %+v", evs)
	}
}

// sseReader yields the data of each event on a stream; the channel closes
// when the stream ends.
func sseReader(resp *http.Response) <-chan SessionEvent {
	ch := make(chan SessionEvent, 16)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var ev SessionEvent
				_ = json.Unmarshal([]byte(data), &ev)
				ch <- ev
			}
		}
	}()
	return ch
}

func next(t *testing.T, ch <-chan SessionEvent) SessionEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("stream ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return SessionEvent{}
}

func TestEventsStream(t *testing.T) {
	step := eventStep
	eventStep = 20 * time.Millisecond
	t.Cleanup(func() { eventStep = step })
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	reg, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "s1", "status": "busy", "procStart": "unknown"})
	path := filepath.Join(home, ".claude", "sessions", "s1.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, reg, 0o644); err != nil {
		t.Fatal(err)
	}
	open := func(tok string) *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	_, other, _ := e.d.Store.AddAgent("other", []string{"fake"}, 0)
	if resp := open(other); resp.StatusCode != http.StatusForbidden {
		t.Errorf("token without chats: status %d", resp.StatusCode)
	}
	if resp := open("ith_bad"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: status %d", resp.StatusCode)
	}

	agent, tok, err := e.d.Store.AddAgent("office", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp := open(tok)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	evs := sseReader(resp)
	if ev := next(t, evs); ev.Session != "claude:s1" || ev.State != "working" {
		t.Fatalf("snapshot = %+v", ev)
	}

	// An idle copy of the session in a second process changes nothing (#271).
	sleep := exec.Command("sleep", "30")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleep.Process.Kill(); _ = sleep.Wait() })
	copyReg, _ := json.Marshal(map[string]any{"pid": sleep.Process.Pid, "sessionId": "s1", "status": "idle", "procStart": "unknown"})
	tmp := filepath.Join(filepath.Dir(path), "copy.json.tmp") // renamed whole: a poll must not catch it half written
	if err := os.WriteFile(tmp, copyReg, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(filepath.Dir(path), "copy.json")); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-evs:
		t.Fatalf("a second copy sent %+v", ev)
	case <-time.After(300 * time.Millisecond): // fifteen polls
	}

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	p := &hub.Pending{Server: "fake", Tool: "write", Session: "claude:s1"}
	go func() { _ = e.d.Hub.Approvals.Request(ctx, p) }()
	ev := next(t, evs)
	pending := e.d.Hub.Approvals.List()
	if len(pending) != 1 || ev.State != "waiting" || ev.Activity != chats.ActApproval || ev.Approval != pending[0].ID {
		t.Fatalf("approval event = %+v, pending %+v", ev, pending)
	}
	e.d.Hub.Approvals.Decide(pending[0].ID, false)
	if ev := next(t, evs); ev.State != "working" || ev.Approval != "" {
		t.Fatalf("decision event = %+v", ev)
	}

	if _, err := e.d.Store.RevokeAgent(agent.ID, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-evs:
		if ok {
			t.Fatal("event after revoke")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream open after revoke")
	}
	// Shutdown ends open streams, or it would wait for them.
	_, tok2, _ := e.d.Store.AddAgent("office2", []string{"chats:active"}, 0)
	evs = sseReader(open(tok2))
	next(t, evs)
	e.d.stopEvents()
	for range evs {
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		e.d.watch.mu.Lock()
		idle := e.d.watch.stop == nil
		e.d.watch.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sessions still polled without subscribers")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEventsStreamSendsAgentApprovals(t *testing.T) {
	t.Setenv("ITHIL_CHATS_HOME", t.TempDir())
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	office, tok, _ := e.d.Store.AddAgent("office", []string{"chats", "fake", "ithil:agent_approvals"}, 0)
	_, childTok, err := e.d.Store.AddChild(office.ID, "e1", []string{"fake"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	lists := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		kind := ""
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				kind = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok && kind == "approvals" {
				lists <- v
			}
		}
	}()
	next := func() string {
		select {
		case v := <-lists:
			return v
		case <-time.After(5 * time.Second):
			t.Fatal("no approvals event")
			return ""
		}
	}
	if v := next(); v != "[]" {
		t.Fatalf("first approvals event %s", v)
	}
	go func() {
		_, _ = e.client(t, childTok).CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
	}()
	var got []struct{ ID, Agent string }
	if err := json.Unmarshal([]byte(next()), &got); err != nil || len(got) != 1 || got[0].Agent != "office/e1" {
		t.Fatalf("pending %+v: %v", got, err)
	}
	e.api(t, "POST", "/api/approvals/"+got[0].ID, map[string]bool{"allow": false}, nil)
	if v := next(); v != "[]" {
		t.Fatalf("after the decision %s", v)
	}
}

// A Qwen session shows up before the archive has it: the live read asks for
// a sync, and the stream sends the thread once it is bound, with no request
// from the client. A reconnect starts from the bound snapshot.
func TestEventsBindThreadLate(t *testing.T) {
	step, gap := eventStep, syncWakeGap
	eventStep, syncWakeGap = 20*time.Millisecond, 0
	t.Cleanup(func() { eventStep, syncWakeGap = step, gap })
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	dir := filepath.Join(home, ".qwen", "projects", "p", "chats")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","timestamp":"2026-12-12T10:00:00Z","cwd":"/tmp/p","message":{"role":"user","parts":[{"text":"fix the build"}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "q1.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	// Nothing to import here: it must not hold the other session back.
	if err := os.WriteFile(filepath.Join(dir, "q2.jsonl"), []byte("not json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, tok, err := e.d.Store.AddAgent("office", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	open := func() <-chan SessionEvent {
		req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return sseReader(resp)
	}
	evs := open()
	snap := map[string]SessionEvent{}
	for range 2 {
		ev := next(t, evs)
		snap[ev.Key] = ev
	}
	if ev := snap["qwen:q1"]; ev.Session != "qwen:q1" || ev.Thread != 0 {
		t.Fatalf("snapshot before sync = %+v", snap)
	}
	if len(e.d.syncWake) != 1 {
		t.Fatal("the live read did not ask for a sync")
	}

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.d.syncChats(ctx); close(done) }()
	var bound SessionEvent
	select {
	case bound = <-evs:
	case <-time.After(1500 * time.Millisecond): // the periodic first sync waits 2 s
		t.Fatal("no event after the session was archived")
	}
	stop()
	<-done
	th, err := e.d.Chats.FindThread(context.Background(), "qwen:q1")
	if err != nil || bound.Key != "qwen:q1" || bound.Thread != th.ID || bound.State != "working" {
		t.Fatalf("bound event %+v, thread %+v, %v", bound, th, err)
	}
	if byID, err := e.d.Chats.FindThread(context.Background(), fmt.Sprint(th.ID)); err != nil || byID.ID != th.ID {
		t.Fatalf("numeric id: %+v, %v", byID, err)
	}
	// chats__active gets the title with the thread, not a minute later.
	for _, s := range e.d.sessions(context.Background()) {
		if s.Key == "qwen:q1" && (s.Thread != th.ID || s.Title != "fix the build") {
			t.Errorf("active after the sync = %+v", s)
		}
	}

	// Unchanged sessions ask for nothing more, however often they are read.
	time.Sleep(10 * eventStep)
	if len(e.d.syncWake) != 0 {
		t.Fatal("repeated reads ask for repeated syncs")
	}

	again := open()
	snap = map[string]SessionEvent{}
	for range 2 {
		ev := next(t, again)
		snap[ev.Key] = ev
	}
	if snap["qwen:q1"].Thread != th.ID || snap["qwen:q2"].Key != "qwen:q2" || snap["qwen:q2"].Thread != 0 {
		t.Fatalf("snapshot after reconnect = %+v", snap)
	}
}

// listReader yields each session list on the admin stream.
func listReader(t *testing.T, resp *http.Response) <-chan []chats.Session {
	t.Helper()
	ch := make(chan []chats.Session, 16)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<20)
		event := ""
		for sc.Scan() {
			line := sc.Text()
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				event = name
			} else if data, ok := strings.CutPrefix(line, "data: "); ok && event == "sessions" {
				var ss []chats.Session
				if err := json.Unmarshal([]byte(data), &ss); err != nil || ss == nil {
					t.Errorf("list %q: %v", data, err)
				}
				ch <- ss
			}
		}
	}()
	return ch
}

func nextList(t *testing.T, ch <-chan []chats.Session) []chats.Session {
	t.Helper()
	select {
	case ss, ok := <-ch:
		if !ok {
			t.Fatal("stream ended")
		}
		return ss
	case <-time.After(5 * time.Second):
		t.Fatal("no list")
	}
	return nil
}

// untilList skips lists until ok accepts one.
func untilList(t *testing.T, ch <-chan []chats.Session, ok func([]chats.Session) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if ok(nextList(t, ch)) {
			return
		}
	}
	t.Fatal("no expected list")
}

func quiet(t *testing.T, ch <-chan []chats.Session) {
	t.Helper()
	select {
	case ss := <-ch:
		t.Fatalf("unchanged sessions sent %+v", ss)
	case <-time.After(200 * time.Millisecond): // ten polls
	}
}

func TestAdminEventsStream(t *testing.T) {
	step := eventStep
	eventStep = 20 * time.Millisecond
	t.Cleanup(func() { eventStep = step })
	home := t.TempDir()
	t.Setenv("ITHIL_CHATS_HOME", home)
	e := setup(t)
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	register := func(file string, pid int, status string, at int64) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"pid": pid, "sessionId": "s1", "status": status, "statusUpdatedAt": at, "procStart": "unknown"})
		// Write and rename: a poll must not catch a new file half written (#276).
		tmp := filepath.Join(dir, file+".tmp")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, file)); err != nil {
			t.Fatal(err)
		}
	}
	register("a.json", os.Getpid(), "busy", 1000)
	open := func(tok string) *http.Response {
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if resp := open("itha_bad"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: status %d", resp.StatusCode)
	}
	_, agentTok, _ := e.d.Store.AddAgent("office", []string{"chats"}, 0)
	if resp := open(agentTok); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("agent token: status %d", resp.StatusCode)
	}

	resp := open(e.admin)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lists := listReader(t, resp)
	if ss := nextList(t, lists); len(ss) != 1 || ss[0].Key != "claude:s1" || ss[0].State != "working" {
		t.Fatalf("snapshot = %+v", ss)
	}
	// A status write that changes nothing but the time is not a change.
	register("a.json", os.Getpid(), "busy", 2000)
	quiet(t, lists)
	register("a.json", os.Getpid(), "idle", 3000)
	if ss := nextList(t, lists); len(ss) != 1 || ss[0].State != "paused" {
		t.Fatalf("after idle = %+v", ss)
	}

	// The same session in a second process is a second row, and stays put.
	sleep := exec.Command("sleep", "30")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleep.Process.Kill(); _ = sleep.Wait() })
	register("b.json", sleep.Process.Pid, "busy", 4000)
	if ss := nextList(t, lists); len(ss) != 2 || ss[0].Key != ss[1].Key || ss[0].PID == ss[1].PID {
		t.Fatalf("two processes = %+v", ss)
	}
	quiet(t, lists)

	// A second subscriber gets the current list at once, from the same poll.
	if ss := nextList(t, listReader(t, open(e.admin))); len(ss) != 2 {
		t.Fatalf("second snapshot = %+v", ss)
	}

	// The approval mark and its removal are changes.
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		_ = e.d.Hub.Approvals.Request(ctx, &hub.Pending{Server: "fake", Tool: "write", Session: "claude:s1"})
	}()
	ss := nextList(t, lists)
	if !slices.ContainsFunc(ss, func(s chats.Session) bool { return s.Approval != "" && s.Request != nil }) {
		t.Fatalf("approval mark = %+v", ss)
	}
	stop()
	untilList(t, lists, func(ss []chats.Session) bool { return len(ss) == 2 && ss[0].Approval == "" && ss[1].Approval == "" })

	// Ended sessions leave an empty list, not null.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	untilList(t, lists, func(ss []chats.Session) bool { return len(ss) == 0 })

	// Shutdown ends the stream, and the poll stops with its last subscriber.
	e.d.stopEvents()
	for range lists {
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		e.d.watch.mu.Lock()
		idle := e.d.watch.stop == nil && e.d.watch.list == nil
		e.d.watch.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sessions still polled without subscribers")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAdminEventsArchiveOff(t *testing.T) {
	t.Setenv("ITHIL_CHATS", "0")
	e := setup(t)
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("archive off: status %d", resp.StatusCode)
	}
}

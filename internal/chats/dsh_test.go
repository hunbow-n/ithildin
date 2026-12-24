package chats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// writeDSHSession writes a made-up session log the way dsh does: one zstd
// frame per appended batch, here with a torn last frame.
func writeDSHSession(t *testing.T, home string) string {
	t.Helper()
	dir := filepath.Join(home, ".dsh", "sessions", "--work-garden--", "session-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	batches := []string{
		`{"type":"session","version":4,"id":"session-1","createdAt":1000,"cwd":"/work/garden","isSeeded":false,"delegationDepth":0}` + "\n" +
			`{"type":"system/message","seq":0,"time":1001,"data":{"turn":0,"step":0,"message":{"role":"system","content":[{"type":"text","text":"You are a helpful agent"}],"id":"m0"}}}` + "\n",
		`{"type":"user/message","seq":1,"time":1100,"data":{"content":[{"type":"text","text":"Сегодня 1 мая"}],"source":{"kind":"time-context"},"role":"user","id":"m1"}}` + "\n" +
			`{"type":"user/message","seq":2,"time":1110,"data":{"content":[{"type":"text","text":"Как настроить автополив томатов?"}],"source":{"kind":"user"},"role":"user","id":"m2"}}` + "\n" +
			`{"type":"request/context","seq":3,"time":1150,"data":{"provider":"local","model":"model-x","contextWindow":1000}}` + "\n",
		`{"type":"assistant/message","seq":4,"time":1200,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"reasoning","text":"Нужен план"},{"type":"tool-call","id":"c1","name":"read","arguments":"{\"path\":\"plan.md\"}"}],"source":{"kind":"model","provider":"local","model":"model-x"},"id":"m3"}}}` + "\n" +
			`{"type":"tool/call","seq":5,"time":1201,"data":{"callId":"c1","name":"read","arguments":"{}"}}` + "\n" +
			`{"type":"tool/result","seq":6,"time":1210,"data":{"turn":1,"step":1,"message":{"role":"tool","source":{"kind":"tool","callId":"c1"},"toolCallId":"c1","content":[{"type":"text","text":"капельный полив"}],"isError":false,"id":"m4"}}}` + "\n" +
			`{"type":"assistant/message","seq":7,"time":1300,"data":{"turn":1,"step":2,"message":{"role":"assistant","content":[{"type":"text","text":"Поставьте капельницы под каждый куст."}],"source":{"kind":"model","provider":"local","model":"model-x"},"id":"m5"}}}` + "\n" +
			`{"type":"session/title","seq":8,"time":1400,"data":{"title":"Полив теплицы","messageSeqs":[2]}}` + "\n",
		`{"type":"user/message","seq":9,"time":1500,"data":{"content":[{"type":"text","text":"Это не должно попасть"}],"source":{"kind":"user"},"role":"user","id":"m6"}}` + "\n",
	}
	var out []byte
	for i, b := range batches {
		enc, _ := zstd.NewWriter(nil)
		frame := enc.EncodeAll([]byte(b), nil)
		if i == len(batches)-1 {
			frame = frame[:len(frame)/2] // still being written
		}
		out = append(out, frame...)
	}
	p := filepath.Join(dir, "session.v4.jsonl.zstd")
	if err := os.WriteFile(p, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDSHSyncAndSearch(t *testing.T) {
	home := t.TempDir()
	writeDSHSession(t, home)
	s, _ := openTest(t)
	ctx := context.Background()
	sy := &Syncer{Store: s, Home: home}
	if r := sy.Run(ctx); r.Imported["dsh"] != 1 || len(r.Errors) > 0 {
		t.Fatalf("report %+v", r)
	}
	if r := sy.Run(ctx); r.Imported["dsh"] != 0 || r.Skipped == 0 {
		t.Fatalf("second report %+v", r)
	}

	hits, err := s.Search(ctx, Query{Text: "автополив томатов", Source: "dsh"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search: %v %+v", err, hits)
	}
	th := hits[0].Thread
	if th.SourceID != "session-1" || th.Title != "Полив теплицы" || th.Cwd != "/work/garden" || th.Model != "model-x" ||
		th.Created != 1000 || th.Updated != 1400 || th.Subagent {
		t.Fatalf("thread %+v", th)
	}
	msgs, err := s.Messages(ctx, th.ID, MessagesOpts{IncludeTools: true, IncludeMeta: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ role, kind, name, text string }{
		{"system", KindMeta, "", "You are a helpful agent"},
		{"user", KindMeta, "", "Сегодня 1 мая"},
		{"user", KindText, "", "Как настроить автополив томатов?"},
		{"assistant", KindThinking, "", "Нужен план"},
		{"assistant", KindToolCall, "read", `{"path":"plan.md"}`},
		{"tool", KindToolOutput, "read", "капельный полив"},
		{"assistant", KindText, "", "Поставьте капельницы под каждый куст."},
	}
	if len(msgs) != len(want) {
		t.Fatalf("got %d messages: %+v", len(msgs), msgs)
	}
	for i, w := range want {
		if m := msgs[i]; m.Role != w.role || m.Kind != w.kind || m.Name != w.name || m.Text != w.text {
			t.Fatalf("message %d: %+v, want %+v", i, m, w)
		}
	}
	if th, err := s.FindThread(ctx, "dsh:session-1"); err != nil || th.Source != "dsh" {
		t.Fatalf("find: %v %+v", err, th)
	}
	app, orig := t.TempDir(), dshApps
	t.Cleanup(func() { dshApps = orig })
	dshApps = func() []string { return []string{app} }
	if cmd := ResumeCommand(th); cmd != "open -b com.deepseek.dsh" {
		t.Fatalf("resume %q", cmd)
	}
	dshApps = func() []string { return []string{filepath.Join(app, "missing")} }
	if cmd := ResumeCommand(th); cmd != "" {
		t.Fatalf("resume without the app %q", cmd)
	}
}

func TestParseDSHNeedsHeader(t *testing.T) {
	p := filepath.Join(t.TempDir(), "session.v4.jsonl.zstd")
	enc, _ := zstd.NewWriter(nil)
	_ = os.WriteFile(p, enc.EncodeAll([]byte(`{"type":"user/message","time":1}`+"\n"), nil), 0o600)
	if _, err := ParseDSH(p); err == nil || !strings.Contains(err.Error(), "header") {
		t.Fatalf("err %v", err)
	}
}

// writeDSHLog writes events as one zstd frame each, like dsh's batches.
func writeDSHLog(t *testing.T, path string, events ...string) {
	t.Helper()
	enc, _ := zstd.NewWriter(nil)
	var out []byte
	for _, e := range events {
		out = append(out, enc.EncodeAll([]byte(e+"\n"), nil)...)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLiveDSH(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".dsh", "sessions", "--work-garden--")
	head := func(id string) string {
		return `{"type":"session","version":4,"id":"` + id + `","createdAt":1000,"cwd":"/work/garden","delegationDepth":0}`
	}
	writeDSHLog(t, filepath.Join(dir, "s-tool", "session.v4.jsonl.zstd"), head("s-tool"),
		`{"type":"turn/start","data":{"turn":1}}`, `{"type":"tool/call","data":{"callId":"c1","name":"mcp__ithildin__notes__add"}}`)
	writeDSHLog(t, filepath.Join(dir, "s-ask", "session.v4.jsonl.zstd"), head("s-ask"),
		`{"type":"turn/start","data":{"turn":1}}`, `{"type":"approval/asked","data":{"id":"a1","toolName":"bash","callId":"c1"}}`)
	writeDSHLog(t, filepath.Join(dir, "s-asked-done", "session.v4.jsonl.zstd"), head("s-asked-done"),
		`{"type":"turn/start","data":{"turn":1}}`, `{"type":"approval/asked","data":{"id":"a1","toolName":"bash"}}`,
		`{"type":"approval/decided","data":{"id":"a1","outcome":"allowed-once"}}`, `{"type":"step/start","data":{}}`)
	writeDSHLog(t, filepath.Join(dir, "s-idle", "session.v4.jsonl.zstd"), head("s-idle"),
		`{"type":"turn/start","data":{"turn":1}}`, `{"type":"turn/end","data":{"turn":1}}`)
	writeDSHLog(t, filepath.Join(dir, "s-closed", "session.v4.jsonl.zstd"), head("s-closed"))

	var asked []string
	l := &Live{Home: home, CodexOpen: func(context.Context) map[string]int { return nil },
		DSHOpen: func(_ context.Context, locks []string) map[string]int {
			asked = locks
			open := map[string]int{}
			for _, p := range locks {
				if !strings.Contains(p, "s-closed") {
					open[p] = 0
				}
			}
			return open
		}}
	got := map[string]Session{}
	for _, s := range l.Sessions(context.Background()) {
		got[s.ID] = s
	}
	if len(asked) != 5 || len(got) != 4 {
		t.Fatalf("asked %d locks, got %+v", len(asked), got)
	}
	want := map[string][4]string{
		"s-tool":       {"working", ActTool, "mcp__ithildin__notes__add", ""},
		"s-ask":        {"waiting", ActUser, "bash", WaitPermission},
		"s-asked-done": {"working", ActModel, "", ""},
		"s-idle":       {"paused", "", "", WaitInput},
	}
	for id, w := range want {
		s := got[id]
		if s.State != w[0] || s.Activity != w[1] || s.Tool != w[2] || s.WaitingFor != w[3] || s.Cwd != "/work/garden" || s.Source != "dsh" {
			t.Fatalf("%s: %+v, want %v", id, s, w)
		}
	}
	if a := got["s-ask"].Ask; a == nil || a.Tool != "bash" {
		t.Errorf("s-ask ask = %+v", a)
	}
}

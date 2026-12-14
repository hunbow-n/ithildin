package chats

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ncruces/go-sqlite3/driver"
)

// writeOpenCodeDB builds a made-up OpenCode 2.x database with one session:
// an older assistant message with inline content and a newer one whose
// content lives in session_part.
func writeOpenCodeDB(t *testing.T, home string) {
	t.Helper()
	p := OpenCodeDB(home)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := driver.Open("file:" + p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text NOT NULL, parent_id text, slug text NOT NULL,
			directory text NOT NULL, title text, version text NOT NULL, model text, time_created integer NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE session_message (id text PRIMARY KEY, session_id text NOT NULL, type text NOT NULL, seq integer NOT NULL,
			time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		`CREATE TABLE session_part (message_id text NOT NULL, session_id text NOT NULL, ordinal integer NOT NULL, type text NOT NULL,
			call_id text, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		`INSERT INTO session_v2 VALUES ('ses_1','p','','calm-river','/work/garden','Полив теплицы','2.5.0','{"id":"model-x","providerID":"local"}',1000,5000)`,
		`INSERT INTO session_message VALUES
			('m1','ses_1','system',1,1000,1000,'{"text":"You are a helpful agent","time":{"created":1000}}'),
			('m2','ses_1','user',2,1100,1100,'{"text":"Как настроить автополив томатов?","time":{"created":1100}}'),
			('m3','ses_1','assistant',3,1200,1200,'{"model":{"id":"model-x"},"content":[
				{"type":"tool","id":"c1","name":"read","state":{"status":"completed","input":{"path":"plan.md"},"content":[{"type":"text","text":"капельный полив"}]}},
				{"type":"text","text":"Поставьте капельницы под каждый куст."}]}'),
			('m4','ses_1','assistant',4,1300,1300,'{"model":{"id":"model-x"},"content":[]}'),
			('m5','ses_1','idle',5,1400,1400,'{"outcome":"done"}')`,
		`INSERT INTO session_part VALUES
			('m4','ses_1',0,'reasoning',NULL,1300,1300,'{"type":"reasoning","text":"Нужен таймер"}'),
			('m4','ses_1',1,'text',NULL,1300,1300,'{"type":"text","text":"Добавьте таймер на клапан."}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenCodeSyncAndSearch(t *testing.T) {
	home := t.TempDir()
	writeOpenCodeDB(t, home)
	s, _ := openTest(t)
	ctx := context.Background()
	sy := &Syncer{Store: s, Home: home}
	if r := sy.Run(ctx); r.Imported["opencode"] != 1 || len(r.Errors) > 0 {
		t.Fatalf("report %+v", r)
	}
	// Unchanged sessions are skipped on the next run.
	if r := sy.Run(ctx); r.Imported["opencode"] != 0 || r.Skipped == 0 {
		t.Fatalf("second report %+v", r)
	}

	hits, err := s.Search(ctx, Query{Text: "автополив томатов", Source: "opencode"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search: %v %+v", err, hits)
	}
	th := hits[0].Thread
	if th.SourceID != "ses_1" || th.Title != "Полив теплицы" || th.Cwd != "/work/garden" || th.Model != "model-x" {
		t.Fatalf("thread %+v", th)
	}
	msgs, err := s.Messages(ctx, th.ID, MessagesOpts{IncludeTools: true, IncludeMeta: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ role, kind, text string }{
		{"system", KindMeta, "You are a helpful agent"},
		{"user", KindText, "Как настроить автополив томатов?"},
		{"assistant", KindToolCall, `{"path":"plan.md"}`},
		{"tool", KindToolOutput, "капельный полив"},
		{"assistant", KindText, "Поставьте капельницы под каждый куст."},
		{"assistant", KindThinking, "Нужен таймер"},
		{"assistant", KindText, "Добавьте таймер на клапан."},
	}
	if len(msgs) != len(want) {
		t.Fatalf("got %d messages: %+v", len(msgs), msgs)
	}
	for i, w := range want {
		if m := msgs[i]; m.Role != w.role || m.Kind != w.kind || m.Text != w.text {
			t.Fatalf("message %d: %+v, want %+v", i, m, w)
		}
	}
	if cmd := ResumeCommand(th); cmd != "cd '/work/garden' && opencode --session 'ses_1'" {
		t.Fatalf("resume %q", cmd)
	}
}

// An OpenCode 1.x database has no session_v2: nothing to import, no error.
func TestOpenCodeWithoutSessionV2(t *testing.T) {
	home := t.TempDir()
	p := OpenCodeDB(home)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := driver.Open("file:" + p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE session (id text PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, _ := openTest(t)
	if r := (&Syncer{Store: s, Home: home}).Run(context.Background()); len(r.Errors) > 0 || r.Imported["opencode"] != 0 {
		t.Fatalf("report %+v", r)
	}
}

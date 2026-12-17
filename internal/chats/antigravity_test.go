package chats

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAntigravityFile(t *testing.T, home, root, convID, name, body string) {
	t.Helper()
	p := filepath.Join(home, ".gemini", root, "brain", convID, ".system_generated", "logs", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeAntigravitySummariesDB(t *testing.T, home, root string) {
	t.Helper()
	p := filepath.Join(home, ".gemini", root, "conversation_summaries.db")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE conversation_summaries (
			conversation_id text PRIMARY KEY,
			title text NOT NULL DEFAULT "",
			workspace_uris text NOT NULL DEFAULT "",
			parent_conversation_id text NOT NULL DEFAULT ""
		)`,
		`INSERT INTO conversation_summaries VALUES ('conv-garden-1', 'Автополив теплицы', '["file:///work/my%20garden"]', '')`,
		`INSERT INTO conversation_summaries VALUES ('conv-child-1', 'Проверка датчика', '["file:///work/my%20garden"]', 'conv-garden-1')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAntigravitySyncFullTranscriptAndSummaries(t *testing.T) {
	home := t.TempDir()
	s, _ := openTest(t)
	ctx := context.Background()

	// Compact transcript.jsonl has a truncated reply; transcript_full.jsonl has the full tail.
	compact := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-04-02T10:00:00Z","content":"<USER_REQUEST>\nПомоги настроить автополив теплицы\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-04-02\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-04-02T10:00:10Z","model":"gemini-3-pro","content":"Поливать лучше утром...","truncated_fields":["content"]}`,
	}, "\n") + "\n"
	full := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-04-02T10:00:00Z","content":"<USER_REQUEST>\nПомоги настроить автополив теплицы\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-04-02\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-04-02T10:00:05Z","model":"gemini-3-pro","thinking":"Checking irrigation schedule","tool_calls":[{"name":"read_file","args":{"Path":"/work/my garden/plan.txt"}}]}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-04-02T10:00:06Z","content":"zone 1: 06:00"}`,
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-04-02T10:00:10Z","model":"gemini-3-pro","content":"Поливать лучше утром по датчику влажности и капельному клапану."}`,
		`{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-04-02T10:00:11Z","content":"Session context compacted"}`,
		`{"step_index":5,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","created_at":"2026-04-02T10:00:12Z","content":"Upstream rate limit exceeded"}`,
	}, "\n") + "\n"
	child := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-04-02T10:05:00Z","content":"<USER_REQUEST>\nПроверь влажность почвы\n</USER_REQUEST>"}` + "\n"

	writeAntigravityFile(t, home, "antigravity-cli", "conv-garden-1", "transcript.jsonl", compact)
	writeAntigravityFile(t, home, "antigravity-cli", "conv-garden-1", "transcript_full.jsonl", full)
	writeAntigravityFile(t, home, "antigravity-cli", "conv-child-1", "transcript.jsonl", child)
	writeAntigravitySummariesDB(t, home, "antigravity-cli")

	sy := &Syncer{Store: s, Home: home}
	if r := sy.Run(ctx); r.Imported["antigravity"] != 2 || len(r.Errors) > 0 {
		t.Fatalf("first sync: %+v", r)
	}
	if r := sy.Run(ctx); r.Imported["antigravity"] != 0 || r.Skipped < 2 {
		t.Fatalf("second sync should skip: %+v", r)
	}

	// Word from the untruncated tail in transcript_full.jsonl must be searchable.
	hits, err := s.Search(ctx, Query{Text: "капельному клапану", Source: "antigravity"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search tail: hits=%d err=%v", len(hits), err)
	}
	th := hits[0].Thread
	if th.Title != "Автополив теплицы" || th.Cwd != "/work/my garden" || th.Model != "gemini-3-pro" || th.Subagent {
		t.Fatalf("thread = %+v", th)
	}
	if cmd := ResumeCommand(th); cmd != "cd '/work/my garden' && agy --resume 'conv-garden-1'" {
		t.Fatalf("resume = %q", cmd)
	}

	msgs, err := s.Messages(ctx, th.ID, MessagesOpts{IncludeTools: true, IncludeMeta: true})
	if err != nil || len(msgs) != 7 {
		t.Fatalf("messages = %d, err = %v", len(msgs), err)
	}
	if msgs[5].Role != "system" || msgs[5].Kind != KindMeta || msgs[5].Text != "Session context compacted" {
		t.Fatalf("msg[5] = %+v", msgs[5])
	}
	if msgs[6].Role != "system" || msgs[6].Kind != KindMeta || msgs[6].Text != "Upstream rate limit exceeded" {
		t.Fatalf("msg[6] = %+v", msgs[6])
	}

	childTh, err := s.FindThread(ctx, "antigravity:conv-child-1")
	if err != nil {
		t.Fatalf("FindThread child: %v", err)
	}
	if !childTh.Subagent || childTh.Parent != "antigravity:conv-garden-1" || childTh.Cwd != "/work/my garden" {
		t.Fatalf("child thread = %+v", childTh)
	}
}

func TestAntigravityFallbackWithoutSummariesDB(t *testing.T) {
	home := t.TempDir()
	s, _ := openTest(t)
	ctx := context.Background()

	body := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-04-02T10:00:00Z","content":"<USER_REQUEST>\nНастрой полив\n</USER_REQUEST>"}` + "\n"
	writeAntigravityFile(t, home, "antigravity-cli", "conv-plain-1", "transcript.jsonl", body)

	sy := &Syncer{Store: s, Home: home}
	if r := sy.Run(ctx); r.Imported["antigravity"] != 1 || len(r.Errors) > 0 {
		t.Fatalf("sync without db: %+v", r)
	}
	th, err := s.FindThread(ctx, "antigravity:conv-plain-1")
	if err != nil || th.Title != "Настрой полив" || th.Cwd != "" {
		t.Fatalf("thread = %+v err=%v", th, err)
	}
	if cmd := ResumeCommand(th); cmd != "agy --resume 'conv-plain-1'" {
		t.Fatalf("resume = %q", cmd)
	}
}

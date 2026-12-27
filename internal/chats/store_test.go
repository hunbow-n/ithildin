package chats

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	p := filepath.Join(t.TempDir(), "chats.db")
	s, err := Open(p, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, p
}

func thread(src, id, title string, msgs ...Message) *Thread {
	th := &Thread{Source: src, SourceID: id, Title: title, Cwd: "/work/" + src, Created: 1000, Updated: 2000, Version: "v1"}
	for i, m := range msgs {
		m.Seq = i + 1
		if m.Kind == "" {
			m.Kind = KindText
		}
		th.Msgs = append(th.Msgs, m)
	}
	return th
}

func TestSearchFindsByMorphologyTitleAndRole(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	put := func(th *Thread) {
		if err := s.Put(ctx, th, th.Cwd, filepath.Base(th.Cwd), nil); err != nil {
			t.Fatal(err)
		}
	}
	put(thread("claude", "a", "Обувь",
		Message{Role: "user", Text: "Где купить заклёпки для сапог и как их поставить?"},
		Message{Role: "assistant", Text: "Заклепки продаются в фурнитурных магазинах."}))
	put(thread("codex", "b", "Пришли VIN текстом",
		Message{Role: "user", Text: "пришгли вин текстом"},
		Message{Role: "assistant", Text: "XTA210990Y2765437"}))
	// Several threads mention VIN in messages; only "b" has it in the title.
	for _, id := range []string{"d", "e", "f"} {
		put(thread("claude", id, "CRM "+id, Message{Role: "user", Text: "поиск по VIN в CRM и текст наряда, VIN VIN"}))
	}
	put(thread("qwen", "c", "Логи",
		Message{Role: "assistant", Kind: KindToolCall, Name: "shell", Text: "grep заклепками log.txt"}))

	hits, err := s.Search(ctx, Query{Text: "заклепки на сапоги"})
	if err != nil || len(hits) == 0 || hits[0].Thread.SourceID != "a" {
		t.Fatalf("morphology: %+v %v", hits, err)
	}
	if !strings.Contains(hits[0].Snippet, "«заклёпки»") || !strings.Contains(hits[0].Snippet, "«сапог»") {
		t.Fatalf("snippet %q", hits[0].Snippet)
	}
	hits, _ = s.Search(ctx, Query{Text: "VIN текстом"})
	if len(hits) == 0 || hits[0].Thread.SourceID != "b" {
		t.Fatalf("title: %+v", hits)
	}
	// Variants let the agent add synonyms.
	hits, _ = s.Search(ctx, Query{Text: "клёпки ботинки", Variants: []string{"заклепки"}})
	if len(hits) < 1 {
		t.Fatal("variants")
	}
	// Your own words outrank tool noise.
	hits, _ = s.Search(ctx, Query{Text: "заклепками"})
	if len(hits) < 2 || hits[0].Thread.SourceID != "a" {
		t.Fatalf("ranking: %+v", hits)
	}
	hits, _ = s.Search(ctx, Query{Text: "заклепки", Source: "qwen"})
	if len(hits) != 1 || hits[0].Thread.SourceID != "c" {
		t.Fatalf("filter: %+v", hits)
	}
}

func TestReimportReplacesAndReadsBack(t *testing.T) {
	s, path := openTest(t)
	ctx := context.Background()
	big := strings.Repeat("строка лога с повтором ", 40000) // ~900 KB: spans chunks
	th := thread("claude", "x", "Тест",
		Message{Role: "user", Text: "первое сообщение"},
		Message{Role: "tool", Kind: KindToolOutput, Text: big},
		Message{Role: "assistant", Text: "ответ после лога"},
		Message{Role: "user", Kind: KindImage, Text: "data:image/png;base64,AAAA"})
	if err := s.Put(ctx, th, "/p", "p", nil); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages(ctx, 1, MessagesOpts{IncludeTools: true, IncludeMeta: true})
	if err != nil || len(msgs) != 4 || msgs[1].Text != big || msgs[2].Text != "ответ после лога" || msgs[3].Text != "data:image/png;base64,AAAA" {
		t.Fatalf("read back: %d msgs, %v", len(msgs), err)
	}
	th.Msgs = th.Msgs[:1]
	th.Msgs[0].Text = "заменённое сообщение"
	if err := s.Put(ctx, th, "/p", "p", nil); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search(ctx, Query{Text: "ответ после лога"}); len(hits) != 0 {
		t.Fatal("stale index rows after reimport")
	}
	if hits, _ := s.Search(ctx, Query{Text: "заменённое"}); len(hits) != 1 {
		t.Fatal("new text not indexed")
	}
	if n, _ := s.Prune(); n != 1 {
		t.Fatalf("orphan image not pruned: %d", n)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("заменённое")) || bytes.Contains(raw, []byte("SQLite format 3")) {
		t.Fatal("archive is not encrypted on disk")
	}
}

func TestSecretsAreRedactedInIndex(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	redact := func(x string) string { return strings.ReplaceAll(x, "zq8Xv7Lm2Pw9Rt5", "{{SECRET_1}}") }
	_ = s.Put(ctx, thread("claude", "s", "k", Message{Role: "user", Text: "мой ключ zq8Xv7Lm2Pw9Rt5 для теста"}), "/p", "p", redact)
	if hits, _ := s.Search(ctx, Query{Text: "zq8Xv7Lm2Pw9Rt5"}); len(hits) != 0 {
		t.Fatal("secret is searchable")
	}
	if hits, _ := s.Search(ctx, Query{Text: "ключ для теста"}); len(hits) != 1 {
		t.Fatal("redacted message not indexed")
	}
}

func TestStemming(t *testing.T) {
	for in, want := range map[string]string{"Заклёпки": "заклепк", "заклепками": "заклепк", "сапоги": "сапог", "running": "run", "v2": "v2"} {
		if got := Stem(in); got != want {
			t.Errorf("Stem(%q) = %q, want %q", in, got, want)
		}
	}
	if got := QueryTerms("заклепки на сапоги"); strings.Join(got, ",") != "заклепк,сапог" {
		t.Errorf("stop words kept: %v", got)
	}
}

// A Codex root at the home folder must not swallow git repositories.
func TestProjectHomeRoot(t *testing.T) {
	home := t.TempDir()
	repo := filepath.Join(home, "IdeaProjects", "tunlock")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "notes")
	pr := NewProjectResolver(home, map[string]string{home: "me", filepath.Join(home, "IdeaProjects"): "ideas"})
	for cwd, want := range map[string]string{
		filepath.Join(repo, "app"):               "tunlock",
		home:                                     "me",
		other:                                    "notes",
		filepath.Join(home, "IdeaProjects", "x"): "ideas",
	} {
		if _, name := pr.Resolve(cwd); name != want {
			t.Errorf("%s -> %s, want %s", cwd, name, want)
		}
	}
}

// A thread that grows between reads (a live chat) must read back whole:
// re-importing it invalidates its cached chunks.
func TestRereadAfterGrowth(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	th := thread("claude", "live", "Live", Message{Role: "user", Text: "первое"})
	if err := s.Put(ctx, th, th.Cwd, "work", nil); err != nil {
		t.Fatal(err)
	}
	found, err := s.FindThread(ctx, "claude:live")
	if err != nil {
		t.Fatal(err)
	}
	tid := found.ID
	if _, err := s.Messages(ctx, tid, MessagesOpts{}); err != nil {
		t.Fatal(err)
	}
	th = thread("claude", "live", "Live", Message{Role: "user", Text: "первое"}, Message{Role: "assistant", Text: "второе, длиннее первого"})
	if err := s.Put(ctx, th, th.Cwd, "work", nil); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages(ctx, tid, MessagesOpts{})
	if err != nil || len(msgs) != 2 || msgs[1].Text != "второе, длиннее первого" {
		t.Fatalf("msgs=%v err=%v", msgs, err)
	}
}

func TestProjectsOfOneAgentNewestFirst(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	put := func(src, id, project string, updated int64) {
		th := thread(src, id, id)
		th.Cwd, th.Updated = "/work/"+project, updated
		if err := s.Put(ctx, th, th.Cwd, project, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("claude", "a", "old", 1000)
	put("codex", "b", "old", 5000)
	put("claude", "c", "new", 3000)
	names := func(source string) string {
		ps, err := s.ProjectsOf(ctx, source)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range ps {
			out = append(out, p.Name+":"+string(rune('0'+p.Threads)))
		}
		return strings.Join(out, " ")
	}
	if got := names(""); got != "old:2 new:1" {
		t.Fatalf("all agents: %s", got)
	}
	if got := names("claude"); got != "new:1 old:1" {
		t.Fatalf("claude only: %s", got)
	}
	if got := names("qwen"); got != "" {
		t.Fatalf("an agent without chats lists projects: %s", got)
	}
}

// A bare number is the archive id first, even when another thread's source
// id is the same digits; source:id finds the same thread as its id.
func TestFindThreadPrefersArchiveID(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	m := Message{Role: "user", Text: "x"}
	if err := s.Put(ctx, thread("dsh", "2", "digits", m), "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, thread("qwen", "q", "second", m), "", "", nil); err != nil {
		t.Fatal(err)
	}
	byKey, err := s.FindThread(ctx, "qwen:q")
	if err != nil {
		t.Fatal(err)
	}
	byID, err := s.FindThread(ctx, fmt.Sprint(byKey.ID))
	if err != nil || byID.ID != byKey.ID || byID.SourceID != "q" {
		t.Fatalf("by id %q: %+v, %v (by key %+v)", fmt.Sprint(byKey.ID), byID, err, byKey)
	}
	if d, err := s.FindThread(ctx, "dsh:2"); err != nil || d.SourceID != "2" {
		t.Fatalf("dsh:2 = %+v, %v", d, err)
	}
}

package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditRestoreOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		a.Add(Event{Kind: "tool", Server: "s", Tool: fmt.Sprintf("t%d", i), Outcome: "ok"})
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	got := reopened.Recent(10)
	if len(got) != 5 {
		t.Fatalf("restored %d events, want 5: %+v", len(got), got)
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("t%d", 5-i)
		if got[i].Tool != want {
			t.Fatalf("got[%d].Tool = %q, want %q (newest first)", i, got[i].Tool, want)
		}
	}
}

func TestAuditRotationLimitPermissionsAndRestoreAcrossBoundary(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	// Pre-create with overly permissive mode to verify OpenAudit tightens it to 0600.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	const maxBytes = 600
	a, err := openAudit(path, 50, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 25; i++ {
		a.Add(Event{
			Kind:    "tool",
			Agent:   "claude",
			Server:  "srv",
			Tool:    fmt.Sprintf("op-%02d", i),
			Outcome: "ok",
		})
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 audit files (current + previous), got %d: %v", len(entries), entries)
	}

	prev := prevAuditPath(path)
	for _, p := range []string{path, prev} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", filepath.Base(p), mode)
		}
		if info.Size() == 0 {
			t.Errorf("%s is empty", filepath.Base(p))
		}
		if info.Size() > maxBytes {
			t.Errorf("%s size = %d, exceeds limit %d", filepath.Base(p), info.Size(), maxBytes)
		}
	}

	// Count events in current file alone so we know restoration must cross into audit.1.jsonl.
	curRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	curLines := len(strings.Split(strings.TrimSpace(string(curRaw)), "\n"))

	reopened, err := openAudit(path, 50, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	got := reopened.Recent(50)
	if len(got) <= curLines {
		t.Fatalf("restored %d events, expected more than current file's %d (crossing rotation boundary)", len(got), curLines)
	}
	// Newest event must be op-25, strictly decreasing across the rotation boundary.
	for i, ev := range got {
		want := fmt.Sprintf("op-%02d", 25-i)
		if ev.Tool != want {
			t.Fatalf("got[%d].Tool = %q, want %q", i, ev.Tool, want)
		}
	}
}

func TestAuditCorruptedAndOversizedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	oversized := `{"time":"2026-01-01T00:00:02Z","kind":"tool","tool":"huge","outcome":"error","error":"` +
		strings.Repeat("A", maxAuditLineBytes+1024) + `"}`
	content := strings.Join([]string{
		`{"time":"2026-01-01T00:00:01Z","kind":"tool","tool":"first","outcome":"ok"}`,
		`null`,
		`{}`,
		`not json at all`,
		oversized,
		`{"time":"2026-01-01T00:00:03Z","kind":"tool","tool":"second","outcome":"ok"}`,
		`{"time":"2026-01-01T00:00:04Z","kind":"tool","tool":"truncated`, // no trailing newline
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	a, err := OpenAudit(path)
	if err != nil {
		t.Fatalf("OpenAudit failed on corrupted tail: %v", err)
	}
	got := a.Recent(10)
	if len(got) != 2 || got[0].Tool != "second" || got[1].Tool != "first" {
		t.Fatalf("restored = %+v, want [second, first]", got)
	}

	// Appending after an unterminated broken tail must not corrupt the new line.
	a.Add(Event{Kind: "tool", Tool: "third", Outcome: "ok"})
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	got = reopened.Recent(10)
	if len(got) != 3 || got[0].Tool != "third" || got[1].Tool != "second" || got[2].Tool != "first" {
		t.Fatalf("after append + reopen: got = %+v, want [third, second, first]", got)
	}
}

func TestAuditBoundedScanOnHugeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Write an early valid event, then > maxAuditScanBytes of padding, then a tail event.
	_, _ = f.WriteString(`{"time":"2026-01-01T00:00:00Z","kind":"tool","tool":"ancient","outcome":"ok"}` + "\n")
	padLine := strings.Repeat("x", 1023) + "\n"
	for written := 0; written < maxAuditScanBytes+512*1024; written += len(padLine) {
		_, _ = f.WriteString(padLine)
	}
	_, _ = f.WriteString(`{"time":"2026-01-01T00:00:05Z","kind":"tool","tool":"fresh","outcome":"ok"}` + "\n")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	got := a.Recent(10)
	if len(got) != 1 || got[0].Tool != "fresh" {
		t.Fatalf("got = %+v, want only [fresh] (bounded tail scan must not read entire huge file)", got)
	}
}

func TestAuditWriteAndRotateErrorsVisible(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	a, err := openAudit(path, 50, 200)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Make audit.1.jsonl a non-empty directory so os.Rename fails during rotation.
	prevDir := prevAuditPath(path)
	if err := os.MkdirAll(filepath.Join(prevDir, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		a.Add(Event{Kind: "tool", Tool: fmt.Sprintf("rot-%d", i), Outcome: "ok"})
	}
	st := a.Status()
	if st.RotateErrors == 0 || st.LastError == "" {
		t.Fatalf("expected rotate error in diagnostics, got %+v", st)
	}
	// In-memory Recent still works despite rotation failure.
	if got := a.Recent(10); len(got) != 4 {
		t.Fatalf("Recent = %d, want 4", len(got))
	}

	// Remove blocker and verify rotation/write recovers and clears LastError.
	if err := os.RemoveAll(prevDir); err != nil {
		t.Fatal(err)
	}
	a.Add(Event{Kind: "tool", Tool: "recovered", Outcome: "ok"})
	st = a.Status()
	if st.LastError != "" {
		t.Fatalf("expected LastError to clear after recovery, got %+v", st)
	}

	// Force write error by closing underlying fd behind Audit's back.
	a.mu.Lock()
	_ = a.f.Close()
	a.mu.Unlock()
	a.Add(Event{Kind: "tool", Tool: "after-close", Outcome: "ok"})
	st = a.Status()
	if st.WriteErrors == 0 || st.LastError == "" {
		t.Fatalf("expected write error in diagnostics, got %+v", st)
	}
}

func TestAuditSanitizesSensitiveErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	a.SetRedact(func(s string) string {
		return strings.ReplaceAll(s, "SUPER_SECRET_TOKEN", "[SECRET_1]")
	})
	a.Add(Event{
		Kind:    "proxy",
		Outcome: "error",
		Error:   "dial https://alice:hunter2@api.example.com/v1?key=QUERY_SECRET failed with SUPER_SECRET_TOKEN",
	})
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, leak := range []string{"hunter2", "QUERY_SECRET", "SUPER_SECRET_TOKEN"} {
		if strings.Contains(text, leak) {
			t.Fatalf("audit.jsonl leaked sensitive substring %q: %s", leak, text)
		}
	}
	if !strings.Contains(text, "[SECRET_1]") || !strings.Contains(text, "https://api.example.com/v1") {
		t.Fatalf("expected redacted token and sanitized URL in %s", text)
	}
}

func TestAuditRotationDuringConcurrentRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := openAudit(path, 50, 300)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 80; i++ {
			a.Add(Event{Kind: "tool", Tool: fmt.Sprintf("ev-%03d", i), Outcome: "ok"})
			time.Sleep(time.Millisecond)
		}
		close(stop)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = a.Recent(20)
				r, err := openAudit(path, 50, 300)
				if err != nil {
					t.Errorf("concurrent openAudit failed: %v", err)
					return
				}
				evs := r.Recent(50)
				_ = r.Close()
				seen := map[string]bool{}
				for _, ev := range evs {
					if seen[ev.Tool] {
						t.Errorf("duplicate event %q read across concurrent rotation", ev.Tool)
						return
					}
					seen[ev.Tool] = true
				}
			}
		}
	}()

	wg.Wait()
}

func TestAuditPendingNormalizedAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	a, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	a.Add(Event{Kind: "approval", Agent: "claude", Server: "mail", Tool: "send", Outcome: "pending", Approval: "req-done"})
	a.Add(Event{Kind: "approval", Agent: "claude", Server: "mail", Tool: "send", Outcome: "ok", Approval: "req-done"})
	a.Add(Event{Kind: "approval", Agent: "claude", Server: "mail", Tool: "delete", Outcome: "pending", Approval: "req-lost"})

	// While running, req-done must not duplicate pending, and req-lost is still pending.
	live := a.Recent(10)
	if len(live) != 2 {
		t.Fatalf("live recent = %+v, want 2 events", live)
	}
	if live[0].Approval != "req-lost" || live[0].Outcome != "pending" {
		t.Fatalf("live[0] = %+v, want req-lost/pending", live[0])
	}
	if live[1].Approval != "req-done" || live[1].Outcome != "ok" {
		t.Fatalf("live[1] = %+v, want req-done/ok", live[1])
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}

	// After restart, req-lost must become historical interrupted and req-done stays single ok.
	reopened, err := OpenAudit(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	restored := reopened.Recent(10)
	if len(restored) != 2 {
		t.Fatalf("restored recent = %+v, want 2 events", restored)
	}
	if restored[0].Approval != "req-lost" || restored[0].Outcome != "interrupted" || restored[0].Error == "" {
		t.Fatalf("restored[0] = %+v, want req-lost/interrupted with error detail", restored[0])
	}
	if restored[1].Approval != "req-done" || restored[1].Outcome != "ok" {
		t.Fatalf("restored[1] = %+v, want req-done/ok", restored[1])
	}
}

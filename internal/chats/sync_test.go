package chats

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSyncRunReturnsFinalReport(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := openTest(t)
	sy := &Syncer{Store: s, Home: home}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, ctx := range map[string]context.Context{"done": context.Background(), "cancelled": cancelled} {
		r := sy.Run(ctx)
		if r.Running {
			t.Errorf("%s: returned report still running: %+v", name, r)
		}
		if last := sy.Last(); !reflect.DeepEqual(r, last) {
			t.Errorf("%s: returned %+v, Last %+v", name, r, last)
		}
	}
}

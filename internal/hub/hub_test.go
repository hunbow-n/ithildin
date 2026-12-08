package hub

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// A stdio server that never answers and leaves a child behind, like
// `npx mcp-remote` waiting for an OAuth sign-in.
func stuckServer(t *testing.T, store *vault.Store, pidFile string) {
	t.Helper()
	script := "sleep 300 & echo $! > " + pidFile + "; exec sleep 300"
	if err := store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{Name: "stuck", Kind: "stdio", Command: "/bin/sh", Args: []string{"-c", script}, Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func grandchild(t *testing.T, pidFile string) int {
	t.Helper()
	for range 50 {
		if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not start its child")
	return 0
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for range 100 {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("child %d of a closed stdio server is still running", pid)
}

func newTestHub(t *testing.T) *Hub {
	t.Helper()
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	h := New(store, nil, nil, "")
	t.Cleanup(h.Close)
	return h
}

func TestFailedStdioConnectKillsChildren(t *testing.T) {
	h := newTestHub(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	stuckServer(t, h.Store, pidFile)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _, _, err := h.connect(ctx, h.Store.Snapshot().Servers[0])
	if err == nil {
		t.Fatal("a server that never answers connected")
	}
	waitGone(t, grandchild(t, pidFile))
}

func TestReconnectDoesNotWaitForSlowServer(t *testing.T) {
	h := newTestHub(t)
	stuckServer(t, h.Store, filepath.Join(t.TempDir(), "pid"))
	h.mu.Lock()
	h.ups["stuck"] = &Upstream{Name: "stuck", Kind: "stdio", cfg: h.Store.Snapshot().Servers[0], State: "error"}
	h.mu.Unlock()
	start := time.Now()
	h.Reconnect("stuck")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Reconnect blocked for %s", d)
	}
	for _, u := range h.Status() {
		if u.Name == "stuck" && u.State != "connecting" {
			t.Fatalf("state after Reconnect = %q, want connecting", u.State)
		}
	}
}

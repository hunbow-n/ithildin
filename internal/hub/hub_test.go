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

// The daemon exits right after Close, so Close must cancel a connect still
// in flight and return only once its stdio children are gone.
func TestCloseCancelsConnectsInFlight(t *testing.T) {
	h := newTestHub(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	stuckServer(t, h.Store, pidFile)
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		h.Sync(context.Background())
	}()
	pid := grandchild(t, pidFile)
	start := time.Now()
	h.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %s", d)
	}
	waitGone(t, pid)
	select {
	case <-synced:
	case <-time.After(time.Second):
		t.Fatal("the connect in flight outlived Close")
	}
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

func TestSettleWaitsOnlyForFirstConnectsTheAgentUses(t *testing.T) {
	h := newTestHub(t)
	h.mu.Lock()
	h.ups["slow"] = &Upstream{Name: "slow", State: "connecting", retry: true}
	h.ups["other"] = &Upstream{Name: "other", State: "connecting"}
	h.mu.Unlock()
	start := time.Now()
	h.Settle(context.Background(), vault.Agent{Scopes: []string{"slow"}}, "", time.Minute)
	// The window after start is over, so even a server the agent uses is not awaited.
	h.Settle(context.Background(), vault.Agent{Scopes: []string{"*"}}, "", 0)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Settle waited %s", d)
	}
	// A call to another server's tool does not wait for "other".
	start = time.Now()
	h.Settle(context.Background(), vault.Agent{Scopes: []string{"*"}}, "slow__read", time.Minute)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Settle for slow__read waited %s on other", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	h.Settle(ctx, vault.Agent{Scopes: []string{"other:read"}}, "other__read", time.Minute)
	if ctx.Err() == nil {
		t.Fatal("Settle did not wait for the first connect of a server the agent uses")
	}
}

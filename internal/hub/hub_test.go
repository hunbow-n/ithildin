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
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// lingeringServer adds a stdio server with a "wait" tool that stays up after
// its stdin closes and leaves a child behind; it returns the child's pid file.
func lingeringServer(t *testing.T, h *Hub, name string) string {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := "sleep 300 </dev/null >/dev/null 2>&1 & echo $! > " + pidFile + `; "$0"; wait`
	if err := h.Store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{Name: name, Kind: "stdio", Command: "/bin/sh",
			Args: []string{"-c", script, os.Args[0]}, Env: map[string]string{"ITHIL_TEST_STDIO_SERVER": "slow"}, Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return pidFile
}

// Close must fit in the time launchd gives the daemon: sessions close in
// parallel, and after closeGrace the processes of those still closing are
// killed, even if a call holds the session or the server ignores stdin.
func TestCloseBoundsSessionsItCloses(t *testing.T) {
	h := newTestHub(t)
	names := []string{"busy-1", "busy-2", "deaf"}
	pidFiles := map[string]string{}
	for _, n := range names {
		pidFiles[n] = lingeringServer(t, h, n)
	}
	h.Sync(context.Background())
	var pids []int
	for _, n := range names {
		if st := upstreamState(h, n); st != "ready" {
			t.Fatalf("%s state = %q, want ready", n, st)
		}
		pids = append(pids, grandchild(t, pidFiles[n]))
	}
	calls := make(chan error, 2)
	for _, n := range names[:2] {
		h.mu.RLock()
		sess := h.ups[n].session
		h.mu.RUnlock()
		go func() {
			_, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "wait"})
			calls <- err
		}()
	}
	time.Sleep(200 * time.Millisecond)
	closed := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(closed)
		h.Close()
	}()
	select {
	case <-closed:
	case <-time.After(closeGrace + 3*time.Second):
		t.Fatalf("Close still running after %s", time.Since(start))
	}
	for _, pid := range pids {
		waitGone(t, pid)
	}
	for range 2 {
		select {
		case err := <-calls:
			if err == nil {
				t.Error("a call on a killed server succeeded")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a call on a killed server did not return")
		}
	}
}

// A server that exits when its stdin closes does not make Close wait out
// closeGrace.
func TestCloseDoesNotWaitForPromptServers(t *testing.T) {
	h := newTestHub(t)
	if err := h.Store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{Name: "echo", Kind: "stdio", Command: os.Args[0],
			Env: map[string]string{"ITHIL_TEST_STDIO_SERVER": "1"}, Enabled: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.Sync(context.Background())
	if st := upstreamState(h, "echo"); st != "ready" {
		t.Fatalf("state = %q, want ready", st)
	}
	start := time.Now()
	h.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Close took %s", d)
	}
}

// Reconnect and a Sync that drops a removed server close the old session
// outside Close. A server that outlives its stdin (go-sdk then waits 5s
// before SIGTERM) keeps that close running past Close, so Close must kill
// its processes itself, without waiting, before the daemon exits.
func TestCloseKillsRetiredSessions(t *testing.T) {
	for name, retire := range map[string]func(t *testing.T, h *Hub){
		"reconnect": func(t *testing.T, h *Hub) {
			h.Reconnect("lingering")
			if st := upstreamState(h, "lingering"); st != "connecting" {
				t.Fatalf("state after Reconnect = %q, want connecting", st)
			}
		},
		// A session closes only after its calls in flight, so waiting for
		// it in Close would hold the daemon as long as the call runs.
		"reconnect during a call": func(t *testing.T, h *Hub) {
			h.mu.RLock()
			sess := h.ups["lingering"].session
			h.mu.RUnlock()
			called := make(chan struct{})
			go func() {
				defer close(called)
				_, _ = sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "wait"})
			}()
			time.Sleep(200 * time.Millisecond)
			h.Reconnect("lingering")
			t.Cleanup(func() {
				select {
				case <-called:
				case <-time.After(5 * time.Second):
					t.Error("the call on the killed server did not return")
				}
			})
		},
		// A removed server leaves Sync no new connect, which Close would wait
		// for and so, by chance, for the close before it.
		"removed": func(t *testing.T, h *Hub) {
			if err := h.Store.Update(func(st *vault.State) error {
				st.Servers = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			go h.Sync(context.Background())
			waitWhile(context.Background(), time.Now().Add(5*time.Second), func() bool { return upstreamState(h, "lingering") != "" })
			if st := upstreamState(h, "lingering"); st != "" {
				t.Fatalf("state after removal = %q, want none", st)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHub(t)
			pidFile := lingeringServer(t, h, "lingering")
			h.Sync(context.Background())
			if st := upstreamState(h, "lingering"); st != "ready" {
				t.Fatalf("state = %q, want ready", st)
			}
			pid := grandchild(t, pidFile)
			retire(t, h)
			start := time.Now()
			h.Close()
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("Close took %s", d)
			}
			waitGone(t, pid)
		})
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

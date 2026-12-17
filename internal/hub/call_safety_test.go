package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type toggleGate struct {
	blocked atomic.Bool
}

func (g *toggleGate) Check() error {
	if g.blocked.Load() {
		return errors.New("outbound gate closed")
	}
	return nil
}

func (g *toggleGate) Wait(ctx context.Context) error { return g.Check() }

func newSafetyHub(t *testing.T, srvCfg vault.Server) (*Hub, *Audit, vault.Agent) {
	t.Helper()
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	audit, err := OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })
	if err := store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, srvCfg)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	agent, _, err := store.AddAgent("tester", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	h := New(store, audit, nil, "")
	t.Cleanup(h.Close)
	h.Sync(context.Background())
	return h, audit, agent
}

func callViaMCP(t *testing.T, ctx context.Context, h *Hub, agent vault.Agent, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := h.ServerFor(agent).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool transport error: %v", err)
	}
	return res
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func effectCount(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return 0
	}
	return len(lines)
}

func TestMutatingAndUnclassifiedDropAfterEffectNeverRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		tool string
	}{
		{name: "mutating", tool: "create_item"},
		// Unclassified tool with untrusted ReadOnlyHint=true and server Approval=none
		// must still never retry after dispatch.
		{name: "unclassified_with_readonly_hint", tool: "mystery_op"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effectFile := filepath.Join(t.TempDir(), "effects.log")
			cfg := vault.Server{
				Name:    "svc",
				Kind:    "stdio",
				Command: os.Args[0],
				Enabled: true,
				Env: map[string]string{
					"ITHIL_TEST_STDIO_SERVER": "safety",
					"ITHIL_TEST_EFFECT_FILE":  effectFile,
					"ITHIL_TEST_DROP":         "1",
				},
			}
			h, audit, agent := newSafetyHub(t, cfg)
			h.Redact = func(s string) string {
				return strings.ReplaceAll(s, "sk-live-secret-999", "[REDACTED]")
			}
			res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", tc.tool), map[string]any{
				"payload": "sk-live-secret-999",
			})
			if !res.IsError {
				t.Fatalf("expected error result, got ok: %q", resultText(res))
			}
			txt := resultText(res)
			if !strings.Contains(txt, "outcome unknown") {
				t.Fatalf("expected explicit unknown outcome in response, got %q", txt)
			}
			if strings.Contains(txt, "sk-live-secret-999") {
				t.Fatalf("diagnostic response leaked argument/secret: %q", txt)
			}
			if got := effectCount(t, effectFile); got != 1 {
				t.Fatalf("upstream effect count = %d, want 1 (no duplicate execution)", got)
			}
			events := audit.Recent(10)
			if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "unknown" {
				t.Fatalf("latest audit event = %+v, want tool/unknown", events)
			}
			if strings.Contains(events[0].Error, "sk-live-secret-999") {
				t.Fatalf("audit error leaked argument/secret: %q", events[0].Error)
			}
		})
	}
}

func TestSafeReadToolRecoversAfterDisconnect(t *testing.T) {
	effectFile := filepath.Join(t.TempDir(), "effects.log")
	cfg := vault.Server{
		Name:      "svc",
		Kind:      "stdio",
		Command:   os.Args[0],
		Enabled:   true,
		ReadTools: []string{"list_items"},
		Env: map[string]string{
			"ITHIL_TEST_STDIO_SERVER": "safety",
			"ITHIL_TEST_EFFECT_FILE":  effectFile,
			"ITHIL_TEST_DROP_ONCE":    "1",
		},
	}
	h, audit, agent := newSafetyHub(t, cfg)
	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "list_items"), map[string]any{})
	if res.IsError || resultText(res) != "items-ok" {
		t.Fatalf("safe read did not recover: isError=%v text=%q", res.IsError, resultText(res))
	}
	if got := effectCount(t, effectFile); got != 2 {
		t.Fatalf("effect count = %d, want 2 (initial dropped + 1 safe retry)", got)
	}
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "ok" {
		t.Fatalf("latest audit event = %+v, want tool/ok", events)
	}
}

func TestDeadIdleSessionReconnectsBeforeDispatchOnce(t *testing.T) {
	effectFile := filepath.Join(t.TempDir(), "effects.log")
	cfg := vault.Server{
		Name:    "svc",
		Kind:    "stdio",
		Command: os.Args[0],
		Enabled: true,
		Env: map[string]string{
			"ITHIL_TEST_STDIO_SERVER": "safety",
			"ITHIL_TEST_EFFECT_FILE":  effectFile,
		},
	}
	h, audit, agent := newSafetyHub(t, cfg)

	// Kill the idle upstream before any call is dispatched.
	h.mu.RLock()
	u := h.ups["svc"]
	dead := u.dead
	h.mu.RUnlock()
	u.close()
	select {
	case <-dead:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream dead channel did not close")
	}

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	if res.IsError || resultText(res) != "created" {
		t.Fatalf("call after idle disconnect failed: isError=%v text=%q", res.IsError, resultText(res))
	}
	if got := effectCount(t, effectFile); got != 1 {
		t.Fatalf("effect count = %d, want 1", got)
	}
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "ok" {
		t.Fatalf("latest audit event = %+v, want tool/ok", events)
	}
}

func TestConfirmedJSONRPCErrorIsNotUnknownAndSanitizesURL(t *testing.T) {
	effectFile := filepath.Join(t.TempDir(), "effects.log")
	cfg := vault.Server{
		Name:    "svc",
		Kind:    "stdio",
		Command: os.Args[0],
		Enabled: true,
		Env: map[string]string{
			"ITHIL_TEST_STDIO_SERVER": "safety",
			"ITHIL_TEST_EFFECT_FILE":  effectFile,
		},
	}
	h, audit, agent := newSafetyHub(t, cfg)
	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "rpc_fail"), map[string]any{})
	if !res.IsError {
		t.Fatal("expected error result for JSON-RPC error")
	}
	txt := resultText(res)
	if strings.Contains(txt, "outcome unknown") {
		t.Fatalf("confirmed JSON-RPC error misclassified as unknown: %q", txt)
	}
	if strings.Contains(txt, "TOPSECRET") {
		t.Fatalf("URL query key leaked in response: %q", txt)
	}
	if got := effectCount(t, effectFile); got != 1 {
		t.Fatalf("effect count = %d, want 1", got)
	}
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "error" {
		t.Fatalf("latest audit event = %+v, want tool/error", events)
	}
	if strings.Contains(events[0].Error, "TOPSECRET") {
		t.Fatalf("URL query key leaked in audit: %q", events[0].Error)
	}
}

func TestPostApprovalMutationsBlockSend(t *testing.T) {
	type scenario struct {
		name        string
		wantOutcome string
		mutate      func(t *testing.T, h *Hub, gate *toggleGate, agent vault.Agent, cancelReq func(), effectFile2 string)
	}
	scenarios := []scenario{
		{
			name:        "token_revoked_while_pending",
			wantOutcome: "denied",
			mutate: func(t *testing.T, h *Hub, _ *toggleGate, agent vault.Agent, _ func(), _ string) {
				if err := h.RevokeAgent(agent.ID, ""); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:        "scope_removed_before_send",
			wantOutcome: "denied",
			mutate: func(t *testing.T, h *Hub, _ *toggleGate, agent vault.Agent, _ func(), _ string) {
				if err := h.Store.Update(func(st *vault.State) error {
					for i := range st.Agents {
						if st.Agents[i].ID == agent.ID {
							st.Agents[i].Scopes = []string{"other"}
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:        "target_config_changed_before_send",
			wantOutcome: "denied",
			mutate: func(t *testing.T, h *Hub, _ *toggleGate, _ vault.Agent, _ func(), effectFile2 string) {
				if err := h.Store.Update(func(st *vault.State) error {
					for i := range st.Servers {
						if st.Servers[i].Name == "svc" {
							st.Servers[i].Env["ITHIL_TEST_EFFECT_FILE"] = effectFile2
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				h.Sync(context.Background())
			},
		},
		{
			name:        "gate_closed_before_send",
			wantOutcome: "blocked",
			mutate: func(_ *testing.T, _ *Hub, gate *toggleGate, _ vault.Agent, _ func(), _ string) {
				gate.blocked.Store(true)
			},
		},
		{
			name:        "request_cancelled_before_send",
			wantOutcome: "error",
			mutate: func(_ *testing.T, _ *Hub, _ *toggleGate, _ vault.Agent, cancelReq func(), _ string) {
				cancelReq()
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			effectFile1 := filepath.Join(t.TempDir(), "effects1.log")
			effectFile2 := filepath.Join(t.TempDir(), "effects2.log")
			cfg := vault.Server{
				Name:     "svc",
				Kind:     "stdio",
				Command:  os.Args[0],
				Enabled:  true,
				Approval: "all",
				Env: map[string]string{
					"ITHIL_TEST_STDIO_SERVER": "safety",
					"ITHIL_TEST_EFFECT_FILE":  effectFile1,
				},
			}
			h, audit, agent := newSafetyHub(t, cfg)
			gate := &toggleGate{}
			h.Gate = gate

			reqDone := make(chan struct{})
			cancelReq := func() { close(reqDone) }
			ctx := WithRequestDone(context.Background(), reqDone)

			resCh := make(chan *mcp.CallToolResult, 1)
			go func() {
				resCh <- callViaMCP(t, ctx, h, agent, ToolName("svc", "create_item"), map[string]any{})
			}()

			id := waitQueued(t, h.Approvals)
			sc.mutate(t, h, gate, agent, cancelReq, effectFile2)
			// Approve if still queued (revocation/cancellation may already have resolved it).
			h.Approvals.Decide(id, true)

			res := <-resCh
			if !res.IsError {
				t.Fatalf("expected rejected call, got ok: %q", resultText(res))
			}
			if got := effectCount(t, effectFile1); got != 0 {
				t.Fatalf("original target effect count = %d, want 0", got)
			}
			if got := effectCount(t, effectFile2); got != 0 {
				t.Fatalf("new target effect count = %d, want 0", got)
			}
			events := audit.Recent(10)
			found := false
			for _, ev := range events {
				if ev.Kind == "tool" && ev.Outcome == sc.wantOutcome {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("audit events = %+v, want tool event with outcome %q", events, sc.wantOutcome)
			}
		})
	}
}

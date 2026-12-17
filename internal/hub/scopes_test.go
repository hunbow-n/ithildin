package hub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type blockingGate struct {
	entered chan struct{}
	release chan struct{}
}

func (g *blockingGate) Check() error { return nil }
func (g *blockingGate) Wait(ctx context.Context) error {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDeniedServerHiddenFromInstructionsAndSettle(t *testing.T) {
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	parent, _, err := store.AddAgent("office", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, childTok, err := store.AddChild(parent.ID, "w1", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SetAgentScopes(parent.ID, []string{"*", "-gitlab"}); err != nil {
		t.Fatal(err)
	}
	child, err := store.Authenticate(childTok)
	if err != nil {
		t.Fatal(err)
	}

	h := New(store, nil, nil, "")
	h.ups["gitlab"] = &Upstream{
		Name:  "gitlab",
		State: "connecting",
		cfg:   vault.Server{Name: "gitlab", Enabled: true, Approval: "writes"},
	}
	h.ups["sentry"] = &Upstream{
		Name:  "sentry",
		State: "ready",
		cfg:   vault.Server{Name: "sentry", Enabled: true, Approval: "writes"},
	}

	for name, ag := range map[string]vault.Agent{
		"direct": {Scopes: []string{"*", "-gitlab"}},
		"child":  child,
	} {
		if h.connecting(ag, "") {
			t.Errorf("%s: connecting() waited for denied gitlab server", name)
		}
		h.mu.RLock()
		instr := h.approvalInstructionsLocked(ag)
		h.mu.RUnlock()
		if strings.Contains(instr, "gitlab=") {
			t.Errorf("%s: denied server leaked in instructions: %q", name, instr)
		}
		if !strings.Contains(instr, "sentry=writes") {
			t.Errorf("%s: allowed server missing from instructions: %q", name, instr)
		}
	}
}

func TestParentDenyDuringGateWaitSkipsApprovalAndSend(t *testing.T) {
	effectFile := filepath.Join(t.TempDir(), "effects.log")
	cfg := vault.Server{
		Name:     "svc",
		Kind:     "stdio",
		Command:  os.Args[0],
		Enabled:  true,
		Approval: "all",
		Env: map[string]string{
			"ITHIL_TEST_STDIO_SERVER": "safety",
			"ITHIL_TEST_EFFECT_FILE":  effectFile,
		},
	}
	h, audit, parent := newSafetyHub(t, cfg)
	_, childTok, err := h.Store.AddChild(parent.ID, "w1", []string{"svc"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, err := h.Store.Authenticate(childTok)
	if err != nil {
		t.Fatal(err)
	}

	gate := &blockingGate{entered: make(chan struct{}, 1), release: make(chan struct{})}
	h.Gate = gate

	resCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		resCh <- callViaMCP(t, context.Background(), h, child, ToolName("svc", "create_item"), map[string]any{})
	}()

	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("call did not reach Gate.Wait")
	}

	// Narrow parent while call is blocked in Gate.Wait, then release gate.
	if _, _, err := h.Store.SetAgentScopes(parent.ID, []string{"*", "-svc"}); err != nil {
		t.Fatal(err)
	}
	close(gate.release)

	select {
	case res := <-resCh:
		if !res.IsError {
			t.Fatalf("expected error after parent deny during gate wait, got ok: %q", resultText(res))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call timed out")
	}

	if pending := h.Approvals.List(); len(pending) != 0 {
		t.Fatalf("call entered approval queue despite deny during gate wait: %+v", pending)
	}
	if got := effectCount(t, effectFile); got != 0 {
		t.Fatalf("upstream effect count = %d, want 0", got)
	}
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "denied" {
		t.Fatalf("latest audit event = %+v, want tool/denied", events)
	}
}

func TestParentDenyBeforePreDeadReconnectBlocksSend(t *testing.T) {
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
	h, audit, parent := newSafetyHub(t, cfg)
	_, childTok, err := h.Store.AddChild(parent.ID, "w1", []string{"svc"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	child, err := h.Store.Authenticate(childTok)
	if err != nil {
		t.Fatal(err)
	}

	// Build an MCP session while child is still authorised (simulating already-advertised metadata).
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := h.ServerFor(child).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// Kill the idle upstream session so preDead triggers reconnect, and deny svc on parent.
	h.mu.RLock()
	u := h.ups["svc"]
	h.mu.RUnlock()
	u.close()
	select {
	case <-u.dead:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream dead channel did not close")
	}

	if _, _, err := h.Store.SetAgentScopes(parent.ID, []string{"*", "-svc"}); err != nil {
		t.Fatal(err)
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: ToolName("svc", "create_item"), Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool transport error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected denied error after parent deny + preDead reconnect, got ok: %q", resultText(res))
	}
	if got := effectCount(t, effectFile); got != 0 {
		t.Fatalf("upstream effect count = %d, want 0", got)
	}
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != "denied" {
		t.Fatalf("latest audit event = %+v, want tool/denied", events)
	}
}

package hub

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func boolPtr(v bool) *bool { return &v }

func TestNeedsApprovalModesAndOverrides(t *testing.T) {
	readNamed := &mcp.Tool{Name: "list_items"}
	writeNamed := &mcp.Tool{Name: "send_message"}
	ambiguous := &mcp.Tool{Name: "sync_state"}
	untrustedReadHintOnWrite := &mcp.Tool{
		Name:        "delete_item",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}
	destructiveHint := &mcp.Tool{
		Name:        "sync_state",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}

	tests := []struct {
		name string
		cfg  vault.Server
		tool *mcp.Tool
		want bool
	}{
		{name: "default_empty_is_none_write_tool", cfg: vault.Server{Name: "s"}, tool: writeNamed, want: false},
		{name: "default_empty_with_write_override", cfg: vault.Server{Name: "s", WriteTools: []string{"send_message"}}, tool: writeNamed, want: true},
		{name: "none_with_write_override", cfg: vault.Server{Name: "s", Approval: "none", WriteTools: []string{"sync_state"}}, tool: ambiguous, want: true},
		{name: "read_override_beats_write_override", cfg: vault.Server{Name: "s", Approval: "none", WriteTools: []string{"send_message"}, ReadTools: []string{"send_message"}}, tool: writeNamed, want: false},

		{name: "writes_matches_write_verb", cfg: vault.Server{Name: "s", Approval: "writes"}, tool: writeNamed, want: true},
		{name: "writes_misses_unclassified_name", cfg: vault.Server{Name: "s", Approval: "writes"}, tool: ambiguous, want: false},
		{name: "writes_skips_untrusted_readonly_hint", cfg: vault.Server{Name: "s", Approval: "writes"}, tool: untrustedReadHintOnWrite, want: false},
		{name: "writes_write_override_beats_untrusted_readonly_hint", cfg: vault.Server{Name: "s", Approval: "writes", WriteTools: []string{"delete_item"}}, tool: untrustedReadHintOnWrite, want: true},
		{name: "writes_destructive_hint_asks", cfg: vault.Server{Name: "s", Approval: "writes"}, tool: destructiveHint, want: true},
		{name: "writes_read_override_skips_destructive_hint", cfg: vault.Server{Name: "s", Approval: "writes", ReadTools: []string{"sync_state"}}, tool: destructiveHint, want: false},

		{name: "all_asks_for_read_tool", cfg: vault.Server{Name: "s", Approval: "all"}, tool: readNamed, want: true},
		{name: "all_asks_despite_readonly_hint", cfg: vault.Server{Name: "s", Approval: "all"}, tool: untrustedReadHintOnWrite, want: true},
		{name: "all_read_override_skips", cfg: vault.Server{Name: "s", Approval: "all", ReadTools: []string{"list_items"}}, tool: readNamed, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeedsApproval(tc.cfg, tc.tool); got != tc.want {
				t.Fatalf("NeedsApproval(%+v, %q) = %v, want %v", tc.cfg, tc.tool.Name, got, tc.want)
			}
		})
	}
}

func connectInstructions(t *testing.T, h *Hub, agent vault.Agent) string {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := h.ServerFor(agent).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cli := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cs, err := cli.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	return cs.InitializeResult().Instructions
}

func TestServerForInstructionsAndStatusReflectEffectiveApprovalPolicy(t *testing.T) {
	h := newTestHub(t)
	h.AddBuiltin(&approvalBuiltin{})

	servers := []vault.Server{
		{Name: "default_srv", Kind: "stdio", Command: "/bin/true", Enabled: true},
		{Name: "none_ov", Kind: "stdio", Command: "/bin/true", Enabled: true, Approval: "none", WriteTools: []string{"send_mail"}},
		{Name: "writes_srv", Kind: "http", URL: "http://127.0.0.1:1/mcp", Enabled: true, Approval: "writes", WriteTools: []string{"sync_state", "both"}, ReadTools: []string{"both", "create_draft"}},
		{Name: "all_srv", Kind: "http", URL: "http://127.0.0.1:2/mcp", Enabled: true, Approval: "all", ReadTools: []string{"list_items"}},
		{Name: "disabled_srv", Kind: "stdio", Command: "/bin/true", Enabled: false, Approval: "all"},
		{Name: "draft_srv", Kind: "stdio", Command: "/bin/true", Enabled: false, Draft: true, Approval: "writes"},
	}
	if err := h.Store.Update(func(st *vault.State) error {
		st.Servers = servers
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	for _, cfg := range servers {
		state := "ready"
		if cfg.Draft {
			state = "draft"
		} else if !cfg.Enabled {
			state = "disabled"
		}
		h.ups[cfg.Name] = &Upstream{Name: cfg.Name, Kind: cfg.Kind, State: state, cfg: cfg}
	}
	h.mu.Unlock()

	// Full-scope agent sees all enabled non-draft servers and effective modes/overrides.
	fullInstr := connectInstructions(t, h, vault.Agent{Name: "full", Scopes: []string{"*"}})
	if strings.Contains(fullInstr, "Tools that change something wait for the user's approval") {
		t.Fatalf("instructions still promise unconditional approval for writes: %q", fullInstr)
	}
	for _, want := range []string{
		"default: none",
		"untrusted upstream hints",
		"all_srv=all (never ask: list_items)",
		"default_srv=none",
		"none_ov=none (always ask: send_mail)",
		"writes_srv=writes (always ask: sync_state; never ask: both, create_draft)",
		"box__send",
		"ithil__status",
	} {
		if !strings.Contains(fullInstr, want) {
			t.Errorf("full instructions missing %q:\n%s", want, fullInstr)
		}
	}
	for _, forbidden := range []string{"disabled_srv", "draft_srv"} {
		if strings.Contains(fullInstr, forbidden) {
			t.Errorf("full instructions should not include %q:\n%s", forbidden, fullInstr)
		}
	}

	// Narrow-scope agent only sees servers and overrides within its scopes.
	narrowInstr := connectInstructions(t, h, vault.Agent{Name: "narrow", Scopes: []string{"writes_srv:sync_state"}})
	if !strings.Contains(narrowInstr, "writes_srv=writes (always ask: sync_state)") {
		t.Errorf("narrow instructions missing scoped server/override:\n%s", narrowInstr)
	}
	for _, forbidden := range []string{"create_draft", "all_srv", "default_srv", "none_ov", "box__send", "ithil__status"} {
		if strings.Contains(narrowInstr, forbidden) {
			t.Errorf("narrow instructions leaked out-of-scope %q:\n%s", forbidden, narrowInstr)
		}
	}

	// Hub.Status exposes effective approval mode and overrides for upstreams and built-ins.
	byName := map[string]Upstream{}
	for _, u := range h.Status() {
		byName[u.Name] = u
	}
	if byName["default_srv"].Approval != "none" {
		t.Errorf("default_srv status approval = %q, want none", byName["default_srv"].Approval)
	}
	if byName["writes_srv"].Approval != "writes" || !slices.Equal(byName["writes_srv"].WriteTools, []string{"sync_state", "both"}) || !slices.Equal(byName["writes_srv"].ReadTools, []string{"both", "create_draft"}) {
		t.Errorf("writes_srv status = %+v", byName["writes_srv"])
	}
	if byName["all_srv"].Approval != "all" || !slices.Equal(byName["all_srv"].ReadTools, []string{"list_items"}) {
		t.Errorf("all_srv status = %+v", byName["all_srv"])
	}
	if byName["box"].Approval != "" || !slices.Equal(byName["box"].WriteTools, []string{"send"}) {
		t.Errorf("builtin box status = %+v", byName["box"])
	}

	// Stored server policies and defaults were not mutated.
	snap := h.Store.Snapshot()
	if snap.Servers[0].Approval != "" || snap.Servers[0].ApprovalMode() != vault.DefaultApproval {
		t.Errorf("stored default server changed: %+v", snap.Servers[0])
	}
	if snap.Servers[2].Approval != "writes" || snap.Servers[3].Approval != "all" {
		t.Errorf("stored server policies changed: %+v", snap.Servers)
	}
}

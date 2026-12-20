package vault

import (
	"testing"
)

func TestValidateAndNormalizeChatSources(t *testing.T) {
	got, err := NormalizeChatSources([]string{"claude", "-codex", "claude", "-codex"})
	if err != nil {
		t.Fatalf("NormalizeChatSources valid: %v", err)
	}
	if len(got) != 2 || got[0] != "claude" || got[1] != "-codex" {
		t.Fatalf("NormalizeChatSources = %v, want [claude -codex]", got)
	}
	for _, bad := range []string{"", "-", "--codex", "-*", "*", "unknown", "-unknown", " claude", "claude ", "claude\n"} {
		if _, err := ValidateChatSource(bad); err == nil {
			t.Fatalf("ValidateChatSource(%q) expected error", bad)
		}
	}
}

func TestSourceScopeInheritanceAndNarrowing(t *testing.T) {
	s, _ := open(t)

	// Legacy / unrestricted token sees every source (including empty).
	legacy, legacyTok, err := s.AddAgent("legacy", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authLegacy, err := s.Authenticate(legacyTok)
	if err != nil {
		t.Fatal(err)
	}
	if authLegacy.SourceScope().Restricted || !authLegacy.AllowsSource("codex") || !authLegacy.AllowsSource("") || !authLegacy.AllowsSource("future") {
		t.Fatalf("legacy token should be unrestricted: %+v", authLegacy.SourceScope())
	}

	// Root token with denylist: hides codex and empty, keeps future sources visible.
	rootDeny, rootDenyTok, err := s.AddAgentWithRestrictions("claude-root", []string{"*"}, nil, []string{"-codex"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authDeny, err := s.Authenticate(rootDenyTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authDeny.SourceScope().Restricted || authDeny.SourceScope().AllowOnly {
		t.Fatalf("expected restricted denylist, got %+v", authDeny.SourceScope())
	}
	if authDeny.AllowsSource("codex") || authDeny.AllowsSource("") {
		t.Fatalf("denylist should block codex and empty")
	}
	if !authDeny.AllowsSource("claude") || !authDeny.AllowsSource("future") {
		t.Fatalf("denylist should allow claude and future sources")
	}

	// Child without explicit chat sources inherits parent's denylist.
	_, childInhTok, err := s.AddChild(rootDeny.ID, "inh", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authChildInh, err := s.Authenticate(childInhTok)
	if err != nil {
		t.Fatal(err)
	}
	if authChildInh.AllowsSource("codex") || !authChildInh.AllowsSource("claude") || !authChildInh.AllowsSource("qwen") {
		t.Fatalf("inherited denylist wrong: %+v", authChildInh.SourceScope())
	}

	// Child narrowing denylist to an allowlist subset succeeds.
	childAllow, childAllowTok, err := s.AddChildWithRestrictions(rootDeny.ID, "only-claude", []string{"*"}, nil, []string{"claude"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authChildAllow, err := s.Authenticate(childAllowTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authChildAllow.AllowsSource("claude") || authChildAllow.AllowsSource("qwen") || authChildAllow.AllowsSource("codex") || authChildAllow.AllowsSource("future") {
		t.Fatalf("narrowed allowlist wrong: %+v", authChildAllow.SourceScope())
	}

	// Child cannot widen past parent's denylist.
	if _, _, err := s.AddChildWithRestrictions(rootDeny.ID, "bad1", []string{"*"}, nil, []string{"codex"}, 0); err == nil {
		t.Fatal("child allowing parent-denied source should fail")
	}
	if _, _, err := s.AddChildWithRestrictions(rootDeny.ID, "bad2", []string{"*"}, nil, []string{"-dsh"}, 0); err == nil {
		t.Fatal("child denylist omitting parent's deny should fail")
	}
	if _, _, err := s.SetAgentChatSources(childAllow.ID, nil); err == nil {
		t.Fatal("clearing chat sources on child under restricted parent should fail")
	}
	if _, _, err := s.SetAgentChatSources(childAllow.ID, []string{"claude", "codex"}); err == nil {
		t.Fatal("widening child to include parent-denied source should fail")
	}

	// Root narrows to deny claude as well -> existing childAllow ("claude") becomes deny-all.
	if _, _, err := s.SetAgentChatSources(rootDeny.ID, []string{"-codex", "-claude"}); err != nil {
		t.Fatal(err)
	}
	authChildConflict, err := s.Authenticate(childAllowTok)
	if err != nil {
		t.Fatal(err)
	}
	sc := authChildConflict.SourceScope()
	if !sc.Restricted || !sc.DenyAll() || authChildConflict.AllowsSource("claude") || authChildConflict.AllowsSource("qwen") {
		t.Fatalf("expected deny-all on conflict, got %+v", sc)
	}

	// Root token with allowlist: child cannot switch to denylist or add unlisted source.
	rootAllow, _, err := s.AddAgentWithRestrictions("allow-root", []string{"*"}, nil, []string{"claude", "qwen"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddChildWithRestrictions(rootAllow.ID, "wide-deny", []string{"*"}, nil, []string{"-codex"}, 0); err == nil {
		t.Fatal("child denylist under parent allowlist should fail")
	}
	if _, _, err := s.AddChildWithRestrictions(rootAllow.ID, "wide-allow", []string{"*"}, nil, []string{"claude", "dsh"}, 0); err == nil {
		t.Fatal("child allowlist with source outside parent allowlist should fail")
	}
	_, childSubTok, err := s.AddChildWithRestrictions(rootAllow.ID, "sub", []string{"*"}, nil, []string{"qwen"}, 0)
	if err != nil {
		t.Fatalf("valid allowlist narrowing failed: %v", err)
	}
	authSub, err := s.Authenticate(childSubTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authSub.AllowsSource("qwen") || authSub.AllowsSource("claude") || authSub.AllowsSource("codex") {
		t.Fatalf("allowlist child scope wrong: %+v", authSub.SourceScope())
	}

	// Dynamic narrowing on previously unrestricted parent restricts existing child immediately.
	_, dynTok, err := s.AddChild(legacy.ID, "dyn", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetAgentChatSources(legacy.ID, []string{"-codex"}); err != nil {
		t.Fatal(err)
	}
	authDyn, err := s.Authenticate(dynTok)
	if err != nil {
		t.Fatal(err)
	}
	if authDyn.AllowsSource("codex") || !authDyn.AllowsSource("claude") {
		t.Fatalf("dynamic parent narrowing did not restrict child: %+v", authDyn.SourceScope())
	}
	if _, _, err := s.SetAgentChatSources(legacy.ID, nil); err != nil {
		t.Fatal(err)
	}
	authDynAfter, err := s.Authenticate(dynTok)
	if err != nil {
		t.Fatal(err)
	}
	if authDynAfter.SourceScope().Restricted {
		t.Fatalf("expected unrestricted after clearing root chat sources: %+v", authDynAfter.SourceScope())
	}

	// Canonical equality: mixed allow+deny equals pure allowlist without denied entry.
	a := parseSourceRules([]string{"claude", "codex", "-codex"})
	b := parseSourceRules([]string{"claude"})
	if !a.Equal(b) {
		t.Fatalf("expected canonical equality: %+v vs %+v", a, b)
	}
}

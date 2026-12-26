package vault

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir, FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestSecretsPersistEncrypted(t *testing.T) {
	s, dir := open(t)
	if err := s.SetSecret("telegram/bot", "123:AAsecret-value-xyz", "test bot"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(s.Path())
	if bytes.Contains(raw, []byte("secret-value")) || bytes.Contains(raw, []byte("telegram")) {
		t.Fatal("vault file contains plaintext")
	}
	s2, err := Open(dir, FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s2.Resolve("ref:telegram/bot"); err != nil || v != "123:AAsecret-value-xyz" {
		t.Fatalf("resolve: %q %v", v, err)
	}
	if v, _ := s2.Resolve("plain"); v != "plain" {
		t.Fatal("plain value changed")
	}
	if _, err := s2.Resolve("ref:missing"); err == nil {
		t.Fatal("missing ref resolved")
	}
}

func TestWrongKeyFails(t *testing.T) {
	s, dir := open(t)
	_ = s.SetSecret("a", "b", "")
	other := filepath.Join(dir, "other")
	_ = FileKey{Path: other}.Put(bytes.Repeat([]byte{1}, 32))
	if _, err := Open(dir, FileKey{Path: other}); err == nil {
		t.Fatal("opened with wrong key")
	}
	os.Remove(filepath.Join(dir, "key"))
	if _, err := Open(dir, FileKey{Path: filepath.Join(dir, "key")}); err == nil {
		t.Fatal("created a new key over an existing vault")
	}
}

func TestAgentTokens(t *testing.T) {
	s, _ := open(t)
	a, tok, err := s.AddAgent("claude", []string{"sentry", "telegram:get_updates"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Authenticate(tok)
	if err != nil || got.ID != a.ID {
		t.Fatalf("auth: %v", err)
	}
	if _, err := s.Authenticate(tok + "x"); err == nil {
		t.Fatal("bad token accepted")
	}
	if !got.Allows("sentry", "search") || !got.Allows("telegram", "get_updates") || got.Allows("telegram", "send_message") {
		t.Fatal("scopes")
	}
	_, old, _ := s.AddAgent("old", nil, -time.Hour)
	_ = old
	if _, err := s.RevokeAgent("claude", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(tok); err == nil {
		t.Fatal("revoked token accepted")
	}
}

func TestChildTokensNarrowAndGoWithTheirParent(t *testing.T) {
	s, _ := open(t)
	p, _, err := s.AddAgent("office", []string{"sentry", "telegram:get_updates", "ithil:issue_agent"}, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{nil, {"*"}, {"telegram"}, {"telegram:*"}, {"telegram:send_message"}, {"ithil"}, {"ithil:revoke_agent"}, {""}, {":x"}} {
		if _, _, err := s.AddChild(p.ID, "x", bad, 0); err == nil {
			t.Errorf("scopes %q issued under %q", bad, p.Scopes)
		}
	}
	if _, _, err := s.AddChild(p.ID, "x", []string{"sentry"}, 3*time.Hour); err == nil {
		t.Error("child outlives its parent")
	}
	if _, _, err := s.AddChild(p.ID, "a/b", []string{"sentry"}, 0); err == nil {
		t.Error("suffix with a slash")
	}
	c, tok, err := s.AddChild(p.ID, "e1", []string{"sentry:search", "telegram:get_updates", "ithil:issue_agent"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "office/e1" || c.Parent != p.ID || !c.Expires.Equal(p.Expires) {
		t.Fatalf("child %+v", c)
	}
	if a, err := s.Authenticate(tok); err != nil || a.ID != c.ID {
		t.Fatalf("child auth: %v", err)
	}
	if _, _, err := s.AddChild(p.ID, "e1", []string{"sentry"}, 0); err == nil {
		t.Error("duplicate child name")
	}
	g, gtok, err := s.AddChild(c.ID, "g", []string{"sentry:search"}, time.Hour)
	if err != nil || g.Name != "office/e1/g" {
		t.Fatalf("grandchild %+v: %v", g, err)
	}
	sib, _, _ := s.AddChild(p.ID, "e2", []string{"sentry"}, 0)
	if _, err := s.RevokeAgent(sib.ID, c.ID); err == nil {
		t.Error("revoked a sibling, not a descendant")
	}
	if _, err := s.RevokeAgent(p.ID, c.ID); err == nil {
		t.Error("revoked its own parent")
	}
	gone, err := s.RevokeAgent("office/e1", p.ID)
	if err != nil || len(gone) != 2 || !slices.Contains(gone, c.ID) || !slices.Contains(gone, g.ID) {
		t.Fatalf("revoke: %v %v", gone, err)
	}
	if _, err := s.Authenticate(gtok); err == nil || s.Active(g.ID) {
		t.Error("grandchild outlived the revoked child")
	}
	if !s.Active(p.ID) || !s.Active(sib.ID) {
		t.Error("revoke took the parent or a sibling")
	}
}

func TestExplicitToolsNeedTheirExactScope(t *testing.T) {
	for _, scopes := range [][]string{{"*"}, {"ithil"}, {"ithil:*"}} {
		if (Agent{Scopes: scopes}).Allows("ithil", "issue_agent") {
			t.Errorf("%q reaches ithil:issue_agent", scopes)
		}
	}
	if a := (Agent{Scopes: []string{"ithil:issue_agent"}}); !a.Allows("ithil", "issue_agent") || a.Allows("ithil", "revoke_agent") {
		t.Error("exact scope")
	}
	if !(Agent{Scopes: []string{"*"}}).Allows("ithil", "status") {
		t.Error("* lost ordinary tools")
	}
}

func TestUpdateRollsBackOnError(t *testing.T) {
	s, _ := open(t)
	_ = s.SetSecret("keep", "1", "")
	_ = s.Update(func(st *State) error {
		delete(st.Secrets, "keep")
		return os.ErrInvalid
	})
	if _, err := s.Resolve("ref:keep"); err != nil {
		t.Fatal("failed update was not rolled back")
	}
}

func TestSecretFingerprintAndNoteUpdates(t *testing.T) {
	if got := SecretFingerprint("abc"); got != "ba7816bf" {
		t.Fatalf("SecretFingerprint(abc) = %q, want ba7816bf", got)
	}
	s, _ := open(t)
	if err := s.SetSecret("api/key", "v1", "initial note"); err != nil {
		t.Fatal(err)
	}
	// Nil note preserves existing note.
	if err := s.SetSecretWithNote("api/key", "v2", nil); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot().Secrets["api/key"].Note; got != "initial note" {
		t.Fatalf("nil note overwrote existing note: %q", got)
	}
	// Explicit empty note clears it.
	empty := ""
	if err := s.SetSecretWithNote("api/key", "v3", &empty); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot().Secrets["api/key"].Note; got != "" {
		t.Fatalf("empty note did not clear existing note: %q", got)
	}
	// Non-empty note sets it again.
	updated := "rotated"
	if err := s.SetSecretWithNote("api/key", "v4", &updated); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot().Secrets["api/key"].Note; got != "rotated" {
		t.Fatalf("updated note = %q, want rotated", got)
	}
}

func TestDenyScopes(t *testing.T) {
	a := Agent{Scopes: []string{"*", "-gitlab"}}
	if a.Allows("gitlab", "get_issue") || a.Allows("gitlab", "create_issue") {
		t.Error("[" + strings.Join(a.Scopes, ",") + "] allowed gitlab")
	}
	if !a.Allows("sentry", "search") || !a.Allows("newserver", "any_tool") {
		t.Error("[" + strings.Join(a.Scopes, ",") + "] blocked other servers")
	}
	if a.Allows("ithil", "issue_agent") || a.Allows("sessions", "send") {
		t.Error("explicit tool reachable via *")
	}
	if a.UsesServer("gitlab") || !a.UsesServer("sentry") {
		t.Error("UsesServer did not respect -gitlab")
	}

	b := Agent{Scopes: []string{"*", "-gitlab:create_issue"}}
	if b.Allows("gitlab", "create_issue") {
		t.Error("-gitlab:create_issue did not deny tool")
	}
	if !b.Allows("gitlab", "get_issue") || !b.UsesServer("gitlab") {
		t.Error("-gitlab:create_issue denied other gitlab tools")
	}

	// Deny overrides exact allow, including explicitTools.
	c := Agent{Scopes: []string{"gitlab:create_issue", "-gitlab:create_issue"}}
	if c.Allows("gitlab", "create_issue") || c.UsesServer("gitlab") {
		t.Error("exact allow beat exact deny")
	}
	d := Agent{Scopes: []string{"gitlab:create_issue", "-gitlab"}}
	if d.Allows("gitlab", "create_issue") || d.UsesServer("gitlab") {
		t.Error("exact allow beat server deny")
	}
	e := Agent{Scopes: []string{"ithil:issue_agent", "-ithil"}}
	if e.Allows("ithil", "issue_agent") {
		t.Error("explicit tool beat server deny")
	}
}

func TestValidateAndSetAgentScopes(t *testing.T) {
	s, _ := open(t)
	a, _, err := s.AddAgent("claude", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{nil, {}, {"-*"}, {"-*:*"}, {"-"}, {""}, {"--gitlab"}, {"-gitlab:"}, {":tool"}, {"gitlab:"}, {"*:tool"}, {"-gitlab "}} {
		if _, _, err := s.SetAgentScopes(a.ID, bad); err == nil {
			t.Errorf("SetAgentScopes accepted invalid %q", bad)
		}
	}
	if _, _, err := s.SetAgentScopes("missing", []string{"*"}); !errors.Is(err, ErrNoAgent) {
		t.Errorf("missing agent err = %v, want ErrNoAgent", err)
	}
	old, updated, err := s.SetAgentScopes(a.Name, []string{"*", "-gitlab:*", "-gitlab"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(old, []string{"*"}) || !slices.Equal(updated.Scopes, []string{"*", "-gitlab"}) {
		t.Fatalf("old=%v updated=%v", old, updated.Scopes)
	}
}

func TestParentDenyAppliesToOldChildrenAndGrandchildren(t *testing.T) {
	s, _ := open(t)
	p, _, err := s.AddAgent("office", []string{"*", "ithil:issue_agent"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, ctok, err := s.AddChild(p.ID, "e1", []string{"*", "ithil:issue_agent"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	g, gtok, err := s.AddChild(c.ID, "g1", []string{"gitlab", "sentry"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Narrow parent after child and grandchild were already issued.
	if _, _, err := s.SetAgentScopes(p.ID, []string{"*", "-gitlab", "ithil:issue_agent"}); err != nil {
		t.Fatal(err)
	}

	// Both Authenticate and ActiveAgent enforce parent deny on old descendants.
	for name, tok := range map[string]string{"child": ctok, "grandchild": gtok} {
		ag, err := s.Authenticate(tok)
		if err != nil {
			t.Fatalf("%s auth: %v", name, err)
		}
		if ag.Allows("gitlab", "get_issue") || ag.UsesServer("gitlab") {
			t.Errorf("%s still allowed gitlab after parent deny", name)
		}
		if !ag.Allows("sentry", "search") {
			t.Errorf("%s lost sentry after parent denied gitlab", name)
		}
	}
	if activeG, ok := s.ActiveAgent(g.ID); !ok || activeG.Allows("gitlab", "get_issue") {
		t.Error("ActiveAgent did not enforce ancestor deny")
	}

	// Old child cannot issue a grandchild wider than the narrowed parent.
	for _, bad := range [][]string{{"*"}, {"gitlab"}, {"gitlab:get_issue"}} {
		if _, _, err := s.AddChild(c.ID, "bad", bad, 0); err == nil {
			t.Errorf("old child issued %q despite narrowed parent", bad)
		}
	}
	if _, _, err := s.AddChild(c.ID, "ok1", []string{"*", "-gitlab", "-telegram"}, 0); err != nil {
		t.Errorf("narrowed wildcard child rejected: %v", err)
	}
	if _, _, err := s.SetAgentScopes(c.ID, []string{"*"}); err == nil {
		t.Error("SetAgentScopes allowed child wider than narrowed parent")
	}
	if _, _, err := s.SetAgentScopes(c.ID, []string{"*", "-gitlab", "-telegram"}); err != nil {
		t.Errorf("SetAgentScopes rejected valid narrower child scopes: %v", err)
	}
}

func TestParentPositiveNarrowingAndToolDenyCovers(t *testing.T) {
	s, _ := open(t)
	p, _, err := s.AddAgent("office", []string{"*"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, ctok, err := s.AddChild(p.ID, "e1", []string{"gitlab", "sentry"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Narrow parent with positive scopes only (no '-'): old child still loses gitlab.
	if _, _, err := s.SetAgentScopes(p.ID, []string{"sentry"}); err != nil {
		t.Fatal(err)
	}
	ag, err := s.Authenticate(ctok)
	if err != nil {
		t.Fatal(err)
	}
	if ag.Allows("gitlab", "get_issue") || ag.UsesServer("gitlab") {
		t.Error("old child kept gitlab after parent narrowed to positive [sentry]")
	}
	if !ag.Allows("sentry", "search") {
		t.Error("old child lost sentry")
	}

	// Tool-level deny on parent: child cannot claim whole server without the tool deny.
	if _, _, err := s.SetAgentScopes(p.ID, []string{"*", "-gitlab:create_issue"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"*"}, {"gitlab"}, {"gitlab:*"}, {"gitlab:create_issue"}} {
		if _, _, err := s.AddChild(p.ID, "bad", bad, 0); err == nil {
			t.Errorf("AddChild accepted %q despite parent -gitlab:create_issue", bad)
		}
	}
	if _, _, err := s.AddChild(p.ID, "ok-srv", []string{"gitlab", "-gitlab:create_issue"}, 0); err != nil {
		t.Errorf("AddChild rejected [gitlab -gitlab:create_issue]: %v", err)
	}
	if _, _, err := s.AddChild(p.ID, "ok-tool", []string{"gitlab:get_issue"}, 0); err != nil {
		t.Errorf("AddChild rejected [gitlab:get_issue]: %v", err)
	}
	if _, _, err := s.SetAgentScopes(c.ID, []string{"gitlab"}); err == nil {
		t.Error("SetAgentScopes accepted [gitlab] despite parent -gitlab:create_issue")
	}
}

func TestLegacyVaultWithoutDeniesLoadsCleanly(t *testing.T) {
	s, dir := open(t)
	_, tok, err := s.AddAgent("legacy", []string{"*", "ithil:issue_agent"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	a, err := reopened.Authenticate(tok)
	if err != nil {
		t.Fatalf("auth after reopen: %v", err)
	}
	if !a.Allows("gitlab", "get_issue") || !a.Allows("ithil", "issue_agent") || a.Allows("ithil", "revoke_agent") {
		t.Fatalf("unexpected scopes after reopen: %+v", a.Scopes)
	}
	if reopened.Snapshot().Settings.IntegrationScopes != nil {
		t.Fatalf("expected nil IntegrationScopes, got %v", reopened.Snapshot().Settings.IntegrationScopes)
	}
}

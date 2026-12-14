package vault

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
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

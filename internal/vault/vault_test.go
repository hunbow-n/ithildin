package vault

import (
	"bytes"
	"os"
	"path/filepath"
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
	if err := s.RevokeAgent("claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(tok); err == nil {
		t.Fatal("revoked token accepted")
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

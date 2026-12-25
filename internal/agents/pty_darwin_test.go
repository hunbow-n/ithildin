package agents

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// fakeTerminal stands in for claude attach: it draws a screen, then keeps
// every byte it gets.
func fakeTerminal(out string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", `echo ready; stty raw -echo; exec cat > "$1"`, "sh", out)
}

func shortTyping(t *testing.T) {
	q, k := attachQuiet, keyPause
	attachQuiet, keyPause = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { attachQuiet, keyPause = q, k })
}

func TestTypeIntoPastesTextAndEnter(t *testing.T) {
	out := filepath.Join(t.TempDir(), "typed")
	shortTyping(t)
	checks := 0
	if err := typeInto(context.Background(), fakeTerminal(out), func() error { checks++; return nil }, "next\ntask"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if want := "\x1b[200~next\ntask\x1b[201~\r"; string(b) != want || checks != 1 {
		t.Fatalf("typed %q with %d checks, want %q after one check", b, checks, want)
	}
}

func TestTypeIntoReportsAnEndedClient(t *testing.T) {
	shortTyping(t)
	cmd := exec.Command("/bin/sh", "-c", "echo 'tunlock run: exit not verified'; exit 1")
	err := typeInto(context.Background(), cmd, func() error { return nil }, "x")
	if err == nil || !strings.Contains(err.Error(), "not verified") {
		t.Fatalf("typeInto = %v, want the client's last line", err)
	}
}

func TestTypeIntoRefusesWithoutTyping(t *testing.T) {
	out := filepath.Join(t.TempDir(), "typed")
	shortTyping(t)
	err := typeInto(context.Background(), fakeTerminal(out), func() error { return errors.New("busy") }, "next task")
	if err == nil || errors.Is(err, vault.ErrUnknownOutcome) {
		t.Fatalf("typeInto = %v, want a plain refusal", err)
	}
	if b, _ := os.ReadFile(out); len(b) != 0 {
		t.Fatalf("typed %q after the readiness check failed", b)
	}
}

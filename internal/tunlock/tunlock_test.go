package tunlock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fake(t *testing.T, body string) *Reader {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tunlock")
	if err := os.WriteFile(p, []byte("#!/bin/sh\ncat <<'EOF'\n"+body+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Reader{Path: p, Policy: "when-protected"}
}

func TestGate(t *testing.T) {
	cases := []struct {
		name, body string
		blocked    bool
	}{
		{"protected verified", "mode=protected\nphase=open\negress_ok=1\nstale=0", false},
		{"protected not verified", "mode=protected\nphase=blocked\negress_ok=0\nerror=exit_mismatch", true},
		{"protected stale", "mode=protected\nphase=open\negress_ok=1\nstale=1", true},
		{"off by user", "mode=off\nphase=off", false},
		{"unreadable", "garbage", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := fake(t, c.body).Check()
			if (err != nil) != c.blocked {
				t.Fatalf("blocked=%v err=%v", c.blocked, err)
			}
		})
	}
}

func TestNotInstalledDoesNotBlock(t *testing.T) {
	r := &Reader{Path: "/nonexistent/tunlock", Policy: "when-protected"}
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyOff(t *testing.T) {
	r := fake(t, "mode=protected\nphase=blocked")
	r.Policy = "off"
	if err := r.Check(); err != nil {
		t.Fatal(err)
	}
}

// flip writes a fake tunlock whose answer comes from a state file.
func flip(t *testing.T) (*Reader, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	p := filepath.Join(dir, "tunlock")
	if err := os.WriteFile(p, []byte("#!/bin/sh\ncat '"+state+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	set(t, state, "mode=protected\nphase=blocked\negress_ok=0")
	return &Reader{Path: p, Policy: "wait", TTL: time.Hour}, state
}

func set(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWaitHoldsUntilVerified(t *testing.T) {
	r, state := flip(t)
	go func() {
		time.Sleep(700 * time.Millisecond)
		set(t, state, "mode=protected\nphase=open\negress_ok=1\nstale=0")
	}()
	start := time.Now()
	if err := r.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 600*time.Millisecond || d > 3*time.Second {
		t.Fatalf("released after %s", d)
	}
}

func TestWaitGivesUp(t *testing.T) {
	r, _ := flip(t)
	r.MaxWait = 600 * time.Millisecond
	if err := r.Wait(context.Background()); !errors.Is(err, ErrNotVerified) {
		t.Fatalf("err=%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r.MaxWait = 0
	start := time.Now()
	if err := r.Wait(ctx); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %s", err, time.Since(start))
	}
}

func TestBlockRefusesAtOnce(t *testing.T) {
	r, _ := flip(t)
	r.Policy = "block"
	start := time.Now()
	if err := r.Wait(context.Background()); err == nil || time.Since(start) > time.Second {
		t.Fatalf("err=%v after %s", err, time.Since(start))
	}
}

func TestNormPolicy(t *testing.T) {
	for in, want := range map[string]string{"": "wait", "when-protected": "wait", "wait": "wait", "block": "block", "off": "off"} {
		if got := NormPolicy(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestCommandIgnoresInheritedSnapshot(t *testing.T) {
	t.Setenv("TUNLOCK_CONF", "/gone/ithil-tunlock-1.conf")
	p := filepath.Join(t.TempDir(), "tunlock")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho \"conf=${TUNLOCK_CONF-unset}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := Command(context.Background(), p, "status").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "conf=unset\n" {
		t.Fatalf("Tunlock saw an inherited configuration: %q", got)
	}
}

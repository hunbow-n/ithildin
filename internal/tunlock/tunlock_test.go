package tunlock

import (
	"os"
	"path/filepath"
	"testing"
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

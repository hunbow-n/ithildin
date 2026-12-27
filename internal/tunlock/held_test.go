package tunlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const protectedState = "mode=protected\nphase=open\negress_ok=1\nstale=0\nverdict=protected\nreason=ok\nconfig="

// fakeHold writes a Tunlock stand-in: status prints the state file, config
// echoes the snapshot it is given.
func fakeHold(t *testing.T, hold bool) (bin, state, installed string) {
	t.Helper()
	dir := t.TempDir()
	state, installed = filepath.Join(dir, "state"), filepath.Join(dir, "tunlock.conf")
	usage := "run [--quiet]"
	if hold {
		usage = "run [--hold] [--quiet]"
	}
	script := "#!/bin/sh\n# RUN_USAGE='tunlock " + usage + "'\ncase $1 in\n" +
		"status) cat '" + state + "' ;;\n" +
		"config) cat \"$TUNLOCK_CONF\" ;;\n" +
		"esac\n"
	bin = filepath.Join(dir, "tunlock")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	set(t, installed, "EXPECTED_EGRESS=192.0.2.1\nPF_ANCHOR=tunlock")
	return bin, state, installed
}

func reason(err error) string {
	var re *RouteError
	if errors.As(err, &re) {
		return re.Reason
	}
	if err != nil {
		return "other: " + err.Error()
	}
	return ""
}

func TestRequireRoute(t *testing.T) {
	const pin = "abc"
	for _, tt := range []struct {
		name, state, pin, want string
		hold                   bool
	}{
		{"protected", protectedState, "", "", true},
		{"protected, pinned config", protectedState + pin, pin, "", true},
		{"other config", protectedState + "def", pin, RouteMismatch, true},
		{"no hold support", protectedState, "", RouteNoHold, false},
		{"switched off", "mode=direct\nverdict=direct\nreason=off", "", RouteDirect, true},
		{"tunnel lost", "mode=protected\nphase=block\negress_ok=0\nverdict=blocked\nreason=no_tun", "", RouteUnverified, true},
		{"rules not in force", "mode=protected\nphase=open\negress_ok=1\nverdict=unprotected", "", RouteUnverified, true},
		{"stale", strings.Replace(protectedState, "stale=0", "stale=1", 1), "", RouteUnverified, true},
		{"exit not verified", strings.Replace(protectedState, "egress_ok=1", "egress_ok=0", 1), "", RouteUnverified, true},
		{"unreadable", "garbage", "", RouteUnreadable, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin, state, _ := fakeHold(t, tt.hold)
			set(t, state, tt.state)
			if got := reason(RequireRoute(bin, tt.pin)); got != tt.want {
				t.Fatalf("reason = %q, want %q", got, tt.want)
			}
		})
	}
	if got := reason(RequireRoute("/nonexistent/tunlock", "")); got != RouteNotInstalled {
		t.Fatalf("missing Tunlock: reason = %q", got)
	}
}

func TestStageInstalledPinsTheExactBytes(t *testing.T) {
	bin, state, installed := fakeHold(t, true)
	data, _ := os.ReadFile(installed)
	sum := sha256.Sum256(data)
	path, pin, got, err := StageInstalled(context.Background(), bin, installed)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	if staged, _ := os.ReadFile(path); string(staged) != string(data) || got != EffectiveConfig(data) {
		t.Fatalf("staged %q, values %q", staged, got)
	}
	if pin != hex.EncodeToString(sum[:]) {
		t.Fatalf("pin = %q", pin)
	}
	// The guard reports the same hash while it runs these bytes.
	set(t, state, protectedState+pin)
	if err := RequireRoute(bin, pin); err != nil {
		t.Fatal(err)
	}
}

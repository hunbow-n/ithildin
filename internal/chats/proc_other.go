//go:build !darwin && unix

package chats

import "golang.org/x/sys/unix"

// procAlive is a minimal non-Darwin fallback so Go tests can run on Linux CI.
// Production builds target macOS (proc_darwin.go), where sysctl checks both
// zombie/exiting state and process start time against PID reuse.
func procAlive(pid int, _ string) bool {
	return pid > 0 && unix.Kill(pid, 0) == nil
}

// procHost is darwin-only: elsewhere the host stays unknown.
func procHost(int) string { return "" }

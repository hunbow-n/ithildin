package chats

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"strings"
)

// hostOf names the app a session runs under: the nearest ancestor of pid
// (pid itself included) inside an .app bundle, else tmux or screen when the
// chain passes one, else the session's TERM_PROGRAM (iTerm2 runs shells
// under a server outside its bundle). args returns a process's
// kern.procargs2, parent its parent pid (0 when unknown).
func hostOf(pid int, args func(int) []byte, parent func(int) int) string {
	var mux, term string
	for p, i := pid, 0; p > 1 && i < 32; p, i = parent(p), i+1 {
		path, env := parseProcArgs(args(p))
		if p == pid {
			term = strings.TrimSuffix(getenv(env, "TERM_PROGRAM"), ".app")
		}
		if app := appName(path); app != "" {
			return app
		}
		if b := filepath.Base(path); mux == "" && (b == "tmux" || b == "screen") {
			mux = b
		}
	}
	if mux != "" {
		return mux
	}
	return term
}

// appName returns the outermost .app bundle name in an executable path:
// helpers such as "Code Helper (Plugin).app" sit inside the app they serve.
func appName(path string) string {
	i := strings.Index(path, ".app/")
	if i < 0 {
		return ""
	}
	return filepath.Base(path[:i])
}

// parseProcArgs splits kern.procargs2: argc (int32), the executable path,
// NUL padding, argc arguments, then the environment.
func parseProcArgs(b []byte) (path string, env []string) {
	if len(b) < 4 {
		return "", nil
	}
	argc := int(binary.LittleEndian.Uint32(b))
	parts := bytes.Split(b[4:], []byte{0})
	if len(parts) == 0 {
		return "", nil
	}
	path = string(parts[0])
	rest := parts[1:]
	for len(rest) > 0 && len(rest[0]) == 0 {
		rest = rest[1:] // padding after the path
	}
	if argc > len(rest) {
		return path, nil
	}
	for _, e := range rest[argc:] {
		if len(e) == 0 {
			break
		}
		env = append(env, string(e))
	}
	return path, env
}

func getenv(env []string, key string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			return v
		}
	}
	return ""
}

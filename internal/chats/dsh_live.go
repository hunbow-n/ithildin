package chats

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

// A dsh process holds session.lock open while the session is loaded: in an
// app tab or a CLI run. The log's last zstd frames tell what it is doing.

func (l *Live) dsh(ctx context.Context, seen map[string]bool) []Session {
	if time.Since(l.dshAt) > 5*time.Second {
		var locks []string
		for _, f := range DSHSessions(l.Home) {
			locks = append(locks, filepath.Join(filepath.Dir(f), "session.lock"))
		}
		l.dshOpen, l.dshAt = nil, time.Now()
		if len(locks) > 0 {
			open := l.DSHOpen
			if open == nil {
				open = dshOpenLocks
			}
			l.dshOpen = open(ctx, locks)
		}
	}
	var out []Session
	for _, lock := range l.dshOpen {
		path := filepath.Join(filepath.Dir(lock), "session.v4.jsonl.zstd")
		h, ok := l.heads[path]
		if !ok {
			if h, ok = readDSHHead(path); !ok {
				continue
			}
			l.heads[path] = h
		}
		seen[path] = true
		s := Session{Source: "dsh", ID: h.id, Cwd: h.cwd, Started: h.started, State: "paused"}
		if t, ok := l.tail(path, dshTailLines, dshTail); ok {
			s.Last = t.mod
			switch {
			case t.waiting:
				s.State, s.Activity, s.Tool, s.WaitingFor = "waiting", ActUser, t.tool, WaitPermission
				if t.tool != "" {
					s.Ask = &ToolAsk{Tool: t.tool}
				}
			case t.working:
				s.State, s.Activity, s.Tool = "working", t.activity, t.tool
			}
		}
		out = append(out, s)
	}
	return out
}

// dshOpenLocks asks lsof which of the lock files any process holds open.
//
// shortcut: passes every lock path as an argument; switch to a directory
// scan if someone keeps tens of thousands of sessions.
func dshOpenLocks(ctx context.Context, locks []string) []string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// lsof exits 1 when some files are not open; the output is still right.
	b, _ := exec.CommandContext(ctx, "/usr/sbin/lsof", append([]string{"-w", "-n", "-P", "-Fn", "--"}, locks...)...).Output()
	var out []string
	have := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(line, "n"); ok && strings.HasSuffix(p, "/session.lock") && !have[p] {
			have[p] = true
			out = append(out, p)
		}
	}
	return out
}

// readDSHHead reads the session header, the first line of the log.
func readDSHHead(path string) (codexHead, bool) {
	f, err := os.Open(path)
	if err != nil {
		return codexHead{}, false
	}
	defer f.Close()
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return codexHead{}, false
	}
	defer dec.Close()
	line, err := bufio.NewReader(dec).ReadBytes('\n')
	var e dshEvent
	if err != nil || json.Unmarshal(line, &e) != nil || e.Type != "session" {
		return codexHead{}, false
	}
	return codexHead{id: e.ID, cwd: e.Cwd, started: msTime(e.CreatedAt)}, true
}

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// dshTailLines decodes the zstd frames that start in the last n bytes and
// returns their complete lines, newest first. dsh writes one frame per
// batch of events, so frames there decode on their own.
func dshTailLines(path string, n int64) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := max(st.Size()-n, 0)
	b := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
		return nil, err
	}
	// The magic number can also occur inside compressed data: the first
	// position that decodes is a frame start.
	for i := 0; ; {
		j := bytes.Index(b[i:], zstdMagic)
		if j < 0 {
			return nil, nil
		}
		i += j
		if data := decodeFrames(b[i:]); len(data) > 0 {
			return reverseLines(data), nil
		}
		i++
	}
}

// decodeFrames decodes concatenated frames up to a torn or broken tail.
func decodeFrames(b []byte) []byte {
	dec, err := zstd.NewReader(bytes.NewReader(b), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil
	}
	defer dec.Close()
	data, _ := io.ReadAll(dec)
	return data
}

// reverseLines splits complete lines, newest first.
func reverseLines(data []byte) [][]byte {
	end := bytes.LastIndexByte(data, '\n')
	if end < 0 {
		return nil
	}
	lines := bytes.Split(data[:end], []byte{'\n'})
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

// dshTail decides the state from the newest events: an open approval
// question, a turn in progress (and the tool it runs), or nothing.
func dshTail(lines [][]byte) (t tailState, ok bool) {
	decided := map[string]bool{}
	for _, line := range lines {
		var e struct {
			Type string `json:"type"`
			Data struct {
				ID       string `json:"id"` // approval/asked and approval/decided
				Name     string `json:"name"`
				ToolName string `json:"toolName"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "approval/decided":
			decided[e.Data.ID] = true
		case "approval/asked":
			if !decided[e.Data.ID] {
				return tailState{working: true, waiting: true, tool: e.Data.ToolName}, true
			}
		case "turn/end":
			return tailState{}, true
		case "tool/call", "tool/ptc-dispatch-start":
			if !t.working {
				t = tailState{working: true, activity: ActTool, tool: e.Data.Name}
			}
		case "turn/start", "step/start", "tool/result", "assistant/message", "assistant/attempt", "user/message":
			if !t.working {
				t = tailState{working: true, activity: ActModel}
			}
		}
		if t.working && e.Type == "turn/start" {
			return t, true
		}
	}
	return t, t.working
}

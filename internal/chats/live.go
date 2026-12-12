package chats

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Session is an agent session running now. It never holds message text.
type Session struct {
	Source   string           `json:"source"`            // claude | codex | qwen | dsh
	ID       string           `json:"id"`                // the agent's own session id
	Profile  string           `json:"profile,omitempty"` // Ithildin Claude profile; empty for ~/.claude
	PID      int              `json:"pid,omitempty"`
	Cwd      string           `json:"cwd,omitempty"`
	Project  string           `json:"project,omitempty"`
	Title    string           `json:"title,omitempty"`
	Thread   int64            `json:"thread,omitempty"` // archive id; 0 until the next sync imports it
	State    string           `json:"state"`            // working | waiting | paused
	Activity string           `json:"activity,omitempty"`
	Tool     string           `json:"tool,omitempty"`     // agent-facing tool name while a tool runs
	Approval string           `json:"approval,omitempty"` // pending approval id in Ithildin
	Request  *PendingApproval `json:"request,omitempty"`  // what the pending approval asks for
	Started  time.Time        `json:"started,omitzero"`
	Last     time.Time        `json:"last"`
	Guessed  bool             `json:"guessed,omitempty"` // no process check: alive because the file changed recently
	// Transcript is the Claude transcript path; only the daemon reads it.
	Transcript string `json:"-"`
}

// PendingApproval is the Ithildin approval a session waits for.
type PendingApproval struct {
	ID      string    `json:"id"`
	Server  string    `json:"server"`
	Tool    string    `json:"tool"`
	Args    string    `json:"args,omitempty"` // preview with secrets masked, shortened
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`  // denied as a timeout after this
	OpenURL string    `json:"open_url"` // opens the request in the Ithildin app; the link never decides it
}

// Activities while working or waiting.
const (
	ActModel    = "model"    // the model is answering
	ActTool     = "tool"     // a tool call is running
	ActUser     = "user"     // the agent asks the user (permission or question)
	ActApproval = "approval" // the tool call waits for approval in Ithildin
)

// qwenRecent is how long a Qwen chat counts as running after its last write:
// Qwen leaves no trace of its process.
const qwenRecent = 2 * time.Minute

// Live finds running sessions from the agents' session registries and open
// transcript files, and reads only the tails of those transcripts.
type Live struct {
	Home              string
	ClaudeProfilesDir string
	Store             *Store // titles and archive ids; may be nil
	// CodexOpen lists Codex transcripts a codex process holds open; nil uses lsof.
	CodexOpen func(ctx context.Context) []string
	// DSHOpen lists the session.lock files of the given ones that a process
	// holds open; nil uses lsof.
	DSHOpen func(ctx context.Context, locks []string) []string

	mu        sync.Mutex
	tails     map[string]tailState
	heads     map[string]codexHead
	codexAt   time.Time
	codexOpen []string
	dshAt     time.Time
	dshOpen   []string
}

type tailState struct {
	size     int64
	mod      time.Time
	working  bool // Codex, dsh: a turn is in progress
	waiting  bool // dsh: the agent asks the user
	activity string
	tool     string
}

type codexHead struct {
	id, cwd string
	started time.Time
}

// Sessions returns the running sessions in SortSessions order.
func (l *Live) Sessions(ctx context.Context) []Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tails == nil {
		l.tails, l.heads = map[string]tailState{}, map[string]codexHead{}
	}
	seen := map[string]bool{}
	out := []Session{} // JSON [] rather than null
	out = append(out, l.claude("", filepath.Join(l.Home, ".claude"), seen)...)
	if l.ClaudeProfilesDir != "" {
		dirs, _ := os.ReadDir(l.ClaudeProfilesDir)
		for _, d := range dirs {
			if d.IsDir() {
				out = append(out, l.claude(d.Name(), filepath.Join(l.ClaudeProfilesDir, d.Name(), "config"), seen)...)
			}
		}
	}
	out = append(out, l.codex(ctx, seen)...)
	out = append(out, l.qwen(seen)...)
	out = append(out, l.dsh(ctx, seen)...)
	for path := range l.tails {
		if !seen[path] {
			delete(l.tails, path)
		}
	}
	for path := range l.heads {
		if !seen[path] {
			delete(l.heads, path)
		}
	}
	for i := range out {
		l.describe(ctx, &out[i])
	}
	SortSessions(out)
	return out
}

// SortSessions puts waiting sessions first, then working, then paused,
// newest first within each group.
func SortSessions(ss []Session) {
	rank := map[string]int{"waiting": 0, "working": 1, "paused": 2}
	sort.SliceStable(ss, func(i, j int) bool {
		a, b := ss[i], ss[j]
		if rank[a.State] != rank[b.State] {
			return rank[a.State] < rank[b.State]
		}
		if !a.Started.Equal(b.Started) {
			return a.Started.After(b.Started)
		}
		return a.Source+a.ID < b.Source+b.ID
	})
}

// describe adds the archive's title, project and id.
func (l *Live) describe(ctx context.Context, s *Session) {
	if l.Store != nil {
		if t, err := l.Store.FindThread(ctx, s.Source+":"+s.ID); err == nil {
			s.Thread, s.Title, s.Project = t.ID, t.Title, t.Project
			if s.Cwd == "" {
				s.Cwd = t.Cwd
			}
		}
	}
	if s.Project == "" && s.Cwd != "" {
		s.Project = filepath.Base(s.Cwd)
	}
}

// claudeReg is ~/.claude/sessions/<pid>.json, written by each running
// Claude Code process.
type claudeReg struct {
	PID             int    `json:"pid"`
	SessionID       string `json:"sessionId"`
	Cwd             string `json:"cwd"`
	Status          string `json:"status"` // busy | idle | waiting
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
	StartedAt       int64  `json:"startedAt"`
	ProcStart       string `json:"procStart"`
}

func (l *Live) claude(profile, configDir string, seen map[string]bool) []Session {
	files, _ := filepath.Glob(filepath.Join(configDir, "sessions", "*.json"))
	var out []Session
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var r claudeReg
		if json.Unmarshal(b, &r) != nil || r.SessionID == "" || !procAlive(r.PID, r.ProcStart) {
			continue // a crashed process leaves its file behind
		}
		s := Session{Source: "claude", ID: r.SessionID, Profile: profile, PID: r.PID, Cwd: r.Cwd,
			Started: msTime(r.StartedAt), Last: msTime(r.StatusUpdatedAt)}
		switch r.Status {
		case "busy":
			s.State = "working"
		case "waiting":
			s.State, s.Activity = "waiting", ActUser
		default:
			s.State = "paused"
		}
		if path := claudeTranscript(configDir, r.SessionID); path != "" {
			seen[path] = true
			s.Transcript = path
			if t, ok := l.tail(path, tailLines, claudeTail); ok {
				if t.mod.After(s.Last) {
					s.Last = t.mod
				}
				if s.State != "paused" {
					s.Tool = t.tool
					if s.Activity == "" {
						s.Activity = t.activity
					}
				}
			}
		}
		out = append(out, s)
	}
	return out
}

func claudeTranscript(configDir, id string) string {
	m, _ := filepath.Glob(filepath.Join(configDir, "projects", "*", id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

// HasToolUse reports whether the session's transcript, or one of its
// subagents', holds the tool call id that Claude Code sent with an MCP call.
func (s Session) HasToolUse(id string) bool {
	if s.Transcript == "" || id == "" {
		return false
	}
	subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(s.Transcript, ".jsonl"), "subagents", "agent-*.jsonl"))
	q := []byte(`"` + id + `"`)
	for _, path := range append([]string{s.Transcript}, subs...) {
		// shortcut: only the last 1 MB is searched; the call is bound on the first
		// poll after it starts, so its tool_use is near the end then.
		if b, _, err := tailBytes(path, 1<<20); err == nil && bytes.Contains(b, q) {
			return true
		}
	}
	return false
}

// tailBytes returns the last n bytes of a file; cut tells that it is longer.
func tailBytes(path string, n int64) (b []byte, cut bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	off := max(st.Size()-n, 0)
	b = make([]byte, st.Size()-off)
	if _, err := f.ReadAt(b, off); err != nil && err != io.EOF {
		return nil, false, err
	}
	return b, off > 0, nil
}

// claudeTail reads the newest transcript event that tells what the session does.
func claudeTail(lines [][]byte) (t tailState, ok bool) {
	for _, line := range lines {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				StopReason string `json:"stop_reason"`
				Content    json.RawMessage
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "assistant":
			var blocks []struct{ Type, Name string }
			_ = json.Unmarshal(e.Message.Content, &blocks)
			if n := len(blocks); n > 0 && blocks[n-1].Type == "tool_use" {
				return tailState{activity: ActTool, tool: blocks[n-1].Name}, true
			}
			return tailState{activity: ActModel}, true
		case "user", "api-request":
			return tailState{activity: ActModel}, true
		}
	}
	return tailState{}, false
}

func (l *Live) codex(ctx context.Context, seen map[string]bool) []Session {
	if time.Since(l.codexAt) > 5*time.Second {
		open := l.CodexOpen
		if open == nil {
			open = codexOpenFiles(filepath.Join(CodexHome(l.Home), "sessions"))
		}
		l.codexOpen, l.codexAt = open(ctx), time.Now()
	}
	var out []Session
	for _, path := range l.codexOpen {
		h, ok := l.heads[path]
		if !ok {
			if h, ok = readCodexHead(path); !ok {
				continue
			}
			l.heads[path] = h
		}
		seen[path] = true
		s := Session{Source: "codex", ID: h.id, Cwd: h.cwd, Started: h.started, State: "paused"}
		if t, ok := l.tail(path, tailLines, codexTail); ok {
			s.Last = t.mod
			if t.working {
				s.State, s.Activity, s.Tool = "working", t.activity, t.tool
			}
		}
		out = append(out, s)
	}
	return out
}

// codexOpenFiles asks lsof which rollouts codex processes hold open: Codex
// keeps a loaded thread's file open and has no session registry.
func codexOpenFiles(dir string) func(ctx context.Context) []string {
	return func(ctx context.Context) []string {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		// lsof exits 1 when no codex process runs; the output is still right.
		b, _ := exec.CommandContext(ctx, "/usr/sbin/lsof", "-w", "-n", "-P", "-c", "codex", "-Fn").Output()
		return parseLsof(b, dir)
	}
}

func parseLsof(b []byte, dir string) []string {
	var out []string
	have := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		p, ok := strings.CutPrefix(line, "n")
		if ok && strings.HasPrefix(p, dir+"/") && strings.HasSuffix(p, ".jsonl") && !have[p] {
			have[p] = true
			out = append(out, p)
		}
	}
	return out
}

// readCodexHead reads the session_meta line that opens a rollout.
func readCodexHead(path string) (codexHead, bool) {
	f, err := os.Open(path)
	if err != nil {
		return codexHead{}, false
	}
	defer f.Close()
	var e struct {
		Type    string `json:"type"`
		Payload struct {
			ID        string `json:"id"`
			Cwd       string `json:"cwd"`
			Timestamp string `json:"timestamp"`
		} `json:"payload"`
	}
	if json.NewDecoder(io.LimitReader(f, 4<<20)).Decode(&e) != nil || e.Type != "session_meta" || e.Payload.ID == "" {
		return codexHead{}, false
	}
	return codexHead{id: e.Payload.ID, cwd: e.Payload.Cwd, started: msTime(parseTime(e.Payload.Timestamp))}, true
}

// codexTail reads the newest rollout event that tells whether a turn runs.
func codexTail(lines [][]byte) (t tailState, ok bool) {
	for _, line := range lines {
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type      string `json:"type"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Type == "turn_aborted" {
			return tailState{}, true
		}
		switch e.Payload.Type {
		case "task_complete", "turn_aborted":
			return tailState{}, true
		case "function_call", "custom_tool_call":
			name := e.Payload.Name
			if e.Payload.Namespace != "" {
				name = e.Payload.Namespace + "__" + name
			}
			return tailState{working: true, activity: ActTool, tool: name}, true
		case "task_started", "function_call_output", "custom_tool_call_output", "reasoning", "message":
			return tailState{working: true, activity: ActModel}, true
		}
	}
	return tailState{}, false
}

func (l *Live) qwen(seen map[string]bool) []Session {
	files, _ := filepath.Glob(filepath.Join(l.Home, ".qwen", "projects", "*", "chats", "*.jsonl"))
	var out []Session
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil || time.Since(st.ModTime()) > qwenRecent {
			continue
		}
		seen[f] = true
		out = append(out, Session{Source: "qwen", ID: strings.TrimSuffix(filepath.Base(f), ".jsonl"),
			State: "working", Last: st.ModTime(), Guessed: true})
	}
	return out
}

// tail parses the end of a transcript, again only when the file changed.
func (l *Live) tail(path string, read func(string, int64) ([][]byte, error), parse func([][]byte) (tailState, bool)) (tailState, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return tailState{}, false
	}
	if t, ok := l.tails[path]; ok && t.size == st.Size() && t.mod.Equal(st.ModTime()) {
		return t, true
	}
	var t tailState
	// One tool output can be megabytes: widen the window until an event decides.
	for _, n := range []int64{64 << 10, 1 << 20, 8 << 20} {
		lines, err := read(path, n)
		if err != nil {
			return tailState{}, false
		}
		var ok bool
		if t, ok = parse(lines); ok || n >= st.Size() {
			break
		}
	}
	t.size, t.mod = st.Size(), st.ModTime()
	l.tails[path] = t
	return t, true
}

// tailLines returns the complete lines in the last n bytes, newest first.
// A line still being written has no newline yet and is left out.
func tailLines(path string, n int64) ([][]byte, error) {
	b, cut, err := tailBytes(path, n)
	if err != nil {
		return nil, err
	}
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return nil, nil
	}
	b = b[:end]
	if cut {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil, nil // one line longer than the window
		}
		b = b[i+1:]
	}
	lines := bytes.Split(b, []byte{'\n'})
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines, nil
}

// procAlive reports whether pid runs and is the process that started at
// procStart (ps lstart format), not a later one that reused the pid.
func procAlive(pid int, procStart string) bool {
	if pid <= 0 {
		return false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid || exiting(kp.Proc.P_flag, kp.Proc.P_stat) {
		return false
	}
	want, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(strings.Fields(procStart), " "))
	if err != nil {
		return true // shortcut: an unknown procStart format trusts the pid alone; recheck if Claude changes it
	}
	// procStart is wall time in Claude's own time zone (often UTC), so the
	// clocks may differ by a zone offset: a multiple of 15 minutes, at most 14 h.
	d := time.Unix(kp.Proc.P_starttime.Sec, 0).UTC().Sub(want).Abs()
	r := d % (15 * time.Minute)
	return d <= 14*time.Hour+2*time.Second && (r <= 2*time.Second || r >= 15*time.Minute-2*time.Second)
}

// exiting reports a process that is a zombie or stuck in exit (ps state E):
// a closed terminal can leave Claude like that for weeks.
func exiting(flag int32, stat int8) bool {
	const pWexit, sZomb = 0x2000, 5 // P_WEXIT and SZOMB from <sys/proc.h>
	return flag&pWexit != 0 || stat == sZomb
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

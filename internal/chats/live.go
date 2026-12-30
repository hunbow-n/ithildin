package chats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Session is an agent session running now. It never holds message text;
// Ask carries raw tool arguments that the daemon masks and shortens.
type Session struct {
	Source     string           `json:"source"`            // claude | codex | qwen | dsh
	ID         string           `json:"id"`                // the agent's own session id
	Key        string           `json:"key"`               // "<source>:<id>": stable from the start, before the archive has the thread
	Profile    string           `json:"profile,omitempty"` // Ithildin Claude profile; empty for ~/.claude
	PID        int              `json:"pid,omitempty"`
	Host       string           `json:"host,omitempty"` // app the session runs under: "IntelliJ IDEA", "Terminal", "tmux"
	Cwd        string           `json:"cwd,omitempty"`
	Project    string           `json:"project,omitempty"`
	ProjectKey string           `json:"-"`
	Title      string           `json:"title,omitempty"`
	Thread     int64            `json:"thread,omitempty"` // archive id; 0 until the next sync imports it
	State      string           `json:"state"`            // working | waiting | paused
	Activity   string           `json:"activity,omitempty"`
	Tool       string           `json:"tool,omitempty"`     // agent-facing tool name while a tool runs
	Approval   string           `json:"approval,omitempty"` // pending approval id in Ithildin
	Request    *PendingApproval `json:"request,omitempty"`  // what the pending approval asks for
	Started    time.Time        `json:"started,omitzero"`
	Last       time.Time        `json:"last"`
	Guessed    bool             `json:"guessed,omitempty"` // no process check: alive because the file changed recently
	// Transcript is the Claude transcript path; only the daemon reads it.
	Transcript string `json:"-"`
	Name       string `json:"-"`               // the engine's session name: Ithildin names the sessions it starts
	Agent      string `json:"agent,omitempty"` // Ithildin agent of a session started through Ithildin

	// WaitingFor tells what the agent waits for, when the source shows it:
	// permission or question with activity user, input when paused.
	WaitingFor string    `json:"waiting_for,omitempty"`
	Ask        *ToolAsk  `json:"ask,omitempty"`        // with waiting_for permission: the tool to allow
	StateSince time.Time `json:"state_since,omitzero"` // when the session entered its state, activity and waiting_for
}

// ToolAsk is the tool call an agent asks the user to allow.
type ToolAsk struct {
	Tool string `json:"tool"`
	Args string `json:"args,omitempty"` // raw JSON here; the daemon masks secrets and personal data, then shortens it
}

// PendingApproval is the Ithildin approval a session waits for.
type PendingApproval struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"` // name of the Ithildin token that made the call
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

// What a session waits for.
const (
	WaitPermission = "permission" // the agent asks to allow a tool call
	WaitQuestion   = "question"   // the agent asks the user a question
	WaitInput      = "input"      // the turn is over; the agent waits for the next task
)

// askArgsMax caps the raw arguments kept for Ask: the daemon masks them and
// keeps far fewer, so a cut this far out cannot split what it shows.
const askArgsMax = 8 << 10

// qwenRecent is how long a Qwen chat counts as running after its last write:
// Qwen leaves no trace of its process.
const qwenRecent = 2 * time.Minute

// Live finds running sessions from the agents' session registries and open
// transcript files, and reads only the tails of those transcripts.
type Live struct {
	Home              string
	ClaudeProfilesDir string
	Store             *Store           // titles and archive ids; may be nil
	Resolver          *ProjectResolver // canonical project key resolver; nil creates one for Home
	// CodexOpen maps Codex transcripts a codex process holds open to its
	// pid; nil uses lsof.
	CodexOpen func(ctx context.Context) map[string]int
	// DSHOpen maps the session.lock files of the given ones that a process
	// holds open to its pid; nil uses lsof.
	DSHOpen func(ctx context.Context, locks []string) map[string]int
	// Wake asks for an archive sync soon; it must not block. Sessions calls
	// it when a session not yet archived has a new write, so a fresh session
	// gets its thread and title without waiting for the periodic sync.
	Wake func()

	mu        sync.Mutex
	tails     map[string]tailState
	heads     map[string]codexHead
	codexAt   time.Time
	codexOpen map[string]int
	dshAt     time.Time
	dshOpen   map[string]int
	regs      map[string]claudeReg // Claude registry file -> its last readable content
	since     map[string]since
	woke      map[string]time.Time // key -> Last of the session when Wake was asked for it
}

// since remembers when a session entered its state, so StateSince holds
// while the state stays.
type since struct {
	key string
	at  time.Time
}

type tailState struct {
	size     int64
	mod      time.Time
	working  bool // Codex, dsh: a turn is in progress
	waiting  bool // dsh: the agent asks the user
	activity string
	tool     string
	args     string    // Claude: raw input of the newest tool_use, capped at askArgsMax
	at       time.Time // when the event that decided the state was written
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
		l.tails, l.heads, l.since, l.woke = map[string]tailState{}, map[string]codexHead{}, map[string]since{}, map[string]time.Time{}
	}
	if l.regs == nil {
		l.regs = map[string]claudeReg{}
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
	for path := range l.regs {
		if !seen[path] {
			delete(l.regs, path)
		}
	}
	resolver := l.Resolver
	if resolver == nil {
		resolver = NewProjectResolver(l.Home, nil)
	}
	keys := map[string]bool{}
	wake := false
	for i := range out {
		s := &out[i]
		s.Key = s.Source + ":" + s.ID
		l.describe(ctx, s, resolver)
		l.settle(s)
		keys[s.Key] = true
		// A Claude session has nothing to import until its first message
		// creates the transcript. Once per write: repeated reads of an
		// unchanged session, or one whose file has no messages, ask nothing.
		//
		// shortcut: a Codex copy of a Claude session is archived as the
		// Claude thread, so its every write asks for a cheap sync that binds
		// nothing; map it to its Claude thread if that load ever shows.
		if s.Thread == 0 && (s.Source != "claude" || s.Transcript != "") && !l.woke[s.Key].Equal(s.Last) {
			l.woke[s.Key] = s.Last
			wake = true
		}
	}
	for k := range l.since {
		if !keys[k] {
			delete(l.since, k)
		}
	}
	for k := range l.woke {
		if !keys[k] {
			delete(l.woke, k)
		}
	}
	if wake && l.Wake != nil {
		l.Wake()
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

// describe adds the archive's title, project, canonical project key and id.
func (l *Live) describe(ctx context.Context, s *Session, resolver *ProjectResolver) {
	if l.Store != nil {
		if t, err := l.Store.FindThread(ctx, s.Source+":"+s.ID); err == nil {
			s.Thread, s.Title, s.Project, s.ProjectKey = t.ID, t.Title, t.Project, t.ProjectKey
			if s.Cwd == "" {
				s.Cwd = t.Cwd
			}
		}
	}
	if (s.ProjectKey == "" || s.ProjectKey == "(none)") && s.Cwd != "" && resolver != nil {
		key, name := resolver.Resolve(s.Cwd)
		if key != "(none)" {
			s.ProjectKey = key
			if s.Project == "" {
				s.Project = name
			}
		}
	}
	if s.ProjectKey == "(none)" {
		s.ProjectKey = ""
	}
	if s.Project == "" && s.Cwd != "" {
		s.Project = filepath.Base(s.Cwd)
	}
}

// settle marks a paused session as waiting for input and keeps StateSince
// while state, activity and waiting_for stay the same. A new state starts at
// the time its source gives, or at the last write.
//
// shortcut: a change and its return between two polls is not seen; read the
// sources' transition times if clients poll rarely.
func (l *Live) settle(s *Session) {
	if s.State == "paused" && s.WaitingFor == "" {
		s.WaitingFor = WaitInput
	}
	k, key := s.Source+":"+s.ID, s.State+"/"+s.Activity+"/"+s.WaitingFor
	if p, ok := l.since[k]; ok && p.key == key {
		s.StateSince = p.at
		return
	}
	if s.StateSince.IsZero() {
		s.StateSince = s.Last
	}
	l.since[k] = since{key, s.StateSince}
}

// claudeReg is ~/.claude/sessions/<pid>.json, written by each running
// Claude Code process.
type claudeReg struct {
	PID             int    `json:"pid"`
	SessionID       string `json:"sessionId"`
	Cwd             string `json:"cwd"`
	Status          string `json:"status"`     // busy | idle | waiting
	WaitingFor      string `json:"waitingFor"` // with waiting: "permission prompt", "input needed", …
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
	StartedAt       int64  `json:"startedAt"`
	ProcStart       string `json:"procStart"`
	Name            string `json:"name"`
}

func (l *Live) claude(profile, configDir string, seen map[string]bool) []Session {
	files, _ := filepath.Glob(filepath.Join(configDir, "sessions", "*.json"))
	var out []Session
	for _, f := range files {
		b, err := os.ReadFile(f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var r claudeReg
		if err != nil || json.Unmarshal(b, &r) != nil {
			// Claude rewrites the file in place, so a read can catch it
			// empty or half written: keep what it said before (#276).
			prev, ok := l.regs[f]
			if !ok {
				continue
			}
			r = prev
		}
		if r.SessionID == "" || !procAlive(r.PID, r.ProcStart) {
			continue // a crashed process leaves its file behind
		}
		seen[f] = true
		l.regs[f] = r
		s := Session{Source: "claude", ID: r.SessionID, Profile: profile, PID: r.PID, Host: procHost(r.PID), Cwd: r.Cwd, Name: r.Name,
			Started: msTime(r.StartedAt), Last: msTime(r.StatusUpdatedAt), StateSince: msTime(r.StatusUpdatedAt)}
		switch r.Status {
		case "busy":
			s.State = "working"
		case "waiting":
			s.State, s.Activity = "waiting", ActUser
		default:
			s.State = "paused"
		}
		if path := ClaudeTranscript(configDir, r.SessionID); path != "" {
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
				if s.State == "working" && t.at.After(s.StateSince) {
					s.StateSince = t.at
				}
			}
		}
		if s.State == "waiting" {
			l.claudeWaiting(&s, r.WaitingFor, seen)
		}
		out = append(out, s)
	}
	return out
}

// claudeWaiting tells a permission prompt from a question. Claude Code
// writes the reason to its registry (2.1.323: "permission prompt" for tool
// prompts, "input needed" for AskUserQuestion and MCP input); without it the
// newest tool call decides. While the session runs a subagent, the subagent
// asks in its own transcript, so the newest written one names the tool.
//
// shortcut: of parallel calls only the newest tool_use is seen; a prompt for
// an earlier one in the same batch shows no ask.
func (l *Live) claudeWaiting(s *Session, reason string, seen map[string]bool) {
	var t tailState
	if s.Transcript != "" {
		t, _ = l.tail(s.Transcript, tailLines, claudeTail)
	}
	if t.tool == "Agent" || t.tool == "Task" {
		// The session waits on a subagent: the newest written subagent asks.
		subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(s.Transcript, ".jsonl"), "subagents", "agent-*.jsonl"))
		path, mod := "", time.Time{}
		for _, p := range subs {
			if st, err := os.Stat(p); err == nil && st.ModTime().After(mod) {
				path, mod = p, st.ModTime()
			}
		}
		if path != "" {
			seen[path] = true
			t, _ = l.tail(path, tailLines, claudeTail)
		}
	}
	switch {
	case reason == "permission prompt" || reason == "sandbox request" || reason == "worker request":
		s.WaitingFor = WaitPermission
	case reason == "input needed" || reason == "" && t.tool == "AskUserQuestion":
		s.WaitingFor = WaitQuestion
	case reason == "" && t.tool != "":
		s.WaitingFor = WaitPermission
	}
	if s.WaitingFor == WaitPermission && t.tool != "" {
		s.Ask = &ToolAsk{Tool: t.tool, Args: t.args}
	}
}

// ClaudeState reads the status a running Claude Code process writes for
// itself: idle, busy or waiting, and with waiting the reason Claude gives.
func ClaudeState(configDir string, pid int) (status, waitingFor string, err error) {
	b, err := os.ReadFile(filepath.Join(configDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return "", "", err
	}
	var r claudeReg
	if err := json.Unmarshal(b, &r); err != nil {
		return "", "", err
	}
	return r.Status, r.WaitingFor, nil
}

// ClaudeTranscript is the transcript of a Claude Code session, "" if none.
func ClaudeTranscript(configDir, id string) string {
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
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Message   struct {
				StopReason string `json:"stop_reason"`
				Content    json.RawMessage
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		at := msTime(parseTime(e.Timestamp))
		switch e.Type {
		case "assistant":
			var blocks []struct {
				Type, Name string
				Input      json.RawMessage
			}
			_ = json.Unmarshal(e.Message.Content, &blocks)
			if n := len(blocks); n > 0 && blocks[n-1].Type == "tool_use" {
				return tailState{activity: ActTool, tool: blocks[n-1].Name, args: capArgs(blocks[n-1].Input), at: at}, true
			}
			return tailState{activity: ActModel, at: at}, true
		case "user", "api-request":
			return tailState{activity: ActModel, at: at}, true
		}
	}
	return tailState{}, false
}

// capArgs keeps the first askArgsMax bytes of raw arguments, cut at a rune.
func capArgs(b json.RawMessage) string {
	if len(b) <= askArgsMax {
		return string(b)
	}
	cut := askArgsMax
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + "…"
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
	for path, pid := range l.codexOpen {
		h, ok := l.heads[path]
		if !ok {
			if h, ok = readCodexHead(path); !ok {
				continue
			}
			l.heads[path] = h
		}
		seen[path] = true
		s := Session{Source: "codex", ID: h.id, PID: pid, Host: procHost(pid), Cwd: h.cwd, Started: h.started, State: "paused"}
		if t, ok := l.tail(path, tailLines, codexTail); ok {
			s.Last, s.StateSince = t.mod, t.at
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
func codexOpenFiles(dir string) func(ctx context.Context) map[string]int {
	return func(ctx context.Context) map[string]int {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		// lsof exits 1 when no codex process runs; the output is still right.
		b, _ := exec.CommandContext(ctx, "/usr/sbin/lsof", "-w", "-n", "-P", "-c", "codex", "-Fpn").Output()
		return parseLsof(b, func(p string) bool { return strings.HasPrefix(p, dir+"/") && strings.HasSuffix(p, ".jsonl") })
	}
}

// parseLsof maps the files lsof -Fpn lists that keep match to the pid of
// the first process holding each.
func parseLsof(b []byte, keep func(string) bool) map[string]int {
	out := map[string]int{}
	pid := 0
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "p"); ok {
			pid, _ = strconv.Atoi(v)
		} else if p, ok := strings.CutPrefix(line, "n"); ok && keep(p) {
			if _, have := out[p]; !have {
				out[p] = pid
			}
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
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Payload   struct {
				Type      string `json:"type"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		at := msTime(parseTime(e.Timestamp))
		if e.Type == "turn_aborted" {
			return tailState{at: at}, true
		}
		switch e.Payload.Type {
		case "task_complete", "turn_aborted":
			return tailState{at: at}, true
		case "function_call", "custom_tool_call":
			name := e.Payload.Name
			if e.Payload.Namespace != "" {
				name = e.Payload.Namespace + "__" + name
			}
			return tailState{working: true, activity: ActTool, tool: name, at: at}, true
		case "task_started", "function_call_output", "custom_tool_call_output", "reasoning", "message":
			return tailState{working: true, activity: ActModel, at: at}, true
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

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

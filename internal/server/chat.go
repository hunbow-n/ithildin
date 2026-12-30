package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/builtin"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// chatEngine marks the records of native chats in the vault.
const chatEngine = "claude-chat"

const (
	chatStarting = "starting"
	chatRunning  = "running"
	chatStopped  = "stopped"
	chatFailed   = "failed"

	// A stopped or failed chat unchanged this long is forgotten with its token.
	chatRetention = 30 * 24 * time.Hour
	// chatInputMax bounds one message from the app.
	chatInputMax = 1 << 20
)

// chatTimeout bounds the checks and the start of a chat's process.
var chatTimeout = 2 * time.Minute

var threadRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// chatManager runs the owner's native chats: at most one process per
// record and per Claude thread. docs/OFFICE.md → Native chat.
type chatManager struct {
	mu      sync.Mutex
	runs    map[string]*chatRun // record id → its running process
	busy    map[string]bool     // record ids and profile+thread keys with a start or stop in flight
	closing bool                // the daemon stops: nothing new starts
}

type chatRun struct {
	id     string
	thread string // profile + "\x00" + Claude session id
	chat   *agents.ClaudeChat
	log    *chatLog
	stop   bool          // Stop asked for the end
	rec    vault.Session // as the run started
}

func threadKey(profile, thread string) string { return profile + "\x00" + thread }

// claim marks keys busy, or none if one already is.
func (m *chatManager) claim(keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return errors.New("Ithildin is stopping")
	}
	if m.busy == nil {
		m.busy = map[string]bool{}
	}
	for _, k := range keys {
		if m.busy[k] {
			return errors.New("another start or stop of this chat or thread is in progress")
		}
	}
	for _, k := range keys {
		m.busy[k] = true
	}
	return nil
}

func (m *chatManager) release(keys ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.busy, k)
	}
}

// add registers a started run, or refuses once the daemon stops.
func (m *chatManager) add(r *chatRun) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return false
	}
	if m.runs == nil {
		m.runs = map[string]*chatRun{}
	}
	m.runs[r.id] = r
	return true
}

func (m *chatManager) run(id string) *chatRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runs[id]
}

// runningThread reports whether a process of this daemon writes the thread.
func (m *chatManager) runningThread(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.thread == key {
			return true
		}
	}
	return false
}

type chatStartArgs struct {
	Dir        string   `json:"dir"`
	AddDirs    []string `json:"add_dirs"`
	Mode       string   `json:"mode"`
	Restricted bool     `json:"restricted"`
	Protected  bool     `json:"protected"`
	Model      string   `json:"model"`
	Effort     string   `json:"effort"`
	Profile    *string  `json:"profile"` // nil: the active profile; "": ~/.claude
	Thread     string   `json:"thread"`  // a Claude session id to continue; empty starts a new thread
}

// chatParent is the agent whose token the Claude of the profile uses for
// Ithildin: the chat's token is its child, so the chat reaches what that
// Claude does and no more.
func (d *Daemon) chatParent(profile string) (vault.Agent, error) {
	var a agents.Agent
	if profile != "" {
		a = d.claudeProfileIntegration(profile)
	} else {
		var err error
		if a, err = d.agentEnv().Get("claude"); err != nil {
			return vault.Agent{}, err
		}
	}
	st := a.Status()
	if !st.MCP || st.MCPToken == "" {
		return vault.Agent{}, errors.New("Claude Code of this profile is not connected to Ithildin; turn on the Claude integration first")
	}
	p, err := d.Store.Authenticate(st.MCPToken)
	if err != nil {
		return vault.Agent{}, errors.New("the Ithildin token of Claude Code of this profile is no longer valid; turn the Claude integration off and on")
	}
	return p, nil
}

// startChat records a new chat and starts its process.
func (d *Daemon) startChat(ctx context.Context, in chatStartArgs) (vault.Session, error) {
	profile := ""
	if in.Profile != nil {
		profile = *in.Profile
	} else if name, ok := d.activeClaudeProfile(); ok {
		profile = name
	}
	if profile != "" {
		if _, ok := d.Store.Snapshot().ClaudeProfiles[profile]; !ok {
			return vault.Session{}, fmt.Errorf("no Claude profile %q", profile)
		}
	}
	if in.Mode == "" {
		in.Mode = "default"
	}
	for _, v := range []string{in.Mode, in.Model, in.Effort} {
		if strings.HasPrefix(v, "-") {
			return vault.Session{}, fmt.Errorf("%q is not a mode, model or effort", v)
		}
	}
	resume := in.Thread != ""
	if resume && !threadRe.MatchString(in.Thread) {
		return vault.Session{}, errors.New("thread must be a Claude session id")
	}
	if !resume {
		in.Thread = newUUID()
	}
	// The process runs in resolved folders, so a symlink swapped later cannot move it.
	dir, err := realDir(in.Dir)
	if err != nil {
		return vault.Session{}, err
	}
	addDirs := make([]string, len(in.AddDirs))
	for i, a := range in.AddDirs {
		if addDirs[i], err = realDir(a); err != nil {
			return vault.Session{}, err
		}
	}
	parent, err := d.chatParent(profile)
	if err != nil {
		return vault.Session{}, err
	}
	now := time.Now().UTC()
	rec := vault.Session{ID: randomChatID(), Owner: parent.ID, Engine: chatEngine, EngineID: in.Thread, Profile: profile,
		Protected: in.Protected, Mode: in.Mode, Restricted: in.Restricted, Dir: dir, AddDirs: addDirs, Model: in.Model, Effort: in.Effort,
		State: chatStarting, Created: now, Updated: now}
	key := threadKey(profile, in.Thread)
	if err := d.chat.claim(rec.ID, key); err != nil {
		return vault.Session{}, err
	}
	defer d.chat.release(rec.ID, key)
	if resume {
		if err := d.threadFree(ctx, profile, in.Thread); err != nil {
			return vault.Session{}, err
		}
	}
	var gone []vault.Session
	var revoked []string
	err = d.Store.Update(func(st *vault.State) error {
		a, tok, err := st.AddChild(parent.ID, "chat-"+rec.ID, parent.Scopes, nil, nil, 0)
		if err != nil {
			return err
		}
		rec.Agent, rec.Token = a.ID, tok
		gone, revoked = pruneChats(st, now)
		st.Chats = append(st.Chats, rec)
		return nil
	})
	if err != nil {
		return vault.Session{}, err
	}
	d.forgetChats(gone, revoked)
	out, err := d.runChat(ctx, rec, resume)
	if err != nil {
		// No turn ran: the record and its token would only linger.
		d.dropChat(rec)
	}
	return out, err
}

// dropChat removes a chat that never ran and revokes its token.
func (d *Daemon) dropChat(rec vault.Session) {
	var revoked []string
	_ = d.Store.Update(func(st *vault.State) error {
		st.Chats = slices.DeleteFunc(st.Chats, func(r vault.Session) bool { return r.ID == rec.ID })
		revoked = st.RevokeAgent(rec.Agent)
		return nil
	})
	d.forgetChats([]vault.Session{rec}, revoked)
}

// resumeChat starts the process of a stopped chat again, on its thread.
func (d *Daemon) resumeChat(ctx context.Context, id string) (vault.Session, error) {
	rec, ok := d.chatRecord(id)
	if !ok {
		return vault.Session{}, fmt.Errorf("no chat %q", id)
	}
	key := threadKey(rec.Profile, rec.EngineID)
	if err := d.chat.claim(id, key); err != nil {
		return vault.Session{}, err
	}
	defer d.chat.release(id, key)
	if run := d.chat.run(id); run != nil {
		select {
		case <-run.chat.Done(): // ending: wait until its end is recorded
			<-run.log.endedCh()
		default:
			return rec, nil // running already: nothing to resume
		}
	}
	if _, ok := d.Store.ActiveAgent(rec.Agent); !ok {
		return vault.Session{}, fmt.Errorf("the token of chat %q was revoked or expired", id)
	}
	if err := d.threadFree(ctx, rec.Profile, rec.EngineID); err != nil {
		return vault.Session{}, err
	}
	rec, err := d.updateChat(id, func(r *vault.Session) { r.State, r.Error = chatStarting, "" })
	if err != nil {
		return vault.Session{}, err
	}
	return d.runChat(ctx, rec, true)
}

// threadFree refuses a thread that a process writes already: Claude does
// not stop a second writer, and the transcript would fork.
func (d *Daemon) threadFree(ctx context.Context, profile, thread string) error {
	if d.chat.runningThread(threadKey(profile, thread)) {
		return errors.New("this thread is open in another Ithildin chat")
	}
	if d.Live == nil {
		return errors.New("Ithildin cannot see running sessions while the chat archive is off, so it does not continue a thread")
	}
	for _, s := range d.Live.Sessions(ctx) {
		if s.Source != "claude" || s.ID != thread || s.Profile != profile {
			continue
		}
		where := s.Host
		if where == "" {
			where = "another process"
		}
		if s.PID > 0 {
			where += " (pid " + strconv.Itoa(s.PID) + ")"
		}
		return fmt.Errorf("this thread is open in %s; continue it there or close it first", where)
	}
	return nil
}

// runChat starts the process of rec, which must be claimed, and records
// the outcome.
func (d *Daemon) runChat(ctx context.Context, rec vault.Session, resume bool) (vault.Session, error) {
	run := &chatRun{id: rec.ID, thread: threadKey(rec.Profile, rec.EngineID), rec: rec, log: newChatLog(d.redactSecrets, d.safeCut)}
	var route func(context.Context) error
	if rec.Protected {
		// An allow continues the chat's work: it passes the route check (#151).
		route = func(ctx context.Context) error { return d.claude.CheckRoute(ctx, rec) }
	}
	h := agents.ChatHandler{Event: func(line json.RawMessage) { run.log.add(line) }, Permission: func(ctx context.Context, p agents.ChatPermission) (json.RawMessage, error) {
		a, ok := d.Store.ActiveAgent(rec.Agent)
		if !ok {
			return nil, errors.New("the chat's Ithildin token was revoked")
		}
		return builtin.DecidePrompt(ctx, d.Hub, a, "claude:"+rec.EngineID, "claude", builtin.Prompt{Run: rec.EngineID, Tool: p.Tool, Input: p.Input}, route)
	}}
	cctx, cancel := context.WithTimeout(ctx, chatTimeout)
	defer cancel()
	chat, err := d.claude.Chat(cctx, rec, rec.EngineID, resume, h)
	if err != nil {
		_ = d.claude.ForgetChat(rec)
		if _, uerr := d.updateChat(rec.ID, func(r *vault.Session) { r.State, r.Error = chatFailed, err.Error() }); uerr != nil {
			return vault.Session{}, uerr
		}
		return vault.Session{}, err
	}
	run.chat = chat
	if !d.chat.add(run) {
		_ = chat.Close()
		return vault.Session{}, errors.New("Ithildin is stopping")
	}
	go d.watchChat(run, rec)
	rec, err = d.updateChat(rec.ID, func(r *vault.Session) { r.State, r.Error = chatRunning, "" })
	return rec, err
}

// watchChat records the end of a chat's process.
func (d *Daemon) watchChat(run *chatRun, rec vault.Session) {
	<-run.chat.Done()
	d.chat.mu.Lock()
	closing := d.chat.closing
	stopped := run.stop || closing
	d.chat.mu.Unlock()
	_ = d.claude.ForgetChat(rec)
	state, msg := chatStopped, ""
	if err := run.chat.Err(); err != nil && !stopped {
		state, msg = chatFailed, err.Error()
	}
	if closing {
		msg = "Ithildin stopped; continue the chat explicitly"
	}
	// Recorded before the run leaves the table: a resume waits for it, so
	// this end cannot overwrite the next run's state.
	_, _ = d.updateChat(run.id, func(r *vault.Session) { r.State, r.Error = state, msg })
	ev := map[string]any{"type": "chat_ended", "state": state}
	if msg != "" {
		ev["error"] = msg
	}
	run.log.end(ev)
	d.chat.mu.Lock()
	if d.chat.runs[run.id] == run {
		delete(d.chat.runs, run.id)
	}
	d.chat.mu.Unlock()
	if d.syncWake != nil {
		d.wakeSync() // the archive gets the thread's last turns soon
	}
}

// stopChat ends a chat's process; the thread stays to continue.
func (d *Daemon) stopChat(id string) (vault.Session, error) {
	rec, ok := d.chatRecord(id)
	if !ok {
		return vault.Session{}, fmt.Errorf("no chat %q", id)
	}
	d.chat.mu.Lock()
	run := d.chat.runs[id]
	if run != nil {
		run.stop = true
	}
	d.chat.mu.Unlock()
	if run == nil {
		return rec, nil
	}
	_ = run.chat.Close()
	<-run.log.endedCh()
	rec, _ = d.chatRecord(id)
	return rec, nil
}

// closeChats ends every chat when the daemon stops: their stdin closes and
// a turn in flight is not repeated; the owner continues explicitly.
func (d *Daemon) closeChats() {
	d.chat.mu.Lock()
	d.chat.closing = true
	runs := make([]*chatRun, 0, len(d.chat.runs))
	for _, r := range d.chat.runs {
		runs = append(runs, r)
	}
	d.chat.mu.Unlock()
	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.chat.Close()
			<-r.log.endedCh()
		}()
	}
	wg.Wait()
}

// recoverChats runs at daemon start: no chat's process belongs to this
// daemon, so a running chat becomes stopped; old records are pruned.
func (d *Daemon) recoverChats() error {
	var gone []vault.Session
	var revoked []string
	err := d.Store.Update(func(st *vault.State) error {
		now := time.Now().UTC()
		for i := range st.Chats {
			if r := &st.Chats[i]; r.State == chatStarting || r.State == chatRunning {
				r.State, r.Error, r.Updated = chatStopped, "Ithildin stopped while the chat ran; continue it explicitly", now
			}
		}
		gone, revoked = pruneChats(st, now)
		return nil
	})
	if err == nil {
		d.forgetChats(gone, revoked)
	}
	return err
}

// pruneChats drops the chats unchanged for chatRetention and revokes their
// tokens; the thread stays in Claude and in the archive.
func pruneChats(st *vault.State, now time.Time) (gone []vault.Session, revoked []string) {
	for i := len(st.Chats) - 1; i >= 0; i-- {
		r := st.Chats[i]
		if r.State != chatStopped && r.State != chatFailed || now.Sub(r.Updated) < chatRetention {
			continue
		}
		revoked = append(revoked, st.RevokeAgent(r.Agent)...)
		gone = append(gone, r)
		st.Chats = slices.Delete(st.Chats, i, i+1)
	}
	return gone, revoked
}

func (d *Daemon) forgetChats(gone []vault.Session, revoked []string) {
	if len(revoked) > 0 {
		d.Hub.Approvals.DenyAgents(revoked)
	}
	for _, r := range gone {
		_ = d.claude.Forget(r)
	}
}

func (d *Daemon) chatRecord(id string) (vault.Session, bool) {
	var out vault.Session
	ok := false
	d.Store.View(func(st *vault.State) {
		if i := slices.IndexFunc(st.Chats, func(r vault.Session) bool { return r.ID == id }); i >= 0 {
			out, ok = st.Chats[i], true
		}
	})
	return out, ok
}

func (d *Daemon) updateChat(id string, fn func(*vault.Session)) (vault.Session, error) {
	var out vault.Session
	err := d.Store.Update(func(st *vault.State) error {
		i := slices.IndexFunc(st.Chats, func(r vault.Session) bool { return r.ID == id })
		if i < 0 {
			return fmt.Errorf("no chat %q", id)
		}
		fn(&st.Chats[i])
		st.Chats[i].Updated = time.Now().UTC()
		out = st.Chats[i]
		return nil
	})
	return out, err
}

// chatView is a chat as the app gets it: never its token.
func (d *Daemon) chatView(r vault.Session) map[string]any {
	out := map[string]any{"id": r.ID, "thread": r.EngineID, "profile": r.Profile, "state": r.State, "dir": r.Dir,
		"add_dirs": r.AddDirs, "mode": r.Mode, "restricted": r.Restricted, "protected": r.Protected, "model": r.Model,
		"effort": r.Effort, "created": r.Created, "updated": r.Updated}
	if a, ok := d.Store.ActiveAgent(r.Agent); ok {
		out["agent"] = a.Name
	}
	if r.Error != "" {
		out["error"] = r.Error
	}
	if run := d.chat.run(r.ID); run != nil {
		out["busy"] = run.chat.Busy()
	}
	return out
}

func (d *Daemon) safeCut(s string) int {
	if m := d.secretMasker.Load(); m != nil {
		return m.SafeCut(s)
	}
	return len(s)
}

func (d *Daemon) chatRoutes(h func(string, func(http.ResponseWriter, *http.Request))) {
	h("GET /api/chat", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		for _, rec := range d.Store.Snapshot().Chats {
			out = append(out, d.chatView(rec))
		}
		writeJSON(w, 200, out)
	})
	h("POST /api/chat", func(w http.ResponseWriter, r *http.Request) {
		var in chatStartArgs
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		rec, err := d.startChat(r.Context(), in)
		if err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, 200, d.chatView(rec))
	})
	h("POST /api/chat/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		rec, err := d.resumeChat(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, 200, d.chatView(rec))
	})
	h("POST /api/chat/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		rec, err := d.stopChat(r.PathValue("id"))
		if err != nil {
			fail(w, 404, err)
			return
		}
		writeJSON(w, 200, d.chatView(rec))
	})
	h("POST /api/chat/{id}/input", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		run := d.chat.run(r.PathValue("id"))
		switch {
		case run == nil:
			fail(w, http.StatusConflict, errors.New("the chat is not running; resume it first"))
			return
		case strings.TrimSpace(in.Text) == "" || len(in.Text) > chatInputMax:
			fail(w, 400, fmt.Errorf("the message must be 1 byte to %d KB", chatInputMax>>10))
			return
		}
		if run.rec.Protected {
			// A turn sends requests: only while Tunlock holds the chat on its route.
			ctx, cancel := context.WithTimeout(r.Context(), chatTimeout)
			err := d.claude.CheckRoute(ctx, run.rec)
			cancel()
			if err != nil {
				fail(w, http.StatusConflict, fmt.Errorf("nothing was sent: %w", err))
				return
			}
		}
		if err := run.chat.Send(in.Text); err != nil {
			// After an unknown outcome the text may have reached Claude:
			// the app shows it and never sends it again on its own.
			code := http.StatusConflict
			if errors.Is(err, vault.ErrUnknownOutcome) {
				code = http.StatusBadGateway
			}
			fail(w, code, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("POST /api/chat/{id}/interrupt", func(w http.ResponseWriter, r *http.Request) {
		run := d.chat.run(r.PathValue("id"))
		if run == nil {
			fail(w, http.StatusConflict, errors.New("the chat is not running"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if err := run.chat.Interrupt(ctx); err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("GET /api/chat/{id}/stream", d.chatStream)
}

// chatStream sends the current run's events as server-sent events from
// after=N (or Last-Event-ID), each with its number as id. A client that
// asks for events no longer kept first gets chat_gap. The stream ends with
// the run, after chat_ended.
func (d *Daemon) chatStream(w http.ResponseWriter, r *http.Request) {
	run := d.chat.run(r.PathValue("id"))
	if run == nil {
		fail(w, http.StatusConflict, errors.New("the chat is not running"))
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, errors.New("streaming is not supported"))
		return
	}
	after := r.URL.Query().Get("after")
	if after == "" {
		after = r.Header.Get("Last-Event-ID")
	}
	n, _ := strconv.ParseInt(after, 10, 64)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	ping := time.NewTicker(eventPing)
	defer ping.Stop()
	for {
		evs, last, gap, ended, wake := run.log.since(n)
		if gap {
			if _, err := fmt.Fprint(w, "event: chat\ndata: {\"type\":\"chat_gap\"}\n\n"); err != nil {
				return
			}
		}
		for i, ev := range evs {
			if _, err := fmt.Fprintf(w, "event: chat\nid: %d\ndata: %s\n\n", last-int64(len(evs))+1+int64(i), ev); err != nil {
				return
			}
		}
		n = last
		fl.Flush()
		if ended {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

func realDir(d string) (string, error) {
	r, err := filepath.EvalSymlinks(d)
	if err != nil || !filepath.IsAbs(d) {
		return "", fmt.Errorf("folder %q must be an existing absolute path", d)
	}
	return r, nil
}

func randomChatID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// newUUID is a random (version 4) UUID, the form of a Claude session id.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// Package server runs the Ithildin daemon: the agent MCP endpoint, the
// masking proxy and the admin API used by the app and the CLI.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/builtin"
	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/mask"
	"github.com/hunbow-n/ithildin/internal/proxy"
	"github.com/hunbow-n/ithildin/internal/rules"
	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Daemon holds the running services.
type Daemon struct {
	Dir   string
	Store *vault.Store
	Hub   *hub.Hub
	Audit *hub.Audit
	// Control: the owner's Telegram control chat (approvals, questions).
	Control  *builtin.Control
	Tunlock  *tunlock.Reader
	Proxy    *proxy.Proxy
	Chats    *chats.Store
	Sync     *chats.Syncer
	Live     *chats.Live
	Resolver *chats.ProjectResolver
	Sessions *builtin.Sessions

	claude *agents.ClaudeEngine
	chat   chatManager

	syncWake     chan struct{} // a live session waits for its thread; holds one request
	table        *mask.Table
	masker       atomic.Pointer[mask.Masker]
	secretMasker atomic.Pointer[mask.Masker]
	admin        string
	start        time.Time

	claudeIntegrationMu sync.Mutex
	instructionsMu      sync.Mutex
	rememberMu          sync.Mutex // one ithil__remember edits the set at a time
	saveMu              sync.Mutex
	saveTimer           *time.Timer
	watch               sessionWatch
	scopesMu            sync.Mutex
	scopesSignal        chan struct{}
}

// Info is written to daemon.json so the CLI and the app can find the
// daemon.
type Info struct {
	Listen string `json:"listen"`
	PID    int    `json:"pid"`
}

func AdminTokenPath(dir string) string { return filepath.Join(dir, "admin.token") }
func InfoPath(dir string) string       { return filepath.Join(dir, "daemon.json") }

func ensureAdminToken(dir string) (string, error) {
	p := AdminTokenPath(dir)
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := "itha_" + hex.EncodeToString(b)
	return tok, os.WriteFile(p, []byte(tok), 0o600)
}

// New opens the vault and prepares services.
func New(dir string, keys vault.KeyStore) (*Daemon, error) {
	store, err := vault.Open(dir, keys)
	if err != nil {
		return nil, err
	}
	logDir := filepath.Join(dir, "logs")
	_ = os.MkdirAll(logDir, 0o700)
	audit, err := hub.OpenAudit(filepath.Join(dir, "audit.jsonl"))
	if err != nil {
		return nil, err
	}
	admin, err := ensureAdminToken(dir)
	if err != nil {
		return nil, err
	}
	if l := os.Getenv("ITHIL_LISTEN"); l != "" {
		_ = store.Update(func(st *vault.State) error { st.Settings.Listen = l; return nil })
	}
	if st := store.Snapshot(); st.Settings.TunlockGate != tunlock.NormPolicy(st.Settings.TunlockGate) {
		_ = store.Update(func(st *vault.State) error {
			st.Settings.TunlockGate = tunlock.NormPolicy(st.Settings.TunlockGate)
			return nil
		})
	}
	if !store.Snapshot().Settings.InstructionsDefaulted {
		// Shared rules are on for every agent by default. Nothing is written
		// while the set is empty; the first rule comes from the user.
		// A set the user already keeps stays with the switches they chose.
		set, _ := os.ReadFile(filepath.Join(dir, "instructions.md"))
		_ = store.Update(func(st *vault.State) error {
			if st.Settings.Instructions == nil {
				st.Settings.Instructions = map[string]bool{}
			}
			for _, name := range instructionAgents {
				if len(bytes.TrimSpace(set)) == 0 {
					st.Settings.Instructions[name] = true
				}
			}
			st.Settings.InstructionsDefaulted = true
			return nil
		})
	}
	st := store.Snapshot()
	d := &Daemon{Dir: dir, Store: store, Audit: audit, admin: admin, start: time.Now(),
		Tunlock: tunlock.NewReader(st.Settings.TunlockGate)}
	d.table = mask.NewTable()
	if len(st.Mask) > 0 {
		if err := json.Unmarshal(st.Mask, d.table); err != nil {
			slog.Warn("masking table damaged, starting empty", "err", err)
		}
	}
	d.table.OnChange = d.scheduleSave
	d.rebuildMasker()
	d.Hub = hub.New(store, audit, d.Tunlock, logDir)
	d.Hub.Redact = d.redactSecrets
	d.Audit.SetRedact(d.redactSecrets)
	d.Hub.Instructions = d.mcpInstructions
	home, _ := os.UserHomeDir()
	if h := os.Getenv("ITHIL_CHATS_HOME"); h != "" {
		home = h
	}
	d.Resolver = chats.NewProjectResolver(home, nil)
	d.Hub.AddBuiltin(&builtin.Ithil{Hub: d.Hub, Status: func(a vault.Agent) any { return d.boxStatusFor(a) },
		Instructions: d.instructionsForAgents, ProposeInstructions: d.proposeInstructions, Remember: d.remember,
		AgentApprovals: d.agentApprovals, Integrations: func() any { return d.agentIntegrations() },
		ResolveProjects: d.resolveProjects})
	tg := &builtin.Telegram{Store: store, DataDir: dir}
	d.Control = &builtin.Control{T: tg, Approvals: d.Hub.Approvals, Settings: func() vault.TelegramSettings {
		var t vault.TelegramSettings // read for every update: View, not a copy of the whole vault
		d.Store.View(func(st *vault.State) {
			if st.Settings.Telegram != nil {
				t = *st.Settings.Telegram
			}
		})
		return t
	}}
	tg.Control = d.Control
	d.Hub.AddBuiltin(tg)
	d.claude = &agents.ClaudeEngine{Env: d.agentEnv(), Dir: dir, MCPURL: d.mcpURL, HookURL: d.claudeHookURL,
		Active: func() string {
			if name, ok := d.activeClaudeProfile(); ok {
				return name
			}
			return ""
		},
		Profile: func(name string) (vault.ClaudeProfile, bool) {
			p, ok := d.Store.Snapshot().ClaudeProfiles[name]
			return p, ok
		}}
	sessions := &builtin.Sessions{Hub: d.Hub, Limits: rules.DefaultLimits, Engines: map[string]builtin.Engine{"claude": d.claude}}
	if err := sessions.Recover(); err != nil {
		return nil, fmt.Errorf("agent sessions: %w", err)
	}
	if err := d.recoverChats(); err != nil {
		return nil, fmt.Errorf("native chats: %w", err)
	}
	d.Hub.AddBuiltin(sessions)
	d.Sessions = sessions
	if os.Getenv("ITHIL_CHATS") != "0" {
		cs, err := chats.Open(filepath.Join(dir, "chats.ith"), store.DeriveKey("chats"))
		if err != nil {
			return nil, fmt.Errorf("chat archive: %w", err)
		}
		d.Chats = cs
		d.Sync = &chats.Syncer{Store: cs, Home: home, Redact: d.redactSecrets, ClaudeProfilesDir: vault.ClaudeProfilesDir(dir), Resolver: d.Resolver}
		d.syncWake = make(chan struct{}, 1)
		d.Live = &chats.Live{Home: home, ClaudeProfilesDir: vault.ClaudeProfilesDir(dir), Store: cs, Resolver: d.Resolver, Wake: d.wakeSync}
		d.Hub.AddBuiltin(&builtin.Chats{Store: cs, Sync: d.Sync, Redact: d.redactSecrets, Active: d.sessionsFor})
	}
	d.Proxy = &proxy.Proxy{
		Upstream: st.Settings.Upstream,
		Masker:   func() *mask.Masker { return d.masker.Load() },
		Enabled:  func() bool { return d.Store.Snapshot().Settings.Mask.Enabled },
		Gate:     d.Tunlock,
		WaitNetwork: func() time.Duration {
			if d.Tunlock.Waits() {
				return d.Tunlock.Limit()
			}
			return 0
		},
		Audit:   audit,
		DumpDir: os.Getenv("ITHIL_DUMP_DIR"),
	}
	return d, nil
}

// rebuildMasker applies mask settings and registers vault secrets as
// known values, so a stored secret is masked wherever it shows up.
func (d *Daemon) rebuildMasker() {
	st := d.Store.Snapshot()
	opts := mask.Options{DemaskSecrets: st.Settings.Mask.DemaskSecrets}
	if len(st.Settings.Mask.Types) > 0 {
		opts.Types = map[mask.Type]bool{}
		for _, t := range st.Settings.Mask.Types {
			opts.Types[mask.Type(t)] = true
		}
		opts.Types[mask.Secret] = true // secrets are always masked
	}
	m := mask.New(d.table, opts)
	for _, v := range d.Store.SecretValues() {
		if len(v) >= 6 {
			for _, f := range jsonForms(v) {
				m.Register(mask.Secret, f)
			}
		}
	}
	d.masker.Store(m)
	d.secretMasker.Store(mask.New(d.table, mask.Options{Types: map[mask.Type]bool{mask.Secret: true}}))
}

// jsonForms returns v and the forms it takes inside a JSON string literal
// (raw call arguments): escaped as JavaScript does, as Go does (it also
// escapes <, > and &), with every non-ASCII character as \uXXXX as Python
// does, and each of these escaped once more for JSON carried as a string
// inside JSON. A placeholder stands for the exact text it replaced, so
// restoring an escaped form keeps the JSON valid.
func jsonForms(v string) []string {
	goEsc, _ := json.Marshal(v)
	js := jsEscape(v)
	once := []string{js, string(goEsc[1 : len(goEsc)-1]), asciiEscape(js)}
	forms := []string{v}
	for _, f := range append(once, jsEscape(once[0]), jsEscape(once[1]), jsEscape(once[2])) {
		if !slices.Contains(forms, f) {
			forms = append(forms, f)
		}
	}
	return forms
}

// jsEscape escapes s as JSON.stringify does: Go's encoder without HTML
// escaping, but with U+2028 and U+2029 left as they are.
func jsEscape(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSuffix(b.String(), "\n")
	return strings.NewReplacer(`\u2028`, "\u2028", `\u2029`, "\u2029").Replace(out[1 : len(out)-1])
}

// asciiEscape writes every non-ASCII character of an escaped string as
// \uxxxx, with surrogate pairs above U+FFFF, as Python's json.dumps does.
func asciiEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u%04x`, u)
		}
	}
	return b.String()
}

// maskText masks secrets and personal data, as the proxy does for the model.
func (d *Daemon) maskText(s string) string {
	m := d.masker.Load()
	if m == nil {
		return s
	}
	out, _ := m.Mask(s)
	return out
}

// redactSecrets replaces secrets (key formats and vault values) with
// placeholders; personal data is left as it is.
func (d *Daemon) redactSecrets(s string) string {
	m := d.secretMasker.Load()
	if m == nil {
		return s
	}
	out, _ := m.Mask(s)
	return out
}

func (d *Daemon) scheduleSave() {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	if d.saveTimer != nil {
		return
	}
	d.saveTimer = time.AfterFunc(2*time.Second, func() {
		d.saveMu.Lock()
		d.saveTimer = nil
		d.saveMu.Unlock()
		d.saveTable()
	})
}

func (d *Daemon) saveTable() {
	raw, err := json.Marshal(d.table)
	if err != nil {
		return
	}
	_ = d.Store.Update(func(st *vault.State) error {
		st.Mask = raw
		return nil
	})
}

func (d *Daemon) resolveProjects(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	norm, err := vault.NormalizeProjects(paths)
	if err != nil {
		return nil, err
	}
	res := d.Resolver
	if res == nil {
		home, _ := os.UserHomeDir()
		res = chats.NewProjectResolver(home, nil)
	}
	out := make([]string, 0, len(norm))
	for _, p := range norm {
		key, _ := res.Resolve(p)
		out = append(out, key)
	}
	return vault.NormalizeProjects(out)
}

func (d *Daemon) boxStatus() map[string]any {
	return d.boxStatusScoped(vault.ProjectScope{}, vault.SourceScope{})
}

func (d *Daemon) boxStatusFor(agent vault.Agent) map[string]any {
	return d.boxStatusScoped(agent.ProjectScope(), agent.SourceScope())
}

func (d *Daemon) boxStatusScoped(scope vault.ProjectScope, sources vault.SourceScope) map[string]any {
	st := d.Store.Snapshot()
	ts := d.Tunlock.Status()
	gate := ""
	if err := d.Tunlock.Check(); err != nil {
		gate = err.Error()
	}
	pending := d.Hub.Approvals.List()
	return map[string]any{
		"version":      hub.Version,
		"build":        hub.Build,
		"listen":       st.Settings.Listen,
		"uptime_s":     int(time.Since(d.start).Seconds()),
		"tunlock":      ts,
		"tunlock_gate": st.Settings.TunlockGate,
		"gate_error":   gate,
		"mask":         st.Settings.Mask,
		"mask_entries": d.table.Len(),
		"secrets":      len(st.Secrets),
		"agents":       len(st.Agents),
		"pending":      len(pending),
		"vault":        d.Store.Path(),
		"chats":        d.chatStatusScoped(scope, sources),
		"audit":        d.Audit.Status(),
	}
}

// Run serves until ctx ends.
func (d *Daemon) Run(ctx context.Context) error {
	st := d.Store.Snapshot()
	host, _, err := net.SplitHostPort(st.Settings.Listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("refusing to listen on %s: Ithildin serves only loopback", st.Settings.Listen)
	}
	ln, err := net.Listen("tcp", st.Settings.Listen)
	if err != nil {
		return err
	}
	info, _ := json.Marshal(Info{Listen: st.Settings.Listen, PID: os.Getpid()})
	_ = os.WriteFile(InfoPath(d.Dir), info, 0o600)

	go d.Hub.Sync(ctx)
	if d.Sync != nil {
		go d.syncChats(ctx)
	}
	go d.keepIntegrations(ctx)
	go d.Control.Run(ctx)
	srv := &http.Server{Handler: d.Handler(), ReadHeaderTimeout: 10 * time.Second}
	srv.RegisterOnShutdown(func() {
		d.Hub.Approvals.InterruptAll()
		d.stopEvents() // Shutdown waits for open streams otherwise
		d.closeChats()
	})
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	d.Audit.Add(hub.Event{Kind: "system", Outcome: "ok", Tool: "start"})
	err = srv.Serve(ln)
	d.onShutdown()
	d.saveTable()
	// Before Compact, whose VACUUM of a large archive could use up the time
	// launchd gives the daemon to exit and leave stdio servers running.
	d.Hub.Close()
	if d.Chats != nil {
		_ = d.Chats.Compact()
		_ = d.Chats.Close()
	}
	_ = d.Audit.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type ctxKey struct{}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

// awaits reports whether r should wait for servers still connecting:
// tools/list waits for all of them, tools/call only for the called tool's
// server (tool is its agent-facing name). The body stays readable for the
// MCP handler.
func awaits(r *http.Request) (wait bool, tool string) {
	if r.Method != http.MethodPost {
		return false, ""
	}
	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return false, ""
	}
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return false, ""
	}
	switch msg.Method {
	case "tools/list":
		return true, ""
	case "tools/call":
		// An agent may call from a tool list cached before a restart.
		return msg.Params.Name != "", msg.Params.Name
	}
	return false, ""
}

// Handler routes all endpoints.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		a, _ := r.Context().Value(ctxKey{}).(vault.Agent)
		return d.Hub.ServerFor(a)
	}, &mcp.StreamableHTTPOptions{
		// Stateless: no session survives in the daemon, so agents keep
		// working across daemon restarts and every request sees the
		// servers that are connected now.
		Stateless: true,
	})
	settled := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Right after a restart, let servers finish connecting so the
		// agent does not get a short tool list or an unknown tool. Only
		// the list and calls wait: initialize and ping answer at once.
		if wait, tool := awaits(r); wait {
			a, _ := r.Context().Value(ctxKey{}).(vault.Agent)
			d.Hub.Settle(r.Context(), a, tool, 15*time.Second)
		}
		mcpHandler.ServeHTTP(w, r.WithContext(hub.WithRequestDone(r.Context(), r.Context().Done())))
	})
	mux.Handle("/mcp", d.agentAuth(settled))
	mux.Handle("GET /events", d.agentAuth(http.HandlerFunc(d.events)))
	mux.Handle("POST "+claudeHookPath, d.agentAuth(http.HandlerFunc(d.claudePermission)))
	mux.HandleFunc("/anthropic/{token}/", func(w http.ResponseWriter, r *http.Request) {
		a, err := d.Store.Authenticate(r.PathValue("token"))
		if err != nil || !a.Allows("proxy", "") {
			http.Error(w, "unknown or expired Ithildin token", http.StatusUnauthorized)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/anthropic/"+r.PathValue("token"))
		r2.URL.RawPath = ""
		d.Proxy.ServeHTTP(w, r2, a.Name)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	d.adminRoutes(mux)
	return mux
}

func (d *Daemon) scopesChangedCh() <-chan struct{} {
	d.scopesMu.Lock()
	defer d.scopesMu.Unlock()
	if d.scopesSignal == nil {
		d.scopesSignal = make(chan struct{})
	}
	return d.scopesSignal
}

func (d *Daemon) notifyScopesChanged() {
	d.scopesMu.Lock()
	if d.scopesSignal != nil {
		close(d.scopesSignal)
		d.scopesSignal = nil
	}
	d.scopesMu.Unlock()
}

func (d *Daemon) agentAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, err := d.Store.Authenticate(bearer(r))
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ithildin"`)
			http.Error(w, "unknown or expired Ithildin agent token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, a)))
	})
}

// syncWakeGap is the least time between the end of a sync and one a live
// session asked for; a variable so tests can run faster.
var syncWakeGap = 5 * time.Second

// wakeSync asks syncChats for a sync soon. Requests made meanwhile collapse
// into one, and the caller never waits.
func (d *Daemon) wakeSync() {
	select {
	case d.syncWake <- struct{}{}:
	default:
	}
}

// syncChats imports agent histories now and every minute, and sooner when
// a running session is not archived yet (wakeSync).
func (d *Daemon) syncChats(ctx context.Context) {
	t := time.NewTimer(2 * time.Second)
	defer t.Stop()
	var ended time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.syncWake:
			if wait := syncWakeGap - time.Since(ended); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
		r := d.Sync.Run(ctx)
		ended = time.Now()
		if n := len(r.Imported); n > 0 || len(r.Errors) > 0 {
			ev := hub.Event{Kind: "system", Tool: "chats.sync", Outcome: "ok", Millis: float64(r.Millis)}
			if len(r.Errors) > 0 {
				ev.Outcome, ev.Error = "error", r.Errors[0]
			}
			d.Audit.Add(ev)
		}
		t.Reset(time.Minute)
	}
}

// sessions lists all running agent sessions (admin API) and marks those whose
// tool call waits in the approval queue.
func (d *Daemon) sessions(ctx context.Context) []chats.Session {
	return d.sessionsFor(ctx, vault.Agent{})
}

// sessionsFor lists running agent sessions visible to agent, after matching
// pending approvals against the full set of sessions so a foreign approval
// cannot bind to a session of another project.
func (d *Daemon) sessionsFor(ctx context.Context, agent vault.Agent) []chats.Session {
	return d.viewSessions(d.markApprovals(d.Live.Sessions(ctx)), agent)
}

// viewSessions filters marked sessions for agent, masks the arguments they
// ask to allow and sorts them; ss is left as it was.
func (d *Daemon) viewSessions(ss []chats.Session, agent vault.Agent) []chats.Session {
	ss = slices.Clone(ss)
	scope := agent.ProjectScope()
	srcScope := agent.SourceScope()
	if scope.Restricted || srcScope.Restricted {
		filtered := make([]chats.Session, 0, len(ss))
		for _, s := range ss {
			if scope.Allows(s.ProjectKey) && srcScope.Allows(s.Source) {
				filtered = append(filtered, s)
			}
		}
		ss = filtered
	}
	for i := range ss {
		if ss[i].Ask != nil {
			// Full masking: chats__active can reach a model without the masking proxy.
			ask := *ss[i].Ask
			ask.Args = shorten(d.maskText(ask.Args), argsPreview)
			ss[i].Ask = &ask
		}
	}
	chats.SortSessions(ss)
	return ss
}

func (d *Daemon) markApprovals(ss []chats.Session) []chats.Session {
	return markApprovalsScoped(d.markAgents(ss), d.Hub.Approvals.List(), d.Hub.Approvals.Timeout, d.Hub.Approvals.Bind, d.allowApprovalMatch)
}

// markAgents names the Ithildin agent of each session started through the
// sessions server or as a native chat. Claude sends no session id to MCP, so the session's name
// in Claude's registry is the link.
func (d *Daemon) markAgents(ss []chats.Session) []chats.Session {
	if d.Store == nil {
		return ss
	}
	byName := map[string]string{}
	d.Store.View(func(st *vault.State) {
		names := map[string]string{}
		for _, a := range st.Agents {
			names[a.ID] = a.Name
		}
		for _, r := range append(slices.Clone(st.Sessions), st.Chats...) {
			if (r.Engine == "claude" || r.Engine == chatEngine) && names[r.Agent] != "" {
				byName[r.Profile+"\x00"+agents.ClaudeSessionName(r.ID)] = names[r.Agent]
			}
		}
	})
	for i, s := range ss {
		if s.Source == "claude" && s.Name != "" {
			ss[i].Agent = byName[s.Profile+"\x00"+s.Name]
		}
	}
	return ss
}

func (d *Daemon) allowApprovalMatch(p hub.Pending, projectKey string) bool {
	if p.AgentID() == "" || d.Store == nil {
		return true
	}
	ag, ok := d.Store.ActiveAgent(p.AgentID())
	if !ok {
		return false
	}
	return ag.AllowsProject(projectKey)
}

// markApprovals finds the session of each pending call and remembers it with
// bind, so the mark stays when the session moves on (Claude Code sends a long
// MCP call to the background). A Claude call carries the transcript's
// tool_use id, found in the session's transcript. Other calls carry no
// session id, so they fall back to the running tool's agent-facing name
// mcp__<ithildin alias>__<server>__<tool>. The request's arguments leave
// shortened; the hub masked their secrets when it queued the call.
func markApprovals(ss []chats.Session, pending []hub.Pending, timeout time.Duration, bind func(id, session string)) []chats.Session {
	return markApprovalsScoped(ss, pending, timeout, bind, nil)
}

func markApprovalsScoped(ss []chats.Session, pending []hub.Pending, timeout time.Duration, bind func(id, session string), allowMatch func(hub.Pending, string) bool) []chats.Session {
	key := func(s chats.Session) string { return s.Source + ":" + s.ID }
	marked := map[int]bool{}
	find := func(p hub.Pending) int {
		if p.Session != "" {
			for i, s := range ss {
				if key(s) == p.Session {
					return i
				}
			}
			return -1
		}
		if p.ToolUse != "" {
			for i, s := range ss {
				if s.HasToolUse(p.ToolUse) {
					return i
				}
			}
			return -1
		}
		suffix := "__" + hub.ToolName(p.Server, p.Tool)
		var candidates []int
		for i, s := range ss {
			if marked[i] || s.Activity != chats.ActTool || !strings.HasSuffix(s.Tool, suffix) {
				continue
			}
			if allowMatch != nil && !allowMatch(p, s.ProjectKey) {
				continue
			}
			candidates = append(candidates, i)
		}
		if len(candidates) == 0 {
			return -1
		}
		if len(candidates) > 1 {
			// Do not guess-bind across different projects or sources when
			// multiple sessions run the same tool simultaneously.
			firstKey := ss[candidates[0]].ProjectKey
			firstSrc := ss[candidates[0]].Source
			for _, idx := range candidates[1:] {
				if ss[idx].ProjectKey != firstKey || ss[idx].Source != firstSrc {
					return -1
				}
			}
		}
		return candidates[0]
	}
	// Known sessions first, so a name guess cannot take their place.
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Session != "" && pending[j].Session == "" })
	for _, p := range pending {
		i := find(p)
		if i < 0 {
			continue
		}
		if p.Session == "" {
			bind(p.ID, key(ss[i]))
		}
		if marked[i] {
			continue // one card shows one request; the session's next one shows after it
		}
		marked[i] = true
		s := &ss[i]
		s.State, s.Activity, s.Approval, s.StateSince = "waiting", chats.ActApproval, p.ID, p.Created
		s.WaitingFor, s.Ask = "", nil
		s.Request = &chats.PendingApproval{ID: p.ID, Agent: p.Agent, Server: p.Server, Tool: p.Tool,
			Args: shorten(p.Args, argsPreview), Created: p.Created, Expires: p.Created.Add(timeout), OpenURL: "ithildin://approval/" + p.ID}
	}
	return ss
}

const argsPreview = 500 // runes of arguments in a session's approval request

// agentApprovals is ithil__agent_approvals: the pending calls of a and the
// tokens it issued, for an agent system to show where its agents wait.
func (d *Daemon) agentApprovals(a vault.Agent) any {
	out := []chats.PendingApproval{}
	scope := a.ProjectScope()
	srcScope := a.SourceScope()
	for _, p := range d.Hub.Approvals.List() {
		if !d.Store.Descends(p.AgentID(), a.ID) {
			continue
		}
		if scope.Restricted {
			if scope.DenyAll() {
				continue
			}
			child, ok := d.Store.ActiveAgent(p.AgentID())
			if !ok || child.ProjectScope().DenyAll() {
				continue
			}
			if p.Session != "" {
				if pk, known := d.sessionProjectKey(p.Session); known && !scope.Allows(pk) {
					continue
				}
			}
		}
		if srcScope.Restricted && p.Session != "" {
			if src, _, ok := strings.Cut(p.Session, ":"); ok && !srcScope.Allows(src) {
				continue
			}
		}
		// Full masking: the list can reach a model, as chats__active does.
		out = append(out, chats.PendingApproval{ID: p.ID, Agent: p.Agent, Server: p.Server, Tool: p.Tool,
			Args: shorten(d.maskText(p.Args), argsPreview), Created: p.Created,
			Expires: p.Created.Add(d.Hub.Approvals.Timeout), OpenURL: "ithildin://approval/" + p.ID})
	}
	return out
}

func (d *Daemon) sessionProjectKey(sessionRef string) (string, bool) {
	if pk, ok := d.watch.projectKeyOf(sessionRef); ok {
		return pk, true
	}
	if d.Chats != nil {
		if t, err := d.Chats.FindThread(context.Background(), sessionRef); err == nil {
			return t.ProjectKey, true
		}
	}
	return "", false
}

// shorten cuts s to n runes.
func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (d *Daemon) chatStatus() map[string]any {
	return d.chatStatusScoped(vault.ProjectScope{}, vault.SourceScope{})
}

func (d *Daemon) chatStatusScoped(scope vault.ProjectScope, sources vault.SourceScope) map[string]any {
	if d.Chats == nil {
		return map[string]any{"enabled": false}
	}
	st, _ := d.Chats.ScopedFor(scope, sources).Stats()
	out := map[string]any{
		"enabled":      true,
		"threads":      st.Threads,
		"projects":     st.Projects,
		"by_source":    st.BySource,
		"stored_bytes": st.ZBytes,
	}
	if !scope.Restricted && !sources.Restricted {
		out["last_sync"] = d.Sync.Last()
	}
	return out
}

// Package hub connects to upstream MCP servers and exposes all their tools
// through one MCP endpoint, filtered per agent, with per-server approval
// policies (default none).
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is set at build time: -ldflags "-X github.com/hunbow-n/ithildin/internal/hub.Version=1.2.3".
var Version = "0.2.0"

// Build identifies one build of the app and its daemon (set like Version);
// the app compares it to replace a daemon built from other code.
var Build = ""

// Builtin is an in-process tool provider.
type Builtin interface {
	Name() string
	Tools() []*mcp.Tool
	Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error)
}

// Gate decides whether outbound calls may go out. Wait may hold the
// caller until they can (or refuse at once, depending on the policy).
type Gate interface {
	Check() error
	Wait(ctx context.Context) error
}

// Upstream is the live state of one configured server.
type Upstream struct {
	Name       string    `json:"name"`
	Kind       string    `json:"kind"`
	State      string    `json:"state"` // connecting | ready | error | disabled | draft
	Error      string    `json:"error,omitempty"`
	Approval   string    `json:"approval,omitempty"`
	WriteTools []string  `json:"write_tools,omitempty"`
	ReadTools  []string  `json:"read_tools,omitempty"`
	Tools      int       `json:"tools"`
	ToolNames  []string  `json:"tool_names,omitempty"`
	Since      time.Time `json:"since"`

	cfg     vault.Server
	session *mcp.ClientSession
	dead    chan struct{} // closed when session.Wait() returns
	stop    func()        // kills a stdio server's whole process group
	tools   []*mcp.Tool
	pending bool // queued by Reconnect, not yet picked up by Sync
	retry   bool // a reconnect, not the first attempt: agents do not wait for it
}

func (u *Upstream) isDead() bool {
	if u == nil || u.dead == nil {
		return false
	}
	select {
	case <-u.dead:
		return true
	default:
		return false
	}
}

// close ends the session and kills any processes the server left behind
// (npx starts the real server as a child that outlives npx itself).
func (u *Upstream) close() {
	if u.session != nil {
		_ = u.session.Close()
	}
	if u.stop != nil {
		u.stop()
	}
	u.session, u.stop = nil, nil
}

// retire closes u, which its caller removed from ups and passed to
// markRetiring under the same h.mu section.
func (h *Hub) retire(u *Upstream) {
	u.close()
	h.mu.Lock()
	delete(h.retiring, u)
	h.mu.Unlock()
}

// markRetiring lets Close kill u's processes while retire is still closing
// it: a session waits for its calls in flight, and go-sdk gives a stdio
// server up to 10s to exit. h.mu must be held.
func (h *Hub) markRetiring(u *Upstream) {
	if u.stop != nil {
		h.retiring[u] = u.stop
	}
}

// closeWithin closes the upstreams in parallel and, once grace runs out,
// kills the processes of those still closing, so Close fits in the time
// launchd gives the daemon to exit.
func closeWithin(list []*Upstream, grace time.Duration) {
	done := make([]chan struct{}, len(list))
	stops := make([]func(), len(list)) // read before close clears u.stop
	for i, u := range list {
		done[i], stops[i] = make(chan struct{}), u.stop
		go func() {
			defer close(done[i])
			u.close()
		}()
	}
	deadline := time.After(grace)
	expired := false
	for i := range list {
		if !expired {
			select {
			case <-done[i]:
				continue
			case <-deadline:
				expired = true
			}
		}
		select {
		case <-done[i]:
		default:
			if stops[i] != nil {
				stops[i]()
			}
		}
	}
}

// Hub owns upstream sessions.
type Hub struct {
	Store     *vault.Store
	Approvals *Approvals
	Audit     *Audit
	Gate      Gate
	LogDir    string
	// Redact masks secrets in approval previews; nil leaves them as they are.
	Redact func(string) string
	// Instructions adds text for one agent to the server instructions
	// (the user's shared rules); nil adds nothing.
	Instructions func(vault.Agent) string

	mu       sync.RWMutex
	ups      map[string]*Upstream
	builtins map[string]Builtin
	connMu   sync.Mutex // serialises Sync's diff of the config against ups
	started  time.Time
	closed   bool // set by Close: Sync connects nothing more
	// life ends at Close and cancels connects still in flight; Close
	// waits for them on inflight, so their stdio children die first.
	life     context.Context
	endLife  context.CancelFunc
	inflight sync.WaitGroup
	retiring map[*Upstream]func() // stop of each upstream removed from ups that retire has not closed yet
}

// connectTimeout bounds one connection attempt, so a server leaves
// "connecting" for "error" after it.
const connectTimeout = 45 * time.Second

// closeGrace is how long Close lets sessions end on their own: a session
// first waits for its calls in flight, and go-sdk gives a stdio server 5s
// after closing its stdin and 5s more after SIGTERM.
const closeGrace = 5 * time.Second

func New(store *vault.Store, audit *Audit, gate Gate, logDir string) *Hub {
	life, endLife := context.WithCancel(context.Background())
	return &Hub{
		life: life, endLife: endLife,
		Store: store, Audit: audit, Gate: gate, LogDir: logDir,
		Approvals: NewApprovals(),
		ups:       map[string]*Upstream{},
		builtins:  map[string]Builtin{},
		retiring:  map[*Upstream]func(){},
		started:   time.Now(),
	}
}

func (h *Hub) AddBuiltin(b Builtin) {
	h.mu.Lock()
	h.builtins[b.Name()] = b
	h.mu.Unlock()
}

// Sync connects new or changed servers and closes removed ones.
// It returns once its own connections finish; connMu covers only the diff,
// so a reconnect queued meanwhile does not wait behind a slow server.
func (h *Hub) Sync(ctx context.Context) {
	h.connMu.Lock()
	st := h.Store.Snapshot()
	want := map[string]vault.Server{}
	for _, s := range st.Servers {
		want[s.Name] = s
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.connMu.Unlock()
		return
	}
	var stale []*Upstream
	for name, u := range h.ups {
		cfg, ok := want[name]
		if !ok || !sameConfig(cfg, u.cfg) {
			stale = append(stale, u)
			delete(h.ups, name)
			h.markRetiring(u)
			continue
		}
		// Approval settings change without reconnecting the server.
		u.cfg = cfg
	}
	var todo []*Upstream
	for _, cfg := range st.Servers {
		if u, ok := h.ups[cfg.Name]; ok {
			if u.pending {
				u.pending = false
				todo = append(todo, u)
			}
			continue
		}
		u := &Upstream{Name: cfg.Name, Kind: cfg.Kind, cfg: cfg, Since: time.Now().UTC()}
		switch {
		case cfg.Draft:
			u.State = "draft"
		case !cfg.Enabled:
			u.State = "disabled"
		default:
			u.State = "connecting"
			todo = append(todo, u)
		}
		h.ups[cfg.Name] = u
	}
	h.inflight.Add(len(todo)) // under mu with the closed check, so Close waits for these
	h.mu.Unlock()
	h.connMu.Unlock()
	for _, u := range stale {
		h.retire(u)
	}

	var wg sync.WaitGroup
	for _, u := range todo {
		wg.Add(1)
		go func(u *Upstream) {
			defer wg.Done()
			defer h.inflight.Done()
			cctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			defer context.AfterFunc(h.life, cancel)()
			sess, stop, tools, err := h.connect(cctx, u.cfg)
			if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
				err = fmt.Errorf("no answer within %s (a sign-in not finished or the host is unreachable): %w", connectTimeout, err)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.ups[u.Name] != u {
				// Removed or reconnected while connecting: nobody owns this session.
				// Kill the process now, as the daemon may exit right after Close;
				// sess.Close stays in the background: its HTTP DELETE may take up to
				// go-sdk's 5s timeout, too long to hold h.mu.
				if err == nil {
					if stop != nil {
						stop()
					}
					go sess.Close()
				}
				return
			}
			u.Since = time.Now().UTC()
			if err != nil {
				u.State, u.Error = "error", err.Error()
				h.Audit.Add(Event{Kind: "system", Server: u.Name, Outcome: "error", Error: err.Error()})
				return
			}
			dead := make(chan struct{})
			go func(s *mcp.ClientSession) {
				_ = s.Wait()
				close(dead)
			}(sess)
			u.session, u.dead, u.stop, u.tools, u.State, u.Error = sess, dead, stop, tools, "ready", ""
			u.Tools = len(tools)
			u.ToolNames = nil
			for _, t := range tools {
				u.ToolNames = append(u.ToolNames, t.Name)
			}
		}(u)
	}
	wg.Wait()
}

// sameConfig reports whether two configs open the same connection; approval
// settings and the note do not need a reconnect.
func sameConfig(a, b vault.Server) bool {
	a.Approval, a.WriteTools, a.ReadTools, a.Note = "", nil, nil, ""
	b.Approval, b.WriteTools, b.ReadTools, b.Note = "", nil, nil, ""
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Reconnect drops one server and re-opens it in the background, so the
// caller is not held while a slow server (an OAuth sign-in) connects.
// Status shows the new attempt as "connecting".
func (h *Hub) Reconnect(name string) {
	if old := h.requeue(name); old != nil {
		go h.retire(old)
	}
	go h.Sync(context.Background())
}

// reconnectUpstream drops want (if it is still the active entry for name) and
// waits for the replacement connection, honouring ctx.
func (h *Hub) reconnectUpstream(ctx context.Context, name string, want *Upstream) {
	if old := h.requeueIf(name, want); old != nil {
		h.retire(old)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Sync(context.Background())
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return
	}
	// A concurrent Sync may have taken the queued entry; wait for its connect.
	waitWhile(ctx, time.Now().Add(connectTimeout), func() bool {
		h.mu.RLock()
		defer h.mu.RUnlock()
		u := h.ups[name]
		return u != nil && u.State == "connecting"
	})
}

// reconnectAsync drops want in the background so later calls can recover.
func (h *Hub) reconnectAsync(name string, want *Upstream) {
	if old := h.requeueIf(name, want); old != nil {
		go h.retire(old)
		go h.Sync(context.Background())
	}
}

// requeue swaps a server for a fresh entry that the next Sync connects,
// and returns the old entry, which the caller must pass to retire.
func (h *Hub) requeue(name string) *Upstream { return h.requeueIf(name, nil) }

func (h *Hub) requeueIf(name string, want *Upstream) *Upstream {
	h.mu.Lock()
	defer h.mu.Unlock()
	u, ok := h.ups[name]
	if !ok || (want != nil && u != want) {
		return nil
	}
	delete(h.ups, name)
	h.markRetiring(u)
	if u.State != "disabled" && u.State != "draft" {
		h.ups[name] = &Upstream{Name: u.Name, Kind: u.Kind, cfg: u.cfg, State: "connecting", Since: time.Now().UTC(), pending: true, retry: true}
	}
	return u
}

// Close ends all sessions and interrupts pending approvals. Emptying ups
// hands the upstreams to Close alone: a connect still in flight is
// cancelled, finds its entry gone and kills its own process, and a later
// Sync does nothing. Close returns after those connects finish and after
// it kills the processes of sessions that retire is still closing. It
// gives the sessions it closes itself closeGrace to end on their own.
func (h *Hub) Close() {
	if h.Approvals != nil {
		h.Approvals.InterruptAll()
	}
	h.mu.Lock()
	h.closed = true
	list := make([]*Upstream, 0, len(h.ups))
	for _, u := range h.ups {
		list = append(list, u)
	}
	h.ups = map[string]*Upstream{}
	kill := make([]func(), 0, len(h.retiring))
	for _, stop := range h.retiring {
		kill = append(kill, stop)
	}
	h.mu.Unlock()
	for _, stop := range kill {
		stop()
	}
	h.endLife()
	closeWithin(list, closeGrace)
	h.inflight.Wait()
}

// Status lists upstreams and builtins.
func (h *Hub) Status() []Upstream {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []Upstream
	for _, b := range h.builtins {
		names := []string{}
		var writeTools []string
		ap, hasAp := b.(interface{ NeedsApproval(string) bool })
		for _, t := range b.Tools() {
			names = append(names, t.Name)
			if hasAp && ap.NeedsApproval(t.Name) {
				writeTools = append(writeTools, t.Name)
			}
		}
		sort.Strings(writeTools)
		out = append(out, Upstream{Name: b.Name(), Kind: "builtin", State: "ready", Tools: len(names), ToolNames: names, WriteTools: writeTools})
	}
	for _, u := range h.ups {
		cp := *u
		cp.Approval = u.cfg.ApprovalMode()
		if len(u.cfg.WriteTools) > 0 {
			cp.WriteTools = append([]string(nil), u.cfg.WriteTools...)
		}
		if len(u.cfg.ReadTools) > 0 {
			cp.ReadTools = append([]string(nil), u.cfg.ReadTools...)
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// childPath is PATH for stdio servers: the command's own directory first,
// so `npx` finds its `node`, then the usual locations.
func childPath(command string) string {
	dirs := []string{}
	if filepath.IsAbs(command) {
		dirs = append(dirs, filepath.Dir(command))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	return strings.Join(dirs, ":")
}

func (h *Hub) connect(ctx context.Context, cfg vault.Server) (*mcp.ClientSession, func(), []*mcp.Tool, error) {
	var transport mcp.Transport
	var stop func()
	unhook := func() bool { return true }
	switch cfg.Kind {
	case "stdio":
		args := make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			v, err := h.Store.Resolve(a)
			if err != nil {
				return nil, nil, nil, err
			}
			args[i] = v
		}
		env := []string{"PATH=" + childPath(cfg.Command), "HOME=" + os.Getenv("HOME"), "LANG=en_US.UTF-8"}
		if u := os.Getenv("USER"); u != "" {
			env = append(env, "USER="+u)
		}
		for k, v := range cfg.Env {
			rv, err := h.Store.Resolve(v)
			if err != nil {
				return nil, nil, nil, err
			}
			env = append(env, k+"="+rv)
		}
		// The process has its own context, which ctx ending cancels until
		// connect succeeds: go-sdk's Connect otherwise waits 5s for a stuck
		// child after closing its stdin. exec runs Cancel after Start, so
		// it does not race with go-sdk starting the command.
		pctx, kill := context.WithCancel(context.Background())
		cmd := exec.CommandContext(pctx, cfg.Command, args...)
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.Env = env
		if h.LogDir != "" {
			if f, err := os.OpenFile(filepath.Join(h.LogDir, safeName(cfg.Name)+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				cmd.Stderr = f
			}
		}
		// Own process group: closing the session signals only the direct
		// child, so `npx mcp-remote` would leave node running and holding
		// its OAuth callback port.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		stop = func() {
			kill()
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		}
		unhook = context.AfterFunc(ctx, kill)
		transport = &mcp.CommandTransport{Command: cmd}
	case "http":
		headers := map[string]string{}
		for k, v := range cfg.Headers {
			rv, err := h.Store.Resolve(v)
			if err != nil {
				return nil, nil, nil, err
			}
			headers[k] = rv
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:             cfg.URL,
			HTTPClient:           &http.Client{Transport: headerRT{headers: headers, base: http.DefaultTransport}},
			MaxRetries:           1,
			DisableStandaloneSSE: true,
		}
	default:
		return nil, nil, nil, fmt.Errorf("unsupported server kind %q", cfg.Kind)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ithildin", Version: Version}, nil)
	var sess *mcp.ClientSession
	var err error
	if cfg.Kind == "http" {
		sess, err = connectBy(ctx, client, transport)
	} else {
		// stdio Connect honours ctx, and stop must see the process it starts.
		sess, err = client.Connect(ctx, transport, nil)
	}
	if err != nil {
		if stop != nil {
			stop()
		}
		return nil, nil, nil, err
	}
	var tools []*mcp.Tool
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			if stop != nil {
				stop()
			}
			// Close waits for go-sdk's notifications/cancelled and session
			// DELETE (5s timeout each); in the background, so a server that
			// went silent does not hold connect past ctx's deadline.
			go sess.Close()
			return nil, nil, nil, err
		}
		tools = append(tools, t)
	}
	if !unhook() {
		// ctx ended just now and the process is already being killed.
		stop()
		go sess.Close()
		return nil, nil, nil, ctx.Err()
	}
	return sess, stop, tools, nil
}

// connectBy is client.Connect bounded by ctx. go-sdk's Close on a failed
// handshake waits for notifications/cancelled and the session-termination
// DELETE (5s timeout each), so a server that goes silent there would hold
// Connect up to ~10s past ctx's deadline; the abandoned Connect ends then.
func connectBy(ctx context.Context, client *mcp.Client, transport mcp.Transport) (*mcp.ClientSession, error) {
	type result struct {
		sess *mcp.ClientSession
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		sess, err := client.Connect(ctx, transport, nil)
		ch <- result{sess, err}
	}()
	select {
	case r := <-ch:
		return r.sess, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.sess != nil {
				_ = r.sess.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

type headerRT struct {
	headers map[string]string
	base    http.RoundTripper
}

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header.Set(k, v)
	}
	resp, err := h.base.RoundTrip(r)
	if p, ok := r.Context().Value(sendStatusKey{}).(*atomic.Int32); ok && r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") != "" {
		status := int32(-1)
		if err == nil {
			status = int32(resp.StatusCode)
		}
		// Only the first POST is the call itself; later ones (cancellation) must not overwrite it.
		p.CompareAndSwap(0, status)
	}
	return resp, err
}

// sendStatusKey marks a call's context with an *atomic.Int32 that headerRT
// fills with the HTTP status of the call's own POST.
type sendStatusKey struct{}

// sendWithProbe calls the tool and reports whether the server refused this
// call's own POST because its session is gone. Per MCP §2.5.3 that 404 comes
// before the server handles the request, so the call was never delivered.
// The error type alone cannot tell: go-sdk returns the same ErrSessionMissing,
// possibly wrapped in ErrConnectionClosed, when an SSE resume GET of an already
// delivered call gets 404, and a 404 with a JSON-RPC body is not a lost session.
func sendWithProbe(ctx context.Context, sess *mcp.ClientSession, params *mcp.CallToolParams) (*mcp.CallToolResult, bool, error) {
	status := new(atomic.Int32)
	res, err := sess.CallTool(context.WithValue(ctx, sendStatusKey{}, status), params)
	return res, err != nil && status.Load() == http.StatusNotFound && errors.Is(err, mcp.ErrSessionMissing), err
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9_\-]`)

func safeName(s string) string { return unsafeChars.ReplaceAllString(s, "_") }

// ToolName is the name an agent sees: server__tool, at most 64 chars.
func ToolName(server, tool string) string {
	n := safeName(server) + "__" + safeName(tool)
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// writeVerb matches tool names that usually change state.
var writeVerb = regexp.MustCompile(`(?i)(^|[_\-.])(send|create|update|delete|remove|post|write|set|add|edit|move|archive|publish|reply|forward|upload|merge|close|reopen|assign|invite|kick|ban|pin|unpin|approve|reject|cancel|execute|run|apply|deploy|restart|stop|start|resolve|mute|unmute|react|transfer|pay)`)

// NeedsApproval reports whether a call must wait for the user.
func NeedsApproval(cfg vault.Server, t *mcp.Tool) bool {
	for _, n := range cfg.ReadTools {
		if n == t.Name {
			return false
		}
	}
	for _, n := range cfg.WriteTools {
		if n == t.Name {
			return true
		}
	}
	switch cfg.ApprovalMode() {
	case "none":
		return false
	case "all":
		return true
	}
	if t.Annotations != nil {
		if t.Annotations.ReadOnlyHint {
			return false
		}
		if t.Annotations.DestructiveHint != nil && *t.Annotations.DestructiveHint {
			return true
		}
	}
	return writeVerb.MatchString(t.Name)
}

// Settle waits while a server the agent can use makes its first connection,
// but only during the first max after the hub started: later, or during a
// reconnect, the agent gets the servers that are ready now. A non-empty tool
// (an agent-facing name) narrows the wait to the server that owns it.
func (h *Hub) Settle(ctx context.Context, agent vault.Agent, tool string, max time.Duration) {
	waitWhile(ctx, h.started.Add(max), func() bool { return h.connecting(agent, tool) })
}

// waitWhile polls cond until it turns false, the deadline passes or ctx ends.
func waitWhile(ctx context.Context, deadline time.Time, cond func() bool) {
	for time.Now().Before(deadline) && cond() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (h *Hub) connecting(agent vault.Agent, tool string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, u := range h.ups {
		if tool != "" && !strings.HasPrefix(tool, safeName(u.Name)+"__") {
			continue
		}
		if u.State == "connecting" && !u.retry && agent.UsesServer(u.Name) {
			return true
		}
	}
	return false
}

// approvalInstructionsLocked describes the actual approval policy and the
// effective mode of each enabled server visible to agent. Caller holds h.mu.RLock.
func (h *Hub) approvalInstructionsLocked(agent vault.Agent) string {
	parts := []string{
		"Approvals are per server (default: none); " +
			"writes is heuristic (name/untrusted upstream hints, not proof of safety); " +
			"all asks every call; read_tools skip, write_tools force. " +
			"Never assume approval; do not retry if denied.",
	}

	var upNames []string
	for name, u := range h.ups {
		if u.cfg.Draft || !u.cfg.Enabled || !agent.UsesServer(name) {
			continue
		}
		upNames = append(upNames, name)
	}
	sort.Strings(upNames)
	if len(upNames) > 0 {
		entries := make([]string, 0, len(upNames))
		for _, name := range upNames {
			cfg := h.ups[name].cfg
			entry := name + "=" + cfg.ApprovalMode()
			readSet := map[string]bool{}
			var readTools, writeTools []string
			for _, t := range cfg.ReadTools {
				readSet[t] = true
				if agent.Allows(name, t) {
					readTools = append(readTools, t)
				}
			}
			for _, t := range cfg.WriteTools {
				if !readSet[t] && agent.Allows(name, t) {
					writeTools = append(writeTools, t)
				}
			}
			sort.Strings(readTools)
			sort.Strings(writeTools)
			var ex []string
			if len(writeTools) > 0 {
				ex = append(ex, "always ask: "+strings.Join(writeTools, ", "))
			}
			if len(readTools) > 0 {
				ex = append(ex, "never ask: "+strings.Join(readTools, ", "))
			}
			if len(ex) > 0 {
				entry += " (" + strings.Join(ex, "; ") + ")"
			}
			entries = append(entries, entry)
		}
		parts = append(parts, "Modes: "+strings.Join(entries, ", ")+".")
	}

	var builtinAsk []string
	for _, b := range h.builtins {
		ap, ok := b.(interface{ NeedsApproval(string) bool })
		if !ok {
			continue
		}
		for _, t := range b.Tools() {
			if agent.Allows(b.Name(), t.Name) && ap.NeedsApproval(t.Name) {
				builtinAsk = append(builtinAsk, ToolName(b.Name(), t.Name))
			}
		}
	}
	sort.Strings(builtinAsk)
	if len(builtinAsk) > 0 {
		parts = append(parts, "Built-in asks: "+strings.Join(builtinAsk, ", ")+".")
	}

	if agent.Allows("ithil", "status") {
		parts = append(parts, "Use ithil__status for live modes.")
	}
	return strings.Join(parts, " ")
}

// ServerFor builds the MCP server an agent sees.
func (h *Hub) ServerFor(agent vault.Agent) *mcp.Server {
	extra := ""
	if h.Instructions != nil {
		extra = h.Instructions(agent)
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	approval := h.approvalInstructionsLocked(agent)
	srv := mcp.NewServer(&mcp.Implementation{Name: "ithildin", Title: "Ithildin", Version: Version}, &mcp.ServerOptions{
		Instructions: "Ithildin: one endpoint for the user's integrations. Tool names are <server>__<tool>. " +
			"Secrets are injected by Ithildin; never ask the user for keys or tokens. " +
			approval + " " +
			"The user's past conversations with every agent are archived: before starting a task that the user may have done before " +
			"(a report, a setup, a document, a recurring chore), call chats__search with the task in the user's words plus 2-4 variants, " +
			"read the best match with chats__get_thread, and follow how it was done then (sources, format, where the result was put). " +
			"Tell the user which past chat you used. Also search when the user refers to something discussed earlier." + extra,
	})
	for _, b := range h.builtins {
		b := b
		for _, t := range b.Tools() {
			if !agent.Allows(b.Name(), t.Name) {
				continue
			}
			tool := *t
			orig := t.Name
			tool.Name = ToolName(b.Name(), t.Name)
			srv.AddTool(&tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return h.callBuiltin(ctx, agent, b, orig, req.Params.Arguments, toolUseID(req))
			})
		}
	}
	for _, u := range h.ups {
		if u.State != "ready" {
			continue
		}
		cfg := u.cfg
		for _, t := range u.tools {
			if !agent.Allows(cfg.Name, t.Name) {
				continue
			}
			tool := *t
			orig := t
			tool.Name = ToolName(cfg.Name, t.Name)
			if tool.Description != "" {
				tool.Description = "[" + cfg.Name + "] " + tool.Description
			}
			srv.AddTool(&tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return h.callUpstream(ctx, agent, cfg, orig, req.Params.Arguments, toolUseID(req))
			})
		}
	}
	return srv
}

// toolUseID is the agent's id for this call: Claude Code sends the id of the
// transcript's tool_use block in _meta, which ties the call to its session.
func toolUseID(req *mcp.CallToolRequest) string {
	id, _ := req.Params.Meta["claudecode/toolUseId"].(string)
	return id
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

// preview masks the arguments before cutting them, so the cut cannot leave
// a secret's fragment the masker no longer recognises.
func (h *Hub) preview(args json.RawMessage) string {
	s := string(args)
	if h.Redact != nil {
		s = h.Redact(s)
	}
	if len(s) > 4000 {
		cut := 4000
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

type requestDoneKey struct{}

// WithRequestDone records when the agent's HTTP request ends. The MCP SDK
// keeps request values in a tool's context but, for protocol versions
// before 2026-07-28, not its cancellation: without this a call waiting for
// approval would stay queued after its client went away.
func WithRequestDone(ctx context.Context, done <-chan struct{}) context.Context {
	return context.WithValue(ctx, requestDoneKey{}, done)
}

var (
	ErrUnauthorized  = errors.New("the agent is no longer authorised for this tool")
	ErrTargetChanged = errors.New("target server configuration changed; call was not sent")
	ErrPolicyChanged = errors.New("server approval policy changed; call requires approval and was not sent")
)

// sanitizeDiag strips URL credentials/query parameters, masks secrets, and
// caps length so diagnostic errors never leak keys or arguments.
func (h *Hub) sanitizeDiag(s string) string {
	return SanitizeError(s, h.Redact)
}

func requestCancelled(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if done, _ := ctx.Value(requestDoneKey{}).(<-chan struct{}); done != nil {
		select {
		case <-done:
			return context.Canceled
		default:
		}
	}
	return nil
}

func bindRequestDone(ctx context.Context) (context.Context, context.CancelFunc) {
	done, _ := ctx.Value(requestDoneKey{}).(<-chan struct{})
	if done == nil {
		return ctx, func() {}
	}
	cctx, cancel := context.WithCancel(ctx)
	select {
	case <-done:
		cancel()
		return cctx, cancel
	default:
	}
	go func() {
		select {
		case <-done:
			cancel()
		case <-cctx.Done():
		}
	}()
	return cctx, cancel
}

func (h *Hub) checkAuthAgent(agent vault.Agent, server, tool string) (vault.Agent, error) {
	if h.Store == nil {
		if !agent.Allows(server, tool) {
			return vault.Agent{}, ErrUnauthorized
		}
		return agent, nil
	}
	cur, ok := h.Store.ActiveAgent(agent.ID)
	if !ok {
		return vault.Agent{}, ErrRevoked
	}
	if !cur.Allows(server, tool) {
		return vault.Agent{}, ErrUnauthorized
	}
	return cur, nil
}

func (h *Hub) checkAuth(agent vault.Agent, server, tool string) error {
	_, err := h.checkAuthAgent(agent, server, tool)
	return err
}

// EnforceScopes immediately denies any pending approval whose agent (or any
// ancestor) is no longer authorised for the requested server and tool, or
// whose effective project scope became empty (deny-all).
func (h *Hub) EnforceScopes() {
	if h.Approvals == nil || h.Store == nil {
		return
	}
	h.Approvals.DenyMatching(func(p Pending) error {
		if p.prompt {
			return h.recheck(p)
		}
		cur, err := h.checkAuthAgent(vault.Agent{ID: p.AgentID()}, p.Server, p.Tool)
		if err != nil {
			return err
		}
		if cur.ProjectScope().DenyAll() {
			return ErrUnauthorized
		}
		if p.Server == "chats" && cur.SourceScope().DenyAll() {
			return ErrUnauthorized
		}
		return nil
	})
}

// canRetryAfterSend reports whether an in-flight call may be retried after a
// connection drop. Only tools explicitly marked read-only by the user qualify;
// mutating and unclassified tools (including untrusted upstream hints) are
// never retried automatically.
func canRetryAfterSend(cfg vault.Server, t *mcp.Tool) bool {
	if slices.Contains(cfg.WriteTools, t.Name) {
		return false
	}
	return slices.Contains(cfg.ReadTools, t.Name)
}

func (h *Hub) needsGate(cfg vault.Server) bool {
	return h.Gate != nil && !(cfg.Kind == "http" && localURL(cfg.URL))
}

// Approve queues a call a builtin decided to ask about from its arguments
// and waits for the user; no decision before the timeout denies.
func (h *Hub) Approve(ctx context.Context, agent vault.Agent, server, tool string, args json.RawMessage) error {
	return h.approve(ctx, agent, args, &Pending{Server: server, Tool: tool})
}

// ApprovePrompt queues an engine's permission prompt of the agent's session,
// bound to it, and waits for the user; no decision before the timeout
// denies. A prompt is not an MCP call, so the token's scopes do not apply,
// only that it is still valid. With questions (not nil), the prompt is an
// owner question: the queue shows them masked, and it returns the answers
// (question text → answer) instead of an allow.
func (h *Hub) ApprovePrompt(ctx context.Context, agent vault.Agent, session, engine, tool string, args json.RawMessage, questions []Question) (map[string]string, error) {
	p := Pending{Server: engine, Tool: tool, Session: session, prompt: true, asks: questions}
	if questions != nil {
		p.Questions = h.maskQuestions(questions)
	}
	err := h.approve(ctx, agent, args, &p)
	return p.Answers, err
}

// maskQuestions masks each text of the questions on its own, so the app gets
// them as structure, not as a masked JSON string.
func (h *Hub) maskQuestions(qs []Question) []Question {
	m := func(s string) string {
		if h.Redact != nil {
			return h.Redact(s)
		}
		return s
	}
	out := make([]Question, len(qs))
	for i, q := range qs {
		out[i] = Question{Question: m(q.Question), Header: m(q.Header), MultiSelect: q.MultiSelect, Options: make([]Option, len(q.Options))}
		for j, o := range q.Options {
			out[i].Options[j] = Option{Label: m(o.Label), Description: m(o.Description)}
		}
	}
	return out
}

// recheck is the authorization a queued call must still pass when decided.
func (h *Hub) recheck(p Pending) error {
	if p.prompt {
		if _, ok := h.Store.ActiveAgent(p.agentID); !ok {
			return ErrRevoked
		}
		return nil
	}
	_, err := h.checkAuthAgent(vault.Agent{ID: p.agentID}, p.Server, p.Tool)
	return err
}

// approve queues p, filled with the agent and the masked preview of args.
func (h *Hub) approve(ctx context.Context, agent vault.Agent, args json.RawMessage, p *Pending) error {
	start := time.Now()
	ctx, cancel := bindRequestDone(ctx)
	defer cancel()
	p.ID, p.Created, p.Agent, p.Args, p.agentID = newApprovalID(), time.Now().UTC(), agent.Name, h.preview(args), agent.ID
	h.Audit.Add(Event{Kind: "approval", Agent: agent.Name, Server: p.Server, Tool: p.Tool, Outcome: "pending", Approval: p.ID})
	err := h.Approvals.Request(ctx, p)
	// The token may be revoked or narrowed after its call was authenticated
	// but before it was queued, where RevokeAgent's denial does not reach it.
	if h.Store != nil {
		if aerr := h.recheck(*p); aerr != nil {
			err = aerr
		}
	}
	outcome := "ok"
	errDetail := ""
	switch {
	case errors.Is(err, ErrDenied), errors.Is(err, ErrRevoked), errors.Is(err, ErrUnauthorized):
		outcome = "denied"
	case errors.Is(err, ErrTimeout):
		outcome = "timeout"
	case errors.Is(err, ErrInterrupted):
		outcome = "interrupted"
		errDetail = "daemon stopped"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		outcome = "interrupted"
		errDetail = "agent disconnected"
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
			errDetail = cause.Error() // the caller said why it withdrew the call
		}
	case err != nil:
		outcome = "error"
		errDetail = err.Error()
	}
	h.Audit.Add(Event{Kind: "approval", Agent: agent.Name, Server: p.Server, Tool: p.Tool, Outcome: outcome, Error: errDetail, Millis: ms(start), Approval: p.ID})
	return err
}

// RevokeAgent revokes an agent with its descendants (with under set, only a
// descendant of under) and denies their pending calls.
func (h *Hub) RevokeAgent(nameOrID, under string) error {
	ids, err := h.Store.RevokeAgent(nameOrID, under)
	h.Approvals.DenyAgents(ids)
	return err
}

// liveConfig returns the server's current config: an agent session keeps the
// config it was built with, but approval changes must apply at once.
func (h *Hub) liveConfig(cfg vault.Server) vault.Server {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if u := h.ups[cfg.Name]; u != nil {
		return u.cfg
	}
	return cfg
}

func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

func (h *Hub) callBuiltin(ctx context.Context, agent vault.Agent, b Builtin, tool string, args json.RawMessage, toolUse string) (*mcp.CallToolResult, error) {
	start := time.Now()
	ctx, cancel := bindRequestDone(ctx)
	defer cancel()
	if err := requestCancelled(ctx); err != nil {
		msg := h.sanitizeDiag(err.Error())
		h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "error", Error: msg, Millis: ms(start), ArgBytes: len(args)})
		return errResult(msg), nil
	}
	if err := h.checkAuth(agent, b.Name(), tool); err != nil {
		msg := h.sanitizeDiag(err.Error())
		h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "denied", Error: msg, Millis: ms(start), ArgBytes: len(args)})
		return errResult(msg), nil
	}
	if ap, ok := b.(interface{ NeedsApproval(string) bool }); ok && ap.NeedsApproval(tool) {
		if err := h.approve(ctx, agent, args, &Pending{Server: b.Name(), Tool: tool, ToolUse: toolUse}); err != nil {
			return errResult(err.Error()), nil
		}
	}
	if g, ok := b.(interface{ Outbound() bool }); ok && g.Outbound() && h.Gate != nil {
		if err := h.Gate.Wait(ctx); err != nil {
			h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "blocked", Error: h.sanitizeDiag(err.Error()), Millis: ms(start), ArgBytes: len(args)})
			return errResult(h.sanitizeDiag(err.Error())), nil
		}
	}
	if err := requestCancelled(ctx); err != nil {
		msg := h.sanitizeDiag(ctx.Err().Error())
		h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "error", Error: msg, Millis: ms(start), ArgBytes: len(args)})
		return errResult(msg), nil
	}
	curAgent, err := h.checkAuthAgent(agent, b.Name(), tool)
	if err != nil {
		msg := h.sanitizeDiag(err.Error())
		h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "denied", Error: msg, Millis: ms(start), ArgBytes: len(args)})
		return errResult(msg), nil
	}
	res, err := b.Call(ctx, curAgent, tool, args)
	ev := Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "ok", Millis: ms(start), ArgBytes: len(args)}
	if err != nil {
		ev.Outcome, ev.Error = "error", h.sanitizeDiag(err.Error())
		if errors.Is(err, vault.ErrUnknownOutcome) {
			ev.Outcome = "unknown" // the builtin may have acted, e.g. typed into a session
		}
		h.Audit.Add(ev)
		return errResult(ev.Error), nil
	}
	if res != nil && res.IsError {
		ev.Outcome = "error"
	}
	h.Audit.Add(ev)
	return res, nil
}

// localURL reports whether an HTTP server lives on this Mac.
func localURL(u string) bool {
	return strings.HasPrefix(u, "http://127.0.0.1") || strings.HasPrefix(u, "http://localhost") || strings.HasPrefix(u, "http://[::1]")
}

// prepareUpstreamSend checks cancellation, live permissions, target config,
// approval policy, gate, and session readiness right before sending a call.
func (h *Hub) prepareUpstreamSend(ctx context.Context, agent vault.Agent, baseline vault.Server, t *mcp.Tool, approved bool, excludeSess *mcp.ClientSession) (*Upstream, *mcp.ClientSession, string, error) {
	if err := requestCancelled(ctx); err != nil {
		return nil, nil, "error", err
	}
	if err := h.checkAuth(agent, baseline.Name, t.Name); err != nil {
		return nil, nil, "denied", err
	}
	h.mu.RLock()
	u := h.ups[baseline.Name]
	var (
		state string
		uCfg  vault.Server
		sess  *mcp.ClientSession
	)
	if u != nil {
		state, uCfg, sess = u.State, u.cfg, u.session
	}
	h.mu.RUnlock()
	if u == nil {
		return nil, nil, "error", fmt.Errorf("server %s is not connected; call was not sent", baseline.Name)
	}
	if state == "disabled" || state == "draft" || !uCfg.Enabled || uCfg.Draft {
		return nil, nil, "denied", fmt.Errorf("server %s is disabled; call was not sent", baseline.Name)
	}
	if !sameConfig(baseline, uCfg) {
		return nil, nil, "denied", ErrTargetChanged
	}
	if !approved && NeedsApproval(uCfg, t) {
		return nil, nil, "denied", ErrPolicyChanged
	}
	if h.needsGate(uCfg) {
		if err := h.Gate.Check(); err != nil {
			return nil, nil, "blocked", err
		}
	}
	if state != "ready" || sess == nil || sess == excludeSess {
		return nil, nil, "error", fmt.Errorf("server %s is not connected; call was not sent", baseline.Name)
	}
	return u, sess, "", nil
}

func (h *Hub) callUpstream(ctx context.Context, agent vault.Agent, cfg vault.Server, t *mcp.Tool, args json.RawMessage, toolUse string) (*mcp.CallToolResult, error) {
	start := time.Now()
	ctx, cancel := bindRequestDone(ctx)
	defer cancel()

	logTool := func(outcome, detail string) {
		h.Audit.Add(Event{
			Kind:     "tool",
			Agent:    agent.Name,
			Server:   cfg.Name,
			Tool:     t.Name,
			Outcome:  outcome,
			Error:    h.sanitizeDiag(detail),
			Millis:   ms(start),
			ArgBytes: len(args),
		})
	}
	reject := func(outcome string, err error) (*mcp.CallToolResult, error) {
		msg := h.sanitizeDiag(err.Error())
		logTool(outcome, msg)
		return errResult(msg), nil
	}

	if err := requestCancelled(ctx); err != nil {
		return reject("error", err)
	}
	if err := h.checkAuth(agent, cfg.Name, t.Name); err != nil {
		return reject("denied", err)
	}

	baseline := h.liveConfig(cfg)
	if h.needsGate(baseline) {
		if err := h.Gate.Wait(ctx); err != nil {
			return reject("blocked", err)
		}
		if err := h.checkAuth(agent, cfg.Name, t.Name); err != nil {
			return reject("denied", err)
		}
	}

	cur := h.liveConfig(cfg)
	if !sameConfig(baseline, cur) {
		return reject("denied", ErrTargetChanged)
	}

	approved := false
	if NeedsApproval(cur, t) {
		if err := h.approve(ctx, agent, args, &Pending{Server: cfg.Name, Tool: t.Name, ToolUse: toolUse}); err != nil {
			outcome := "denied"
			switch {
			case errors.Is(err, ErrTimeout):
				outcome = "timeout"
			case !errors.Is(err, ErrDenied) && !errors.Is(err, ErrRevoked) && !errors.Is(err, ErrUnauthorized):
				outcome = "error"
			}
			return reject(outcome, err)
		}
		approved = true
	}

	// If the idle session already died before dispatch, reconnect once first:
	// this is confirmed non-delivery, not a retry of a sent call.
	h.mu.RLock()
	preU := h.ups[cfg.Name]
	preDead := preU != nil && preU.State == "ready" && preU.isDead() && sameConfig(baseline, preU.cfg)
	h.mu.RUnlock()
	if preDead {
		h.reconnectUpstream(ctx, cfg.Name, preU)
	}

	u, sess, outcome, err := h.prepareUpstreamSend(ctx, agent, baseline, t, approved, nil)
	if err != nil {
		return reject(outcome, err)
	}

	params := &mcp.CallToolParams{Name: t.Name}
	if len(args) > 0 {
		params.Arguments = args
	}
	res, staleSession, err := sendWithProbe(ctx, sess, params)
	if staleSession {
		// Confirmed non-delivery: reconnect and send once more, whatever the
		// tool does. prepareUpstreamSend rechecks auth, config, policy and gate.
		h.reconnectUpstream(ctx, cfg.Name, u)
		u2, sess2, out2, err2 := h.prepareUpstreamSend(ctx, agent, baseline, t, approved, sess)
		if err2 != nil {
			if out2 == "denied" || out2 == "blocked" {
				return reject(out2, err2)
			}
			return reject("error", fmt.Errorf("%s__%s was not sent: the server dropped the session and reconnecting failed (%w)", cfg.Name, t.Name, err2))
		}
		res, staleSession, err = sendWithProbe(ctx, sess2, params)
		if staleSession {
			h.reconnectAsync(cfg.Name, u2)
			return reject("error", fmt.Errorf("%s__%s was not sent: the server dropped the new session too (%w)", cfg.Name, t.Name, err))
		}
	} else if err != nil && errors.Is(err, mcp.ErrConnectionClosed) {
		h.mu.RLock()
		liveU := h.ups[cfg.Name]
		retryAllowed := liveU != nil && sameConfig(baseline, liveU.cfg) && canRetryAfterSend(liveU.cfg, t)
		h.mu.RUnlock()
		if retryAllowed && ctx.Err() == nil {
			h.reconnectUpstream(ctx, cfg.Name, u)
			u2, sess2, out2, err2 := h.prepareUpstreamSend(ctx, agent, baseline, t, approved, sess)
			if err2 != nil {
				if out2 == "denied" || out2 == "blocked" {
					return reject(out2, err2)
				}
				msg := fmt.Sprintf("outcome unknown: %s__%s lost connection and could not reconnect (%s)", cfg.Name, t.Name, h.sanitizeDiag(err2.Error()))
				logTool("unknown", msg)
				return errResult(msg), nil
			}
			if !canRetryAfterSend(u2.cfg, t) {
				return reject("denied", ErrPolicyChanged)
			}
			res, err = sess2.CallTool(ctx, params)
		} else {
			h.reconnectAsync(cfg.Name, u)
		}
	}

	if err != nil {
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			return reject("error", err)
		}
		msg := fmt.Sprintf("outcome unknown: %s__%s failed after dispatch (%s); the action may have been executed, do not retry without checking state", cfg.Name, t.Name, h.sanitizeDiag(err.Error()))
		logTool("unknown", msg)
		return errResult(msg), nil
	}
	if res.IsError {
		logTool("error", "")
		return res, nil
	}
	logTool("ok", "")
	return res, nil
}

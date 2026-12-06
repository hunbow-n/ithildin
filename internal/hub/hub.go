// Package hub connects to upstream MCP servers and exposes all their tools
// through one MCP endpoint, filtered per agent, with approvals for tools
// that change state.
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
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Version = "0.1.0"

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
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"` // connecting | ready | error | disabled | draft
	Error     string    `json:"error,omitempty"`
	Tools     int       `json:"tools"`
	ToolNames []string  `json:"tool_names,omitempty"`
	Since     time.Time `json:"since"`

	cfg     vault.Server
	session *mcp.ClientSession
	tools   []*mcp.Tool
}

// Hub owns upstream sessions.
type Hub struct {
	Store     *vault.Store
	Approvals *Approvals
	Audit     *Audit
	Gate      Gate
	LogDir    string

	mu       sync.RWMutex
	ups      map[string]*Upstream
	builtins map[string]Builtin
	connMu   sync.Mutex // serialises (re)connects per hub
}

func New(store *vault.Store, audit *Audit, gate Gate, logDir string) *Hub {
	return &Hub{
		Store: store, Audit: audit, Gate: gate, LogDir: logDir,
		Approvals: NewApprovals(),
		ups:       map[string]*Upstream{},
		builtins:  map[string]Builtin{},
	}
}

func (h *Hub) AddBuiltin(b Builtin) {
	h.mu.Lock()
	h.builtins[b.Name()] = b
	h.mu.Unlock()
}

// Sync connects new or changed servers and closes removed ones.
func (h *Hub) Sync(ctx context.Context) {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	st := h.Store.Snapshot()
	want := map[string]vault.Server{}
	for _, s := range st.Servers {
		want[s.Name] = s
	}
	h.mu.Lock()
	for name, u := range h.ups {
		cfg, ok := want[name]
		if !ok || !sameConfig(cfg, u.cfg) {
			if u.session != nil {
				_ = u.session.Close()
			}
			delete(h.ups, name)
		}
	}
	var todo []*Upstream
	for _, cfg := range st.Servers {
		if _, ok := h.ups[cfg.Name]; ok {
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
	h.mu.Unlock()

	var wg sync.WaitGroup
	for _, u := range todo {
		wg.Add(1)
		go func(u *Upstream) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			sess, tools, err := h.connect(cctx, u.cfg)
			h.mu.Lock()
			defer h.mu.Unlock()
			u.Since = time.Now().UTC()
			if err != nil {
				u.State, u.Error = "error", err.Error()
				h.Audit.Add(Event{Kind: "system", Server: u.Name, Outcome: "error", Error: err.Error()})
				return
			}
			u.session, u.tools, u.State, u.Error = sess, tools, "ready", ""
			u.Tools = len(tools)
			u.ToolNames = nil
			for _, t := range tools {
				u.ToolNames = append(u.ToolNames, t.Name)
			}
		}(u)
	}
	wg.Wait()
}

func sameConfig(a, b vault.Server) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Reconnect drops and re-opens one server.
func (h *Hub) Reconnect(ctx context.Context, name string) {
	h.mu.Lock()
	if u, ok := h.ups[name]; ok {
		if u.session != nil {
			_ = u.session.Close()
		}
		delete(h.ups, name)
	}
	h.mu.Unlock()
	h.Sync(ctx)
}

// Close ends all sessions.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, u := range h.ups {
		if u.session != nil {
			_ = u.session.Close()
		}
	}
}

// Status lists upstreams and builtins.
func (h *Hub) Status() []Upstream {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []Upstream
	for _, b := range h.builtins {
		names := []string{}
		for _, t := range b.Tools() {
			names = append(names, t.Name)
		}
		out = append(out, Upstream{Name: b.Name(), Kind: "builtin", State: "ready", Tools: len(names), ToolNames: names})
	}
	for _, u := range h.ups {
		out = append(out, *u)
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

func (h *Hub) connect(ctx context.Context, cfg vault.Server) (*mcp.ClientSession, []*mcp.Tool, error) {
	var transport mcp.Transport
	switch cfg.Kind {
	case "stdio":
		args := make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			v, err := h.Store.Resolve(a)
			if err != nil {
				return nil, nil, err
			}
			args[i] = v
		}
		cmd := exec.Command(cfg.Command, args...)
		env := []string{"PATH=" + childPath(cfg.Command), "HOME=" + os.Getenv("HOME"), "LANG=en_US.UTF-8"}
		if u := os.Getenv("USER"); u != "" {
			env = append(env, "USER="+u)
		}
		for k, v := range cfg.Env {
			rv, err := h.Store.Resolve(v)
			if err != nil {
				return nil, nil, err
			}
			env = append(env, k+"="+rv)
		}
		cmd.Env = env
		if h.LogDir != "" {
			if f, err := os.OpenFile(filepath.Join(h.LogDir, safeName(cfg.Name)+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				cmd.Stderr = f
			}
		}
		transport = &mcp.CommandTransport{Command: cmd}
	case "http":
		headers := map[string]string{}
		for k, v := range cfg.Headers {
			rv, err := h.Store.Resolve(v)
			if err != nil {
				return nil, nil, err
			}
			headers[k] = rv
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: &http.Client{Transport: headerRT{headers: headers, base: http.DefaultTransport}},
			MaxRetries: 1,
		}
	default:
		return nil, nil, fmt.Errorf("unsupported server kind %q", cfg.Kind)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ithildin", Version: Version}, nil)
	sess, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, nil, err
	}
	var tools []*mcp.Tool
	for t, err := range sess.Tools(ctx, nil) {
		if err != nil {
			_ = sess.Close()
			return nil, nil, err
		}
		tools = append(tools, t)
	}
	return sess, tools, nil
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
	return h.base.RoundTrip(r)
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
	switch cfg.Approval {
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

// ServerFor builds the MCP server an agent sees.
// Settle waits, up to max, while any server is still connecting.
func (h *Hub) Settle(ctx context.Context, max time.Duration) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		h.mu.RLock()
		busy := false
		for _, u := range h.ups {
			if u.State == "connecting" {
				busy = true
				break
			}
		}
		h.mu.RUnlock()
		if !busy {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (h *Hub) ServerFor(agent vault.Agent) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "ithildin", Title: "Ithildin", Version: Version}, &mcp.ServerOptions{
		Instructions: "Ithildin: one endpoint for the user's integrations. Tool names are <server>__<tool>. " +
			"Secrets are injected by Ithildin; never ask the user for keys or tokens. " +
			"Tools that change something wait for the user's approval in the Ithildin app; if a call is denied, do not retry it. " +
			"Use ithil__status to see which servers are connected. " +
			"The user's past conversations with every agent are archived: before starting a task that the user may have done before " +
			"(a report, a setup, a document, a recurring chore), call chats__search with the task in the user's words plus 2-4 variants, " +
			"read the best match with chats__get_thread, and follow how it was done then (sources, format, where the result was put). " +
			"Tell the user which past chat you used. Also search when the user refers to something discussed earlier.",
	})
	h.mu.RLock()
	defer h.mu.RUnlock()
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
				return h.callBuiltin(ctx, agent, b, orig, req.Params.Arguments)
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
				return h.callUpstream(ctx, agent, cfg, orig, req.Params.Arguments)
			})
		}
	}
	return srv
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

func preview(args json.RawMessage) string {
	s := string(args)
	if len(s) > 4000 {
		s = s[:4000] + "…"
	}
	return s
}

func (h *Hub) approve(ctx context.Context, agent vault.Agent, server, tool string, args json.RawMessage) error {
	start := time.Now()
	err := h.Approvals.Request(ctx, Pending{Agent: agent.Name, Server: server, Tool: tool, Args: preview(args)})
	outcome := "ok"
	switch {
	case errors.Is(err, ErrDenied):
		outcome = "denied"
	case errors.Is(err, ErrTimeout):
		outcome = "timeout"
	case err != nil:
		outcome = "error"
	}
	h.Audit.Add(Event{Kind: "approval", Agent: agent.Name, Server: server, Tool: tool, Outcome: outcome, Millis: ms(start)})
	return err
}

func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

func (h *Hub) callBuiltin(ctx context.Context, agent vault.Agent, b Builtin, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	start := time.Now()
	if ap, ok := b.(interface{ NeedsApproval(string) bool }); ok && ap.NeedsApproval(tool) {
		if err := h.approve(ctx, agent, b.Name(), tool, args); err != nil {
			return errResult(err.Error()), nil
		}
	}
	if g, ok := b.(interface{ Outbound() bool }); ok && g.Outbound() && h.Gate != nil {
		if err := h.Gate.Wait(ctx); err != nil {
			h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "blocked", Error: err.Error()})
			return errResult(err.Error()), nil
		}
	}
	res, err := b.Call(ctx, agent, tool, args)
	ev := Event{Kind: "tool", Agent: agent.Name, Server: b.Name(), Tool: tool, Outcome: "ok", Millis: ms(start), ArgBytes: len(args)}
	if err != nil {
		ev.Outcome, ev.Error = "error", err.Error()
		h.Audit.Add(ev)
		return errResult(err.Error()), nil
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

func (h *Hub) callUpstream(ctx context.Context, agent vault.Agent, cfg vault.Server, t *mcp.Tool, args json.RawMessage) (*mcp.CallToolResult, error) {
	start := time.Now()
	if h.Gate != nil && !(cfg.Kind == "http" && localURL(cfg.URL)) {
		if err := h.Gate.Wait(ctx); err != nil {
			h.Audit.Add(Event{Kind: "tool", Agent: agent.Name, Server: cfg.Name, Tool: t.Name, Outcome: "blocked", Error: err.Error()})
			return errResult(err.Error()), nil
		}
	}
	if NeedsApproval(cfg, t) {
		if err := h.approve(ctx, agent, cfg.Name, t.Name, args); err != nil {
			return errResult(err.Error()), nil
		}
	}
	h.mu.RLock()
	u := h.ups[cfg.Name]
	var sess *mcp.ClientSession
	if u != nil {
		sess = u.session
	}
	h.mu.RUnlock()
	if sess == nil {
		return errResult("server " + cfg.Name + " is not connected"), nil
	}
	params := &mcp.CallToolParams{Name: t.Name}
	if len(args) > 0 {
		params.Arguments = args
	}
	res, err := sess.CallTool(ctx, params)
	if err != nil && errors.Is(err, mcp.ErrConnectionClosed) {
		h.Reconnect(context.WithoutCancel(ctx), cfg.Name)
		h.mu.RLock()
		if u := h.ups[cfg.Name]; u != nil && u.session != nil {
			sess = u.session
		}
		h.mu.RUnlock()
		res, err = sess.CallTool(ctx, params)
	}
	ev := Event{Kind: "tool", Agent: agent.Name, Server: cfg.Name, Tool: t.Name, Outcome: "ok", Millis: ms(start), ArgBytes: len(args)}
	if err != nil {
		ev.Outcome, ev.Error = "error", err.Error()
		h.Audit.Add(ev)
		return errResult(err.Error()), nil
	}
	if res.IsError {
		ev.Outcome = "error"
	}
	h.Audit.Add(ev)
	return res, nil
}

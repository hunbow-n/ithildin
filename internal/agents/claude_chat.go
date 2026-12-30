package agents

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// claudeChatMinVersion is the Claude Code whose print-mode protocol the
// chat was verified on (spike #32); an older one is refused.
const claudeChatMinVersion = "2.1.352"

// chatCloseGrace is how long Close waits for Claude to exit after its
// stdin closes before it signals the process group.
var chatCloseGrace = 10 * time.Second

// ClaudeChatArgs are the claude arguments of a native chat: print mode with
// stream-json both ways and Ithildin as the SDK host that answers every
// permission prompt. No PermissionRequest hook: a hook and a host are asked
// at once and the first answer wins. Only user settings and the given MCP
// config load, as for sessions. thread is the Claude session id: a new one
// is given before the first turn, so the thread is known from the start;
// resume continues it. The name binds the process to the record in Claude's
// registry, as for --bg sessions. Claude echoes each user message, so the
// stream has the owner's turns in order. docs/OFFICE.md → Native chat.
func ClaudeChatArgs(s vault.Session, mcpConfig, settings, thread string, resume bool) []string {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--replay-user-messages", "--permission-prompt-tool", "stdio",
		"--mcp-config", mcpConfig, "--strict-mcp-config", "--setting-sources", "user", "--permission-mode", s.Mode,
		"--name", ClaudeSessionName(s.ID)}
	if resume {
		args = append(args, "--resume", thread)
	} else {
		args = append(args, "--session-id", thread)
	}
	if settings != "" {
		args = append(args, "--settings", settings)
	}
	if s.Restricted {
		args = append(args, "--restricted")
	}
	for _, f := range [][2]string{{"--model", s.Model}, {"--effort", s.Effort}, {"--append-system-prompt", s.Instructions}} {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	// --add-dir takes several values: each comes after its own flag, last.
	for _, d := range s.AddDirs {
		args = append(args, "--add-dir", d)
	}
	return args
}

// ChatWant is what the chat's process must report before its first turn. A
// settings file that fails validation is ignored silently in print mode, so
// the process is checked, not the files.
type ChatWant struct {
	Mode string   // permission mode
	MCP  []string // names of the MCP servers it loads, no more and no less
}

// ChatPermission is a tool call Claude asks the host to allow.
type ChatPermission struct {
	ToolUseID string
	Tool      string
	Input     json.RawMessage // the input as Claude will run it
}

// ChatHandler gets what a chat's process says.
type ChatHandler struct {
	// Event gets each line Claude writes but its control messages, in order,
	// on the chat's reader: it must not block.
	Event func(line json.RawMessage)
	// Permission decides a tool call: the input to run (nil: as asked), or
	// an error that denies it. ctx ends when Claude withdraws the prompt
	// (an interrupt) or the chat ends; then no answer goes back.
	Permission func(ctx context.Context, p ChatPermission) (json.RawMessage, error)
}

// ClaudeChat is one claude -p process that Ithildin drives as the SDK
// host: turns go in as user messages on stdin, and every permission prompt
// comes to the host and waits for its answer. One turn runs at a time.
type ClaudeChat struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	h     ChatHandler
	ctx   context.Context // ends with the process; permission handlers run under it
	end   context.CancelFunc
	done  chan struct{}
	wmu   sync.Mutex // one writer of stdin at a time

	mu      sync.Mutex
	err     error
	killed  error // why Kill ended the process; it becomes err
	busy    bool
	pid     int
	session string
	n       int
	replies map[string]chan chatReply     // the host's control requests waiting for Claude
	asks    map[string]context.CancelFunc // Claude's permission prompts waiting for the host
	stderr  tailBuffer
}

type chatReply struct {
	ok   bool
	body json.RawMessage
	err  string
}

// StartChat starts cmd, a claude with ClaudeChatArgs (directly or through
// a wrapper such as tunlock run), and checks before any turn that it is a
// Claude Code the chat was verified on, in the wanted permission mode, with
// exactly the wanted MCP servers. On a mismatch it ends the process.
func StartChat(ctx context.Context, cmd *exec.Cmd, want ChatWant, h ChatHandler) (*ClaudeChat, error) {
	if h.Event == nil || h.Permission == nil {
		return nil, errors.New("a chat needs an event and a permission handler")
	}
	c := &ClaudeChat{cmd: cmd, h: h, done: make(chan struct{}), replies: map[string]chan chatReply{}, asks: map[string]context.CancelFunc{}}
	c.ctx, c.end = context.WithCancel(context.Background())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// A pipe of its own rather than StdoutPipe: a tool command that keeps
	// Claude's stdout open must not keep the chat from seeing the exit.
	stdout, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	c.stdin = stdin
	cmd.Stdout, cmd.Stderr = w, &c.stderr
	// A group of its own, so Close can end a wrapper and the claude it runs.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	err = cmd.Start()
	w.Close()
	if err != nil {
		stdout.Close()
		c.end()
		return nil, err
	}
	go c.run(stdout)
	if err := c.check(ctx, want); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *ClaudeChat) check(ctx context.Context, want ChatWant) error {
	var in struct {
		Version string `json:"claude_code_version"`
		Mode    string `json:"current_permission_mode"`
		PID     int    `json:"pid"`
	}
	if err := c.control(ctx, "initialize", &in); err != nil {
		return err
	}
	if err := chatVersionOK(in.Version); err != nil {
		return err
	}
	if in.Mode != want.Mode {
		return fmt.Errorf("Claude Code runs the chat in permission mode %q, not %q; nothing was sent", in.Mode, want.Mode)
	}
	var st struct {
		Servers []struct {
			Name string `json:"name"`
		} `json:"mcpServers"`
	}
	if err := c.control(ctx, "mcp_status", &st); err != nil {
		return err
	}
	var got []string
	for _, s := range st.Servers {
		got = append(got, s.Name)
	}
	slices.Sort(got)
	exp := slices.Sorted(slices.Values(want.MCP))
	if !slices.Equal(got, exp) {
		return fmt.Errorf("Claude Code loaded MCP servers %q, not %q; nothing was sent", got, exp)
	}
	// A PermissionRequest hook would race the host for each prompt, and the
	// first answer wins. get_settings has the hooks of every settings source;
	// a plugin's hooks are not among them (checked before the start).
	var set struct {
		Effective struct {
			Hooks map[string]json.RawMessage `json:"hooks"`
		} `json:"effective"`
	}
	if err := c.control(ctx, "get_settings", &set); err != nil {
		return err
	}
	if _, ok := set.Effective.Hooks["PermissionRequest"]; ok {
		return errors.New("Claude Code settings define a PermissionRequest hook, which would answer permission prompts besides Ithildin; remove it to use the chat")
	}
	c.mu.Lock()
	c.pid = in.PID
	c.mu.Unlock()
	return nil
}

func chatVersionOK(v string) error {
	got := versionParts(v)
	if got == nil {
		return fmt.Errorf("cannot read the Claude Code version %q; the chat needs Claude Code %s or later", v, claudeChatMinVersion)
	}
	if slices.Compare(got, versionParts(claudeChatMinVersion)) < 0 {
		return fmt.Errorf("Claude Code %s is older than %s, the version the chat was checked on; update Claude Code", v, claudeChatMinVersion)
	}
	return nil
}

// Send starts a turn with text as the user's message. It refuses while a
// turn runs. An error wrapping vault.ErrUnknownOutcome means the text may
// have reached Claude: the caller must not send it again on its own.
func (c *ClaudeChat) Send(text string) error {
	if text == "" {
		return errors.New("the message is empty")
	}
	c.mu.Lock()
	switch {
	case c.closed():
		c.mu.Unlock()
		return c.gone()
	case c.busy:
		c.mu.Unlock()
		return errors.New("a turn is in progress; send again when it is over or interrupt it")
	}
	c.busy = true
	c.mu.Unlock()
	err := c.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		return fmt.Errorf("%w: %v", vault.ErrUnknownOutcome, err)
	}
	return nil
}

// Busy reports whether a turn runs.
func (c *ClaudeChat) Busy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.busy
}

// Interrupt ends the running turn; the process stays for the next one.
func (c *ClaudeChat) Interrupt(ctx context.Context) error {
	return c.control(ctx, "interrupt", nil)
}

// Close ends the chat: it closes stdin, which denies a prompt that waits,
// and lets Claude save its session; a process still running after
// chatCloseGrace gets SIGTERM, then SIGKILL, as a group.
func (c *ClaudeChat) Close() error {
	// Not under wmu: a write stuck on a Claude that stopped reading would
	// hold it forever; closing the pipe fails that write instead.
	_ = c.stdin.Close()
	for _, sig := range []syscall.Signal{0, syscall.SIGTERM, syscall.SIGKILL} {
		if sig != 0 {
			_ = syscall.Kill(-c.cmd.Process.Pid, sig)
		}
		select {
		case <-c.done:
			return nil
		case <-time.After(chatCloseGrace):
		}
	}
	<-c.done
	return nil
}

// Kill ends the chat's process group at once, with why as its error: for
// a chat that must not run on.
func (c *ClaudeChat) Kill(why error) {
	c.mu.Lock()
	if c.killed == nil {
		c.killed = why
	}
	c.mu.Unlock()
	_ = c.stdin.Close()
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
}

// Done is closed once the process has exited.
func (c *ClaudeChat) Done() <-chan struct{} { return c.done }

// Err is why the process ended, once Done is closed.
func (c *ClaudeChat) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// PID is Claude's own process (not a wrapper's), as Claude reported it.
func (c *ClaudeChat) PID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pid
}

// SessionID is the Claude session the chat writes, once Claude named it
// (with its first turn); a resume continues it.
func (c *ClaudeChat) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

func (c *ClaudeChat) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *ClaudeChat) gone() error {
	if err := c.Err(); err != nil {
		return fmt.Errorf("the chat's Claude process ended: %w", err)
	}
	return errors.New("the chat's Claude process ended")
}

func (c *ClaudeChat) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.stdin.Write(append(b, '\n'))
	return err
}

// control sends the host's control request and waits for Claude's reply;
// out, when set, gets the reply's body.
func (c *ClaudeChat) control(ctx context.Context, subtype string, out any) error {
	ch := make(chan chatReply, 1)
	c.mu.Lock()
	if c.closed() {
		c.mu.Unlock()
		return c.gone()
	}
	c.n++
	id := "ithildin-" + strconv.Itoa(c.n)
	c.replies[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.replies, id)
		c.mu.Unlock()
	}()
	if err := c.write(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": subtype}}); err != nil {
		return fmt.Errorf("Claude Code did not take %s: %w", subtype, err)
	}
	select {
	case r := <-ch:
		switch {
		case !r.ok:
			return fmt.Errorf("Claude Code refused %s: %s", subtype, r.err)
		case out != nil:
			if err := json.Unmarshal(r.body, out); err != nil {
				return fmt.Errorf("cannot read Claude Code's reply to %s: %w", subtype, err)
			}
		}
		return nil
	case <-c.done:
		return c.gone()
	case <-ctx.Done():
		return fmt.Errorf("no reply from Claude Code to %s: %w", subtype, ctx.Err())
	}
}

type chatLine struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  *struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
		Error     string          `json:"error"`
	} `json:"response"`
	SessionID string `json:"session_id"`
}

// chatDrain is how long the chat still reads after its process exited.
var chatDrain = 2 * time.Second

func (c *ClaudeChat) run(stdout *os.File) {
	read := make(chan struct{})
	go func() {
		defer close(read)
		r := bufio.NewReaderSize(stdout, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				c.line(line)
			}
			if err != nil {
				return
			}
		}
	}()
	werr := c.cmd.Wait()
	select {
	case <-read:
	case <-time.After(chatDrain): // a descendant holds the pipe open
	}
	stdout.Close()
	<-read
	c.mu.Lock()
	if c.killed != nil {
		werr = c.killed
	}
	if werr != nil {
		c.err = werr
		if t := c.stderr.String(); t != "" {
			c.err = fmt.Errorf("%w: %s", werr, t)
		}
	}
	c.busy = false
	c.mu.Unlock()
	c.end() // withdraws every prompt in flight
	close(c.done)
}

func (c *ClaudeChat) line(line []byte) {
	var m chatLine
	if json.Unmarshal(line, &m) != nil {
		return // not the protocol: Claude prints nothing else on stdout
	}
	switch m.Type {
	case "control_response":
		if m.Response == nil {
			return
		}
		c.mu.Lock()
		ch := c.replies[m.Response.RequestID]
		c.mu.Unlock()
		if ch != nil {
			select { // a second reply to one request is dropped
			case ch <- chatReply{ok: m.Response.Subtype == "success", body: m.Response.Response, err: m.Response.Error}:
			default:
			}
		}
		return
	case "control_request":
		c.request(m.RequestID, m.Request)
		return
	case "control_cancel_request":
		c.mu.Lock()
		cancel := c.asks[m.RequestID]
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	c.mu.Lock()
	if m.SessionID != "" {
		c.session = m.SessionID
	}
	if m.Type == "result" {
		c.busy = false
	}
	c.mu.Unlock()
	c.h.Event(json.RawMessage(slices.Clone(line)))
}

// request answers Claude's control request. Only permission prompts are
// the host's; anything else is refused so that Claude does not wait on it.
func (c *ClaudeChat) request(id string, raw json.RawMessage) {
	var req struct {
		Subtype   string          `json:"subtype"`
		Tool      string          `json:"tool_name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.Subtype != "can_use_tool" {
		_ = c.write(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": id, "error": "Ithildin does not answer " + strconv.Quote(req.Subtype)}})
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	c.mu.Lock()
	c.asks[id] = cancel
	c.mu.Unlock()
	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.asks, id)
			c.mu.Unlock()
			cancel()
		}()
		decision := map[string]any{"behavior": "allow"}
		if len(req.Input) == 0 || req.Input[0] != '{' {
			decision = map[string]any{"behavior": "deny", "message": "Ithildin cannot read the tool's input"}
		} else if updated, err := c.h.Permission(ctx, ChatPermission{ToolUseID: req.ToolUseID, Tool: req.Tool, Input: req.Input}); err != nil {
			decision = map[string]any{"behavior": "deny", "message": err.Error()}
		} else if updated != nil {
			decision["updatedInput"] = updated
		} else {
			// The SDK host's allow carries the input; this is Claude's own.
			decision["updatedInput"] = req.Input
		}
		if ctx.Err() != nil {
			return // withdrawn by Claude or the chat ended: nobody waits
		}
		_ = c.write(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "success", "request_id": id, "response": decision}})
	}()
}

// tailBuffer keeps the last line of what a process wrote, for its error.
type tailBuffer struct {
	mu   sync.Mutex
	last []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = append(t.last, p...)
	if len(t.last) > 4096 {
		t.last = t.last[len(t.last)-4096:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return lastLine(string(t.last))
}

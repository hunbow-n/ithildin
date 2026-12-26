package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"
)

// Pending is a tool call waiting for the user's decision.
type Pending struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"`
	Server  string    `json:"server"`
	Tool    string    `json:"tool"`
	Args    string    `json:"args"` // truncated preview for the app
	Created time.Time `json:"created"`
	Session string    `json:"session,omitempty"` // "<source>:<id>" of the agent session, once known
	ToolUse string    `json:"-"`                 // the agent's own call id (Claude Code's claudecode/toolUseId)
	agentID string
	prompt  bool // an engine's permission prompt, not an MCP call
}

// AgentID is the ID of the token that made the call.
func (p Pending) AgentID() string { return p.agentID }

// Approvals queues tool calls that need confirmation.
type Approvals struct {
	mu      sync.Mutex
	pending map[string]*waiter
	subs    map[chan struct{}]bool
	Timeout time.Duration
}

type waiter struct {
	p  Pending
	ch chan error
}

var ErrDenied = errors.New("denied by the user in Ithildin")
var ErrTimeout = errors.New("no decision in Ithildin before the timeout")
var ErrRevoked = errors.New("the agent's Ithildin token was revoked or has expired")
var ErrInterrupted = errors.New("interrupted by Ithildin restart")

func newApprovalID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func NewApprovals() *Approvals {
	return &Approvals{pending: map[string]*waiter{}, subs: map[chan struct{}]bool{}, Timeout: 5 * time.Minute}
}

// Request blocks until the user allows or denies the call. It fills p.ID and p.Created if empty.
func (a *Approvals) Request(ctx context.Context, p *Pending) error {
	if p.ID == "" {
		p.ID = newApprovalID()
	}
	if p.Created.IsZero() {
		p.Created = time.Now().UTC()
	}
	w := &waiter{p: *p, ch: make(chan error, 1)}
	a.mu.Lock()
	a.pending[p.ID] = w
	a.mu.Unlock()
	a.notify()
	defer func() {
		a.mu.Lock()
		delete(a.pending, p.ID)
		a.mu.Unlock()
		a.notify()
	}()
	t := time.NewTimer(a.Timeout)
	defer t.Stop()
	select {
	case err := <-w.ch:
		return err
	case <-t.C:
		return a.withdraw(p.ID, w, ErrTimeout)
	case <-ctx.Done():
		return a.withdraw(p.ID, w, ctx.Err())
	}
}

func verdict(allow bool) error {
	if allow {
		return nil
	}
	return ErrDenied
}

// withdraw takes a timed-out or cancelled call off the queue. If Decide took
// it first, the decider was told it counted, so its decision stands.
func (a *Approvals) withdraw(id string, w *waiter, err error) error {
	a.mu.Lock()
	_, queued := a.pending[id]
	delete(a.pending, id)
	a.mu.Unlock()
	if queued {
		return err
	}
	return <-w.ch
}

// Decide resolves a pending call. The first decision wins: the call leaves
// the queue at once, so a second one (app, notification or CLI) gets false.
func (a *Approvals) Decide(id string, allow bool) bool {
	a.mu.Lock()
	w, ok := a.pending[id]
	delete(a.pending, id)
	a.mu.Unlock()
	if !ok {
		return false
	}
	w.ch <- verdict(allow) // buffered, and only the one Decide that removed the call sends
	return true
}

// DenyAgents denies the pending calls of these agents.
func (a *Approvals) DenyAgents(ids []string) {
	a.mu.Lock()
	var ws []*waiter
	for id, w := range a.pending {
		if slices.Contains(ids, w.p.agentID) {
			delete(a.pending, id)
			ws = append(ws, w)
		}
	}
	a.mu.Unlock()
	for _, w := range ws {
		w.ch <- ErrDenied
	}
}

// DenyMatching removes every pending call for which match returns a non-nil
// error and resolves it with that error.
func (a *Approvals) DenyMatching(match func(Pending) error) {
	type hit struct {
		w   *waiter
		err error
	}
	a.mu.Lock()
	var hits []hit
	for id, w := range a.pending {
		if err := match(w.p); err != nil {
			delete(a.pending, id)
			hits = append(hits, hit{w: w, err: err})
		}
	}
	a.mu.Unlock()
	for _, h := range hits {
		h.w.ch <- h.err
	}
	if len(hits) > 0 {
		a.notify()
	}
}

// InterruptAll cancels every pending call when the daemon is shutting down.
func (a *Approvals) InterruptAll() {
	a.mu.Lock()
	ws := make([]*waiter, 0, len(a.pending))
	for id, w := range a.pending {
		delete(a.pending, id)
		ws = append(ws, w)
	}
	a.mu.Unlock()
	for _, w := range ws {
		w.ch <- ErrInterrupted
	}
	if len(ws) > 0 {
		a.notify()
	}
}

// Bind remembers the session a pending call came from. The first binding
// stays; it goes away with the call.
func (a *Approvals) Bind(id, session string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w := a.pending[id]; w != nil && w.p.Session == "" {
		w.p.Session = session
	}
}

// List returns pending calls, oldest first.
func (a *Approvals) List() []Pending {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Pending, 0, len(a.pending))
	for _, w := range a.pending {
		out = append(out, w.p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// Subscribe returns a channel that receives a value when the queue changes.
func (a *Approvals) Subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	a.subs[ch] = true
	a.mu.Unlock()
	return ch, func() {
		a.mu.Lock()
		delete(a.subs, ch)
		a.mu.Unlock()
	}
}

func (a *Approvals) notify() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

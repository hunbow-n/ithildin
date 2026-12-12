package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"
)

// Pending is a tool call waiting for the user's decision.
type Pending struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"`
	AgentID string    `json:"-"` // names are not unique; the own-request check needs both
	Server  string    `json:"server"`
	Tool    string    `json:"tool"`
	Args    string    `json:"args"` // truncated preview for the app
	Created time.Time `json:"created"`
}

// Approvals queues tool calls that need confirmation.
type Approvals struct {
	mu      sync.Mutex
	pending map[string]*waiter
	subs    map[chan struct{}]bool
	Timeout time.Duration
}

type waiter struct {
	p  Pending
	ch chan Decision
}

// Decision is the answer to a pending call and who gave it: "app" for the
// admin token (app or CLI), "agent:<name>" for a client with the right.
type Decision struct {
	Allow bool
	By    string
}

var ErrDenied = errors.New("denied by the user in Ithildin")
var ErrTimeout = errors.New("no decision in Ithildin before the timeout")

func NewApprovals() *Approvals {
	return &Approvals{pending: map[string]*waiter{}, subs: map[chan struct{}]bool{}, Timeout: 5 * time.Minute}
}

// Request blocks until the user allows or denies the call and returns who
// decided; By is empty on a timeout or a cancelled call.
func (a *Approvals) Request(ctx context.Context, p Pending) (string, error) {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	p.ID = hex.EncodeToString(b)
	p.Created = time.Now().UTC()
	w := &waiter{p: p, ch: make(chan Decision, 1)}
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
	case d := <-w.ch:
		if d.Allow {
			return d.By, nil
		}
		return d.By, ErrDenied
	case <-t.C:
		return "", ErrTimeout
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Get returns a pending call by ID.
func (a *Approvals) Get(id string) (Pending, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.pending[id]
	if !ok {
		return Pending{}, false
	}
	return w.p, true
}

// Decide resolves a pending call. The first decision wins: the call leaves
// the queue at once, so a second decider (the app or a client) gets false.
func (a *Approvals) Decide(id string, d Decision) bool {
	a.mu.Lock()
	w, ok := a.pending[id]
	delete(a.pending, id)
	a.mu.Unlock()
	if !ok {
		return false
	}
	w.ch <- d // buffered and sent once: the call is no longer in the queue
	a.notify()
	return true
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

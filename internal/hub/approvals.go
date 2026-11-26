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
	ch chan bool
}

var ErrDenied = errors.New("denied by the user in Sigilbox")
var ErrTimeout = errors.New("no decision in Sigilbox before the timeout")

func NewApprovals() *Approvals {
	return &Approvals{pending: map[string]*waiter{}, subs: map[chan struct{}]bool{}, Timeout: 5 * time.Minute}
}

// Request blocks until the user allows or denies the call.
func (a *Approvals) Request(ctx context.Context, p Pending) error {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	p.ID = hex.EncodeToString(b)
	p.Created = time.Now().UTC()
	w := &waiter{p: p, ch: make(chan bool, 1)}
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
	case ok := <-w.ch:
		if ok {
			return nil
		}
		return ErrDenied
	case <-t.C:
		return ErrTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Decide resolves a pending call.
func (a *Approvals) Decide(id string, allow bool) bool {
	a.mu.Lock()
	w, ok := a.pending[id]
	a.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case w.ch <- allow:
	default:
	}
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

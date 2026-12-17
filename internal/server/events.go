package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// SessionEvent is one session's state in GET /events: ids and state only,
// details come from chats__active.
type SessionEvent struct {
	Session    string    `json:"session"` // "<source>:<id>"
	State      string    `json:"state"`   // working | waiting | paused | ended
	Activity   string    `json:"activity,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	WaitingFor string    `json:"waiting_for,omitempty"`
	StateSince time.Time `json:"state_since,omitzero"`
	Approval   string    `json:"approval,omitempty"`
}

// Variables so tests can run faster.
var (
	eventStep = 2 * time.Second  // how often sessions and the token are checked
	eventPing = 25 * time.Second // a quiet stream gets a comment this often
)

// eventBuffer is how many events a subscriber may lag behind before it is
// dropped; it reconnects and gets a fresh snapshot.
const eventBuffer = 256

// sessionWatch polls running sessions for GET /events subscribers: only while
// one is connected, every eventStep, and at once when the approval queue
// changes. All subscribers share one poll.
type sessionWatch struct {
	mu   sync.Mutex
	subs map[chan SessionEvent]bool
	last map[string]SessionEvent
	stop chan struct{} // the running poll's; nil while none runs
}

// subscribe returns a channel that gets every current session, then each
// change. It is closed when the daemon stops or the subscriber lags.
func (d *Daemon) subscribe() (<-chan SessionEvent, func()) {
	w := &d.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	ch := make(chan SessionEvent, eventBuffer+len(w.last)) // the snapshot never blocks under the lock
	if w.subs == nil {
		w.subs = map[chan SessionEvent]bool{}
	}
	if w.stop == nil {
		w.stop, w.last = make(chan struct{}), map[string]SessionEvent{}
		go d.watchSessions(w.stop)
	}
	for _, ev := range sortedEvents(w.last) {
		ch <- ev
	}
	w.subs[ch] = true
	return ch, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.subs[ch] {
			delete(w.subs, ch)
			w.idle()
		}
	}
}

// idle stops the poll when no subscriber is left. Called with mu held.
func (w *sessionWatch) idle() {
	if len(w.subs) == 0 && w.stop != nil {
		close(w.stop)
		w.stop, w.last = nil, nil
	}
}

// stopEvents ends every stream; the daemon is shutting down.
func (d *Daemon) stopEvents() {
	w := &d.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch := range w.subs {
		delete(w.subs, ch)
		close(ch)
	}
	w.idle()
}

func (d *Daemon) watchSessions(stop chan struct{}) {
	changed, cancel := d.Hub.Approvals.Subscribe()
	defer cancel()
	t := time.NewTicker(eventStep)
	defer t.Stop()
	for {
		// The approval mark comes from markApprovals; ask is left out of
		// events, so its masking in d.sessions is not needed here.
		ss := markApprovals(d.Live.Sessions(context.Background()), d.Hub.Approvals.List(), d.Hub.Approvals.Timeout, d.Hub.Approvals.Bind)
		if !d.watch.publish(stop, ss) {
			return
		}
		select {
		case <-stop:
			return
		case <-t.C:
		case <-changed:
		}
	}
}

// publish sends the changes since the last poll; false when this poll was
// stopped meanwhile.
func (w *sessionWatch) publish(stop chan struct{}, ss []chats.Session) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stop != stop {
		return false
	}
	var evs []SessionEvent
	w.last, evs = diffSessions(w.last, ss)
	for _, ev := range evs {
		for ch := range w.subs {
			select {
			case ch <- ev:
			default:
				delete(w.subs, ch)
				close(ch)
			}
		}
	}
	w.idle()
	return w.stop == stop
}

// diffSessions returns the new state and the events that lead to it: new and
// changed sessions, then ended ones. Last and the title are not compared, so
// a transcript write alone sends nothing.
func diffSessions(prev map[string]SessionEvent, ss []chats.Session) (map[string]SessionEvent, []SessionEvent) {
	next := make(map[string]SessionEvent, len(ss))
	var out []SessionEvent
	for _, s := range ss {
		ev := SessionEvent{Session: s.Source + ":" + s.ID, State: s.State, Activity: s.Activity, Tool: s.Tool,
			WaitingFor: s.WaitingFor, StateSince: s.StateSince, Approval: s.Approval}
		next[ev.Session] = ev
		if p, ok := prev[ev.Session]; !ok || p != ev {
			out = append(out, ev)
		}
	}
	var ended []string
	for k := range prev {
		if _, ok := next[k]; !ok {
			ended = append(ended, k)
		}
	}
	sort.Strings(ended)
	for _, k := range ended {
		out = append(out, SessionEvent{Session: k, State: "ended"})
	}
	return next, out
}

func sortedEvents(m map[string]SessionEvent) []SessionEvent {
	out := make([]SessionEvent, 0, len(m))
	for _, ev := range m {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Session < out[j].Session })
	return out
}

func canWatchSessions(a vault.Agent) bool { return a.Allows("chats", "active") }

// events streams session events as server-sent events to an agent token with
// the chats scope. The token is checked again every eventStep, so revoking it
// ends the stream.
func (d *Daemon) events(w http.ResponseWriter, r *http.Request) {
	a, _ := r.Context().Value(ctxKey{}).(vault.Agent)
	if !canWatchSessions(a) {
		http.Error(w, "the token has no chats scope", http.StatusForbidden)
		return
	}
	if d.Live == nil {
		http.Error(w, "live sessions are not available: the chat archive is off", http.StatusServiceUnavailable)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is not supported", http.StatusInternalServerError)
		return
	}
	ch, cancel := d.subscribe()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	// An agent system also gets the calls of its own tokens that wait for
	// approval, whenever the queue changes; they need not map to a session.
	var queue <-chan struct{}
	var stopApprovals func()
	unsubscribeApprovals := func() {
		if stopApprovals != nil {
			stopApprovals()
			stopApprovals = nil
		}
		queue = nil
	}
	defer unsubscribeApprovals()
	last := ""
	sendApprovals := func(cur vault.Agent) error {
		b, _ := json.Marshal(d.agentApprovals(cur))
		if string(b) == last {
			return nil
		}
		last = string(b)
		_, err := fmt.Fprintf(w, "event: approvals\ndata: %s\n\n", b)
		return err
	}
	if a.Allows("ithil", "agent_approvals") {
		changed, stop := d.Hub.Approvals.Subscribe()
		stopApprovals = stop
		queue = changed
		if sendApprovals(a) != nil {
			return
		}
		fl.Flush()
	}
	tok := bearer(r)
	curAgent := func() (vault.Agent, bool) {
		cur, err := d.Store.Authenticate(tok)
		return cur, err == nil
	}
	check := time.NewTicker(eventStep)
	defer check.Stop()
	wrote := time.Now()
	for {
		scopesCh := d.scopesChangedCh()
		select {
		case <-r.Context().Done():
			return
		case <-scopesCh:
			cur, ok := curAgent()
			if !ok || !canWatchSessions(cur) {
				return
			}
			if !cur.Allows("ithil", "agent_approvals") {
				unsubscribeApprovals()
			}
			continue
		case ev, ok := <-ch:
			if !ok {
				return
			}
			cur, ok := curAgent()
			if !ok || !canWatchSessions(cur) {
				return
			}
			b, _ := json.Marshal(ev)
			if _, err := fmt.Fprintf(w, "event: session\ndata: %s\n\n", b); err != nil {
				return
			}
		case <-queue:
			cur, ok := curAgent()
			if !ok || !canWatchSessions(cur) {
				return
			}
			if !cur.Allows("ithil", "agent_approvals") {
				unsubscribeApprovals()
				continue
			}
			if sendApprovals(cur) != nil {
				return
			}
		case <-check.C:
			cur, ok := curAgent()
			if !ok || !canWatchSessions(cur) {
				return
			}
			if !cur.Allows("ithil", "agent_approvals") {
				unsubscribeApprovals()
			}
			if time.Since(wrote) < eventPing {
				continue
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
		}
		fl.Flush()
		wrote = time.Now()
	}
}

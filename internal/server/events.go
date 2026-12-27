package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// SessionEvent is one session's state in GET /events: ids and state only,
// details come from chats__active.
type SessionEvent struct {
	Session    string    `json:"session"`          // "<source>:<id>"; kept for clients written before key
	Key        string    `json:"key"`              // the same "<source>:<id>", named as in chats__active
	State      string    `json:"state"`            // working | waiting | paused | ended
	Thread     int64     `json:"thread,omitempty"` // archive id once the thread is imported
	Activity   string    `json:"activity,omitempty"`
	Tool       string    `json:"tool,omitempty"`
	WaitingFor string    `json:"waiting_for,omitempty"`
	StateSince time.Time `json:"state_since,omitzero"`
	Approval   string    `json:"approval,omitempty"`
	Agent      string    `json:"agent,omitempty"` // Ithildin agent of a session started through Ithildin
}

// Variables so tests can run faster.
var (
	eventStep = 2 * time.Second  // how often sessions and the token are checked
	eventPing = 25 * time.Second // a quiet stream gets a comment this often
)

// eventBuffer is how many events a subscriber may lag behind before it is
// dropped; it reconnects and gets a fresh snapshot.
const eventBuffer = 256

type watchedEvent struct {
	ev         SessionEvent
	projectKey string
	source     string
}

// sessionWatch polls running sessions for GET /events subscribers: only while
// one is connected, every eventStep, and at once when the approval queue
// changes. All subscribers share one poll.
type sessionWatch struct {
	mu   sync.Mutex
	subs map[chan watchedEvent]bool
	last map[string]watchedEvent
	stop chan struct{} // the running poll's; nil while none runs
}

func (w *sessionWatch) projectKeyOf(sessionRef string) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if wev, ok := w.last[sessionRef]; ok {
		return wev.projectKey, true
	}
	return "", false
}

// subscribe returns a channel that gets every current session, then each
// change. It is closed when the daemon stops or the subscriber lags.
func (d *Daemon) subscribe() (<-chan watchedEvent, func()) {
	w := &d.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	ch := make(chan watchedEvent, eventBuffer+len(w.last)) // the snapshot never blocks under the lock
	if w.subs == nil {
		w.subs = map[chan watchedEvent]bool{}
	}
	if w.stop == nil {
		w.stop, w.last = make(chan struct{}), map[string]watchedEvent{}
		go d.watchSessions(w.stop)
	}
	for _, ev := range sortedWatchedEvents(w.last) {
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
		ss := d.markApprovals(d.Live.Sessions(context.Background()))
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
	var evs []watchedEvent
	w.last, evs = diffWatchedSessions(w.last, ss)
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

// diffWatchedSessions returns the new state and the events that lead to it:
// new and changed sessions (including late projectKey binding or project
// reassignment), then ended ones carrying the session's last projectKey.
func diffWatchedSessions(prev map[string]watchedEvent, ss []chats.Session) (map[string]watchedEvent, []watchedEvent) {
	next := make(map[string]watchedEvent, len(ss))
	var out []watchedEvent
	for _, s := range ss {
		cur := watchedEvent{
			ev: SessionEvent{
				Session: s.Source + ":" + s.ID, Key: s.Source + ":" + s.ID, State: s.State, Thread: s.Thread, Activity: s.Activity, Tool: s.Tool,
				WaitingFor: s.WaitingFor, StateSince: s.StateSince, Approval: s.Approval, Agent: s.Agent,
			},
			projectKey: s.ProjectKey,
			source:     s.Source,
		}
		next[cur.ev.Session] = cur
		p, ok := prev[cur.ev.Session]
		if !ok {
			out = append(out, cur)
			continue
		}
		if p.projectKey != "" && p.projectKey != cur.projectKey {
			// Session moved to another project (e.g. after Regroup): let
			// clients restricted to the old project drop it cleanly.
			out = append(out, watchedEvent{
				ev:         SessionEvent{Session: cur.ev.Session, Key: cur.ev.Session, State: "ended"},
				projectKey: p.projectKey,
				source:     p.source,
			})
			out = append(out, cur)
			continue
		}
		if p != cur {
			out = append(out, cur)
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
		out = append(out, watchedEvent{
			ev:         SessionEvent{Session: k, Key: k, State: "ended"},
			projectKey: prev[k].projectKey,
			source:     prev[k].source,
		})
	}
	return next, out
}

// diffSessions returns the new state and the events that lead to it: new and
// changed sessions, then ended ones. Last and the title are not compared, so
// a transcript write alone sends nothing; the thread binding late is a change.
func diffSessions(prev map[string]SessionEvent, ss []chats.Session) (map[string]SessionEvent, []SessionEvent) {
	wprev := make(map[string]watchedEvent, len(prev))
	for k, ev := range prev {
		src, _, _ := strings.Cut(ev.Session, ":")
		wprev[k] = watchedEvent{ev: ev, source: src}
	}
	wnext, wevs := diffWatchedSessions(wprev, ss)
	next := make(map[string]SessionEvent, len(wnext))
	for k, wev := range wnext {
		next[k] = wev.ev
	}
	out := make([]SessionEvent, len(wevs))
	for i, wev := range wevs {
		out[i] = wev.ev
	}
	return next, out
}

func sortedWatchedEvents(m map[string]watchedEvent) []watchedEvent {
	out := make([]watchedEvent, 0, len(m))
	for _, ev := range m {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ev.Session < out[j].ev.Session })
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
	initialScope := a.ProjectScope()
	initialSourceScope := a.SourceScope()
	scopesCh := d.scopesChangedCh()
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
		if err != nil || !canWatchSessions(cur) || !cur.ProjectScope().Equal(initialScope) || !cur.SourceScope().Equal(initialSourceScope) {
			return vault.Agent{}, false
		}
		return cur, true
	}
	check := time.NewTicker(eventStep)
	defer check.Stop()
	wrote := time.Now()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-scopesCh:
			scopesCh = d.scopesChangedCh()
			cur, ok := curAgent()
			if !ok {
				return
			}
			if !cur.Allows("ithil", "agent_approvals") {
				unsubscribeApprovals()
			}
			continue
		case wev, ok := <-ch:
			if !ok {
				return
			}
			cur, ok := curAgent()
			if !ok {
				return
			}
			if !cur.AllowsProject(wev.projectKey) || !cur.AllowsSource(wev.source) {
				continue
			}
			b, _ := json.Marshal(wev.ev)
			if _, err := fmt.Fprintf(w, "event: session\ndata: %s\n\n", b); err != nil {
				return
			}
		case <-queue:
			cur, ok := curAgent()
			if !ok {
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
			if !ok {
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

package builtin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/rules"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Engine runs agent sessions of one kind. It gets the record with the
// session's token and must pass it to the session the way the engine reads
// it (docs/OFFICE.md → How a session gets its token). Start sets the
// engine's fields of the record (EngineID, Profile). Resume continues the
// session with the parameters it started with: changing them would make a
// copy under another handle.
type Engine interface {
	Start(ctx context.Context, s *vault.Session, prompt string) error
	Resume(ctx context.Context, s vault.Session, prompt string) error
	Stop(ctx context.Context, s vault.Session) error
	Running(ctx context.Context, s vault.Session) (bool, error)
	// Input types text into the running session as the user. It types only
	// into a session that waits for its next task and returns an error
	// without typing otherwise; an error wrapping vault.ErrUnknownOutcome
	// means the text may have arrived.
	Input(ctx context.Context, s vault.Session, text string) error
	// Waiting checks that the session's live process runs run, the engine's
	// id of the conversation a permission prompt names, and reports whether
	// the engine waits for an answer there.
	Waiting(ctx context.Context, s vault.Session, run string) (bool, error)
	// CheckRoute repeats the route check of a start and starts nothing.
	CheckRoute(ctx context.Context, s vault.Session) error
	// Locate looks for the session in the engine's own records after a start
	// whose outcome is unknown, and sets the engine's fields of the record
	// (EngineID, Profile) when it finds exactly one; EngineID stays empty
	// otherwise.
	Locate(ctx context.Context, s *vault.Session) error
	// Forget removes what the engine keeps for a session whose record is gone
	// (Claude: the files with its token).
	Forget(s vault.Session) error
}

const (
	stateStarting = "starting"
	stateResuming = "resuming"
	stateRunning  = "running"
	stateStopped  = "stopped"
	stateFailed   = "failed"
	stateUnknown  = "unknown"

	engineTimeout = 2 * time.Minute
	// A stopped, failed or unknown session unchanged this long is forgotten.
	sessionRetention = 30 * 24 * time.Hour

	inputDelivered = "delivered"
	inputSending   = "sending"
	inputUnknown   = "unknown"
	// shortcut: a session keeps its last 50 inputs, so a key older than that is
	// forgotten and its repeat is typed again; keep more if callers retry late.
	maxInputs = 50
)

// Sessions starts, resumes and stops agent sessions for agent systems.
// Every action is decided by internal/rules; a caller reaches only sessions
// it or its descendants started. docs/OFFICE.md → Sessions.
type Sessions struct {
	Hub     *hub.Hub
	Engines map[string]Engine
	Limits  rules.Limits

	mu      sync.Mutex
	busy    map[string]bool // start ops and sessions with an action in flight
	pending map[string]int  // start and resume requests waiting for approval, per top-level token
}

func (s *Sessions) Name() string { return "sessions" }

func (s *Sessions) Tools() []*mcp.Tool {
	strs := func(desc string) *jsonschema.Schema {
		return &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: desc}
	}
	forAgent := str("Optional id of an agent you issued, directly or deeper, to act for: its rights and level are the ceiling")
	session := str("Session id that start returned")
	return []*mcp.Tool{
		{Name: "start",
			Description: "Start an agent session under a new child token of yours (or of for_agent). Returns the session id and the " +
				"session's agent id, never its token. Repeating a start with the same op returns the same result instead of a " +
				"second session. A new session waits for the user's approval in Ithildin; no decision before the timeout denies it.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"op":           str("Your operation id, unique per start: a retry after a lost answer passes the same one"),
				"engine":       str(`Agent engine: "claude"`),
				"dir":          str("Absolute working folder inside your projects"),
				"add_dirs":     strs("Optional extra absolute folders inside your projects"),
				"mode":         str(`The engine's permission mode, e.g. "default", "acceptEdits", "plan"`),
				"restricted":   {Type: "boolean", Description: "No tools that run commands or code"},
				"protected":    {Type: "boolean", Description: "Run only through a confirmed Tunlock route, never directly, now and on every resume; Tunlock holds the session while it runs (needs tunlock run --hold)"},
				"model":        str("Optional model"),
				"effort":       str("Optional effort level"),
				"instructions": str("Optional standing instructions; they apply from the start only"),
				"prompt":       str("The first task: a session without one cannot be resumed"),
				"scopes":       strs(`The session token's scopes, each covered by yours: "server" or "server:tool"`),
				"for_agent":    forAgent,
			}, "op", "engine", "dir", "mode", "prompt", "scopes")},
		{Name: "resume",
			Description: "Resume a stopped session you or your agents started, with the parameters it started with. A running session is returned as is; a prompt to it is refused, not delivered.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"session":   session,
				"prompt":    str("Optional message to continue with"),
				"for_agent": forAgent,
			}, "session")},
		{Name: "stop",
			Description: "Stop a session you or your agents started. Its conversation is kept; resume continues it.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"session":   session,
				"for_agent": forAgent,
			}, "session")},
		{Name: "send",
			Description: "Type text into a running session you or your agents started, as the user. Use it only for the owner's tasks: " +
				"the session cannot tell who wrote the text. A session that works, waits for an answer or a permission, or is " +
				"stopped gets nothing and you get a refusal; keep the text and send it again later. Text the engine would run as a " +
				"command or a file attachment rather than a task (Claude: a leading \"!\" or \"/\", a word starting with \"@\") is refused. Repeating a send with the same " +
				"key returns its outcome instead of typing again. After an unknown outcome the next send waits for the user's approval.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"session":   session,
				"key":       str("Your key, unique per text: a retry after a lost answer passes the same one"),
				"text":      str("The text to type"),
				"for_agent": forAgent,
			}, "session", "key", "text")},
	}
}

func (s *Sessions) Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var out map[string]any
	var err error
	switch tool {
	case "start":
		out, err = s.start(ctx, agent, args)
	case "resume", "stop":
		out, err = s.control(ctx, agent, tool, args)
	case "send":
		out, err = s.send(ctx, agent, args)
	default:
		return nil, fmt.Errorf("unknown tool %q", tool)
	}
	if err != nil {
		return nil, err
	}
	return text(out), nil
}

type startArgs struct {
	Op           string   `json:"op"`
	Engine       string   `json:"engine"`
	Dir          string   `json:"dir"`
	AddDirs      []string `json:"add_dirs"`
	Mode         string   `json:"mode"`
	Restricted   bool     `json:"restricted"`
	Protected    bool     `json:"protected"`
	Model        string   `json:"model"`
	Effort       string   `json:"effort"`
	Instructions string   `json:"instructions"`
	Prompt       string   `json:"prompt"`
	Scopes       []string `json:"scopes"`
	ForAgent     string   `json:"for_agent"`
}

func (s *Sessions) start(ctx context.Context, caller vault.Agent, args json.RawMessage) (map[string]any, error) {
	var in startArgs
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	switch {
	case in.Op == "" || len(in.Op) > 128:
		return nil, errors.New("op must be 1 to 128 characters")
	case in.Prompt == "":
		return nil, errors.New("prompt is required: a session that never got one cannot be resumed")
	case in.Mode == "":
		return nil, errors.New("mode is required")
	case len(in.Scopes) == 0:
		return nil, errors.New(`scopes is required: the session token needs at least one, such as "chats", each covered by yours`)
	}
	eng := s.Engines[in.Engine]
	if eng == nil {
		return nil, fmt.Errorf("unknown engine %q", in.Engine)
	}
	init, err := s.initiator(caller, in.ForAgent)
	if err != nil {
		return nil, err
	}
	// The rules check resolved folders and the session must run in them, so a
	// symlink swapped after the decision cannot move it.
	var dirErr error
	resolve := func(d string) string {
		r, err := filepath.EvalSymlinks(d)
		if err != nil || !filepath.IsAbs(d) {
			dirErr = fmt.Errorf("folder %q must be an existing absolute path", d)
		}
		return r
	}
	in.Dir = resolve(in.Dir)
	for i := range in.AddDirs {
		in.AddDirs[i] = resolve(in.AddDirs[i])
	}
	if dirErr != nil {
		return nil, dirErr
	}
	if in.Scopes, err = vault.NormalizeScopes(in.Scopes); err != nil {
		return nil, err
	}
	forAgent := in.ForAgent
	in.ForAgent = "" // acting for an agent or as it is the same start
	h := sha256.Sum256(must(json.Marshal(in)))
	opHash := hex.EncodeToString(h[:])

	key := init.ID + "\x00" + in.Op
	if !s.claim(key) {
		return nil, fmt.Errorf("a start with op %q is in progress", in.Op)
	}
	defer s.release(key)
	if prev, ok := s.find(func(r vault.Session) bool { return r.Owner == init.ID && r.Op == in.Op }); ok {
		if prev.OpHash != opHash {
			return nil, fmt.Errorf("op %q was used for another start", in.Op)
		}
		return s.view(prev), nil
	}

	// AddChild checks this again after approval; checking first keeps the
	// owner from approving a start that cannot get its token.
	if err := init.CoversSet(in.Scopes); err != nil {
		return nil, fmt.Errorf("session scopes must be covered by yours: %w", err)
	}

	spec := rules.Spec{Engine: in.Engine, Mode: in.Mode, Restricted: in.Restricted, Dir: in.Dir, AddDirs: in.AddDirs, Scopes: in.Scopes}
	preview := map[string]any{"engine": in.Engine, "mode": in.Mode, "restricted": in.Restricted, "protected": in.Protected, "dir": in.Dir,
		"add_dirs": in.AddDirs, "scopes": in.Scopes, "model": in.Model, "effort": in.Effort,
		"instructions": in.Instructions, "prompt": in.Prompt}
	release, err := s.decide(ctx, caller, init, forAgent != "", "start", rules.Request{Action: rules.Start, Spec: spec}, preview)
	if err != nil {
		return nil, err
	}
	defer release()

	now := time.Now().UTC()
	var gone []vault.Session
	var revoked []string
	rec := vault.Session{ID: randomID(), Op: in.Op, OpHash: opHash, Owner: init.ID, Tree: s.ancestors(init.ID), Engine: in.Engine,
		Mode: in.Mode, Restricted: in.Restricted, Protected: in.Protected, Dir: in.Dir, AddDirs: in.AddDirs, Model: in.Model, Effort: in.Effort,
		Instructions: in.Instructions, State: stateStarting, Created: now, Updated: now}
	err = s.Hub.Store.Update(func(st *vault.State) error {
		a, tok, err := st.AddChild(init.ID, "s-"+rec.ID, in.Scopes, nil, nil, 0)
		if err != nil {
			return err
		}
		rec.Agent, rec.Token = a.ID, tok
		gone, revoked = prune(st, now)
		st.Sessions = append(st.Sessions, rec)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.forget(gone, revoked)

	ectx, cancel := engineContext(ctx)
	defer cancel()
	started := rec
	startErr := eng.Start(ectx, &started, in.Prompt)
	rec, err = s.update(rec.ID, func(r *vault.Session) {
		r.EngineID, r.Profile = started.EngineID, started.Profile
		switch {
		case startErr == nil:
			r.State = stateRunning
		case errors.Is(startErr, vault.ErrUnknownOutcome):
			r.State, r.Error = stateUnknown, startErr.Error()
		default:
			r.State, r.Error, r.Token = stateFailed, startErr.Error(), ""
		}
	})
	if err != nil {
		return nil, err
	}
	if rec.State == stateFailed {
		_ = s.Hub.RevokeAgent(rec.Agent, "") // nothing runs under it
	}
	return s.view(rec), nil
}

func (s *Sessions) control(ctx context.Context, caller vault.Agent, tool string, args json.RawMessage) (map[string]any, error) {
	var in struct {
		Session  string `json:"session"`
		Prompt   string `json:"prompt"`
		ForAgent string `json:"for_agent"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	init, err := s.initiator(caller, in.ForAgent)
	if err != nil {
		return nil, err
	}
	rec, err := s.claimOwn(init, in.Session)
	if err != nil {
		return nil, err
	}
	defer s.release(rec.ID)
	eng := s.Engines[rec.Engine]
	if eng == nil {
		return nil, fmt.Errorf("engine %q is not available", rec.Engine)
	}
	ectx, cancel := engineContext(ctx)
	defer cancel()
	if rec.EngineID == "" && rec.State == stateUnknown {
		// The start may have run before Ithildin saw its id: ask the engine.
		found := rec
		if err := eng.Locate(ectx, &found); err != nil {
			return nil, err
		}
		if found.EngineID != "" {
			if rec, err = s.update(rec.ID, func(r *vault.Session) { r.EngineID, r.Profile = found.EngineID, found.Profile }); err != nil {
				return nil, err
			}
		}
	}
	if rec.EngineID == "" {
		return nil, fmt.Errorf("session %q is %s and has nothing to %s: %s", rec.ID, rec.State, tool, rec.Error)
	}

	if tool == "stop" {
		if rec.State == stateStopped {
			return s.view(rec), nil
		}
		release, err := s.decide(ctx, caller, init, in.ForAgent != "", tool, rules.Request{Action: rules.Stop}, nil)
		if err != nil {
			return nil, err
		}
		defer release()
		// A session that ended on its own may be unknown to the engine's stop.
		if running, err := eng.Running(ectx, rec); err != nil {
			return nil, err
		} else if running {
			if err := eng.Stop(ectx, rec); err != nil {
				return nil, err
			}
		}
		rec, err = s.update(rec.ID, func(r *vault.Session) { r.State, r.Error = stateStopped, "" })
		if err != nil {
			return nil, err
		}
		return s.view(rec), nil
	}

	// Resuming a running session would start a copy under another handle.
	if running, err := eng.Running(ectx, rec); err != nil {
		return nil, err
	} else if running {
		// A running protected session is returned only while still held.
		if rec.Protected {
			if err := eng.CheckRoute(ectx, rec); err != nil {
				return nil, err
			}
		}
		if in.Prompt != "" {
			return nil, fmt.Errorf("session %q is running: resume does not deliver a prompt to a running session", rec.ID)
		}
		if rec.State != stateRunning {
			rec, err = s.update(rec.ID, func(r *vault.Session) { r.State, r.Error = stateRunning, "" })
		}
		return s.view(rec), err
	}
	a, ok := s.Hub.Store.ActiveAgent(rec.Agent)
	if !ok {
		return nil, fmt.Errorf("the token of session %q was revoked or expired", rec.ID)
	}
	spec := recSpec(rec, a.Scopes)
	preview := map[string]any{"session": rec.ID, "engine": rec.Engine, "mode": rec.Mode, "dir": rec.Dir, "prompt": in.Prompt}
	// After an unknown outcome the earlier resume may have delivered its prompt.
	unknown := rec.State == stateUnknown
	release, err := s.decide(ctx, caller, init, in.ForAgent != "", tool, rules.Request{Action: rules.Resume, Spec: spec, Prev: &spec, Unknown: unknown}, preview)
	if err != nil {
		return nil, err
	}
	defer release()
	// Recorded before resuming, so a daemon that stops mid-way leaves it unknown.
	prev := rec
	if _, err := s.update(rec.ID, func(r *vault.Session) { r.State = stateResuming }); err != nil {
		return nil, err
	}
	if err := eng.Resume(ectx, rec, in.Prompt); err != nil {
		_, _ = s.update(rec.ID, func(r *vault.Session) {
			if errors.Is(err, vault.ErrUnknownOutcome) {
				r.State, r.Error = stateUnknown, err.Error()
			} else if prev.State == stateRunning { // the engine runs nothing: the session was lost
				r.State, r.Error = stateStopped, err.Error()
			} else { // nothing resumed: the session is as it was
				r.State, r.Error = prev.State, prev.Error
			}
		})
		return nil, err
	}
	rec, err = s.update(rec.ID, func(r *vault.Session) { r.State, r.Error = stateRunning, "" })
	if err != nil {
		return nil, err
	}
	return s.view(rec), nil
}

func (s *Sessions) send(ctx context.Context, caller vault.Agent, args json.RawMessage) (map[string]any, error) {
	var in struct {
		Session  string `json:"session"`
		Key      string `json:"key"`
		Text     string `json:"text"`
		ForAgent string `json:"for_agent"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	switch {
	case in.Key == "" || len(in.Key) > 128:
		return nil, errors.New("key must be 1 to 128 characters")
	case in.Text == "":
		return nil, errors.New("text is required")
	}
	init, err := s.initiator(caller, in.ForAgent)
	if err != nil {
		return nil, err
	}
	rec, err := s.claimOwn(init, in.Session)
	if err != nil {
		return nil, err
	}
	defer s.release(rec.ID)
	h := sha256.Sum256([]byte(in.Text))
	hash := hex.EncodeToString(h[:])
	sent := func(p vault.SessionInput) bool { return p.Owner == init.ID && p.Key == in.Key }
	if i := slices.IndexFunc(rec.Inputs, sent); i >= 0 {
		p := rec.Inputs[i]
		switch {
		case p.Hash != hash:
			return nil, fmt.Errorf("key %q was used for another text", in.Key)
		case p.Outcome != inputDelivered:
			return nil, fmt.Errorf("the input with key %q has an unknown outcome and is not typed again: %s", in.Key, p.Error)
		}
		return s.inputView(rec), nil
	}
	eng := s.Engines[rec.Engine]
	if eng == nil || rec.EngineID == "" {
		return nil, fmt.Errorf("session %q is %s and takes no input", rec.ID, rec.State)
	}
	last := len(rec.Inputs) - 1
	unknown := last >= 0 && rec.Inputs[last].Outcome != inputDelivered
	preview := map[string]any{"session": rec.ID, "text": in.Text}
	release, err := s.decide(ctx, caller, init, in.ForAgent != "", "send", rules.Request{Action: rules.Input, Unknown: unknown}, preview)
	if err != nil {
		return nil, err
	}
	defer release()
	// The session's own MCP call waits for the owner: its turn is not over.
	if slices.ContainsFunc(s.Hub.Approvals.List(), func(p hub.Pending) bool { return p.AgentID() == rec.Agent }) {
		return nil, fmt.Errorf("session %q waits for the user's decision in Ithildin; nothing was typed", rec.ID)
	}
	ectx, cancel := engineContext(ctx)
	defer cancel()
	if running, err := eng.Running(ectx, rec); err != nil {
		return nil, err
	} else if !running {
		return nil, fmt.Errorf("session %q is not running; resume it with the text as its prompt", rec.ID)
	}

	// Recorded before typing, so a daemon that stops mid-way leaves it unknown.
	if rec, err = s.update(rec.ID, func(r *vault.Session) {
		r.Inputs = append(r.Inputs, vault.SessionInput{Key: in.Key, Owner: init.ID, Hash: hash, Outcome: inputSending, At: time.Now().UTC()})
		r.Inputs = r.Inputs[max(0, len(r.Inputs)-maxInputs):]
	}); err != nil {
		return nil, err
	}
	inErr := eng.Input(ectx, rec, in.Text)
	rec, err = s.update(rec.ID, func(r *vault.Session) {
		i := slices.IndexFunc(r.Inputs, sent)
		switch {
		case i < 0:
		case inErr == nil:
			r.Inputs[i].Outcome = inputDelivered
		case errors.Is(inErr, vault.ErrUnknownOutcome):
			r.Inputs[i].Outcome, r.Inputs[i].Error = inputUnknown, inErr.Error()
		default: // nothing was typed: the key stays free for a later try
			r.Inputs = slices.Delete(r.Inputs, i, i+1)
		}
	})
	if inErr != nil {
		return nil, inErr
	}
	if err != nil {
		return nil, err
	}
	return s.inputView(rec), nil
}

func (s *Sessions) inputView(r vault.Session) map[string]any {
	out := s.view(r)
	out["input"] = inputDelivered
	return out
}

// claimOwn finds a session of init's tree and holds it for one action; the
// caller releases it. Someone else's session and a missing one answer alike.
func (s *Sessions) claimOwn(init vault.Agent, id string) (vault.Session, error) {
	mine := func(r vault.Session) bool {
		return r.ID == id && (r.Owner == init.ID || slices.Contains(r.Tree, init.ID))
	}
	if _, ok := s.find(mine); !ok {
		return vault.Session{}, fmt.Errorf("no session %q among yours", id)
	}
	if !s.claim(id) {
		return vault.Session{}, fmt.Errorf("another action on session %q is in progress", id)
	}
	rec, ok := s.find(mine)
	if !ok {
		s.release(id)
		return vault.Session{}, fmt.Errorf("no session %q among yours", id)
	}
	return rec, nil
}

// decide fills in what the rules need about the initiator and asks the user
// when they say so. The approval shows the caller; the preview names the
// agent it acts for. A start or resume that passes holds its place in the
// limits until release, so parallel requests cannot pass them together.
func (s *Sessions) decide(ctx context.Context, caller, init vault.Agent, forAgent bool, tool string, r rules.Request, preview map[string]any) (release func(), err error) {
	root := treeRoot(init.ID, s.ancestors(init.ID))
	r.ForAgent = forAgent
	r.Roots = init.ProjectScope().Keys()
	r.Limits = s.Limits
	r.Ceiling = s.ceiling(init.ID)
	s.mu.Lock()
	r.Usage = s.usage(root)
	d := rules.Decide(r)
	held := d.Effect != rules.Deny && (r.Action == rules.Start || r.Action == rules.Resume)
	if held {
		s.pending[root]++
	}
	s.mu.Unlock()
	release = func() {
		if held {
			s.mu.Lock()
			s.pending[root]--
			s.mu.Unlock()
		}
	}
	switch d.Effect {
	case rules.Allow:
		return release, nil
	case rules.Deny:
		return nil, fmt.Errorf("%s denied by rule %s", tool, d.Rule)
	}
	if preview == nil {
		preview = map[string]any{}
	}
	preview["rule"] = d.Rule
	if d.Level > 0 { // only start and resume have a level
		preview["level"] = d.Level
	}
	if forAgent {
		preview["for_agent"] = init.Name
	}
	err = s.Hub.Approve(ctx, caller, s.Name(), tool, must(json.Marshal(preview)))
	if _, ok := s.Hub.Store.ActiveAgent(init.ID); err == nil && !ok {
		err = hub.ErrRevoked // the initiator was revoked while the user decided
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// initiator is the caller, or the descendant it acts for, with its effective
// project scope.
func (s *Sessions) initiator(caller vault.Agent, forAgent string) (vault.Agent, error) {
	init, err := rules.Initiator(s.Hub.Store, caller, forAgent)
	if err != nil {
		return vault.Agent{}, err
	}
	a, ok := s.Hub.Store.ActiveAgent(init.ID)
	if !ok {
		return vault.Agent{}, hub.ErrRevoked
	}
	return a, nil
}

// ceiling is the level of the initiator's own session; a token without one
// may reach 4, which the rules ask about.
func (s *Sessions) ceiling(agentID string) int {
	rec, ok := s.find(func(r vault.Session) bool { return r.Agent == agentID && r.State != stateFailed })
	if !ok {
		return 4
	}
	a, _ := s.Hub.Store.ActiveAgent(agentID)
	return rules.Level(recSpec(rec, a.Scopes))
}

// ancestors lists agentID's ancestors, parent first, top-level token last.
func (s *Sessions) ancestors(agentID string) []string {
	var out []string
	s.Hub.Store.View(func(st *vault.State) {
		id := agentID
		for range st.Agents { // bounds the walk
			i := slices.IndexFunc(st.Agents, func(a vault.Agent) bool { return a.ID == id })
			if i < 0 || st.Agents[i].Parent == "" {
				return
			}
			id = st.Agents[i].Parent
			out = append(out, id)
		}
	})
	return out
}

// treeRoot is the top-level token of a tree: limits count the whole tree.
func treeRoot(owner string, tree []string) string {
	if len(tree) == 0 {
		return owner
	}
	return tree[len(tree)-1]
}

// usage counts the sessions of the tree under root; the caller holds s.mu.
// A session whose start outcome is unknown counts as running.
// shortcut: a session that ended on its own counts as running until a resume
// or stop looks at it; reconcile with the engine if limits start to bite.
func (s *Sessions) usage(root string) rules.Usage {
	var u rules.Usage
	hourAgo := time.Now().Add(-time.Hour)
	s.Hub.Store.View(func(st *vault.State) {
		for _, r := range st.Sessions {
			if treeRoot(r.Owner, r.Tree) != root {
				continue
			}
			if r.Created.After(hourAgo) {
				u.StartedLastHour++
			}
			if r.State == stateStarting || r.State == stateResuming || r.State == stateRunning || r.State == stateUnknown {
				u.Running++
			}
		}
	})
	u.Pending = s.pending[root]
	return u
}

// Recover runs at daemon start: a start, resume or input the daemon did not
// see finish may have reached the engine, so it becomes unknown and nothing
// retries it without the owner.
// Old finished records are pruned then too.
func (s *Sessions) Recover() error {
	var gone []vault.Session
	var revoked []string
	err := s.Hub.Store.Update(func(st *vault.State) error {
		gone, revoked = prune(st, time.Now().UTC())
		for i := range st.Sessions {
			for j, p := range st.Sessions[i].Inputs {
				if p.Outcome == inputSending {
					st.Sessions[i].Inputs[j].Outcome = inputUnknown
					st.Sessions[i].Inputs[j].Error = "Ithildin stopped while typing the input; whether it arrived is unknown"
				}
			}
			if r := &st.Sessions[i]; r.State == stateStarting || r.State == stateResuming {
				r.Error = "Ithildin stopped while the session was " + r.State + "; whether it runs is unknown"
				r.State, r.Updated = stateUnknown, time.Now().UTC()
			}
		}
		return nil
	})
	if err == nil {
		s.forget(gone, revoked)
	}
	return err
}

// prune drops the records of stopped, failed and unknown sessions unchanged
// for sessionRetention and revokes their tokens; a repeated start with a
// dropped op starts anew. An unknown session may still run: revoking cuts its
// access, and forget logs it. A record whose token has a live child stays,
// since revoking it would revoke the child.
func prune(st *vault.State, now time.Time) (gone []vault.Session, revoked []string) {
	live := func(parent string) func(vault.Agent) bool {
		return func(a vault.Agent) bool { return a.Parent == parent && (a.Expires.IsZero() || now.Before(a.Expires)) }
	}
	// Newest first: a child session, started later, goes before its parent.
	for i := len(st.Sessions) - 1; i >= 0; i-- {
		r := st.Sessions[i]
		if r.State != stateStopped && r.State != stateFailed && r.State != stateUnknown || now.Sub(r.Updated) < sessionRetention ||
			r.Agent != "" && slices.ContainsFunc(st.Agents, live(r.Agent)) {
			continue
		}
		revoked = append(revoked, st.RevokeAgent(r.Agent)...)
		gone = append(gone, r)
		st.Sessions = slices.Delete(st.Sessions, i, i+1)
	}
	return gone, revoked
}

// forget finishes a prune once it is saved: it denies what the revoked tokens
// wait for, removes the engines' files and logs each dropped record.
func (s *Sessions) forget(gone []vault.Session, revoked []string) {
	if len(revoked) > 0 {
		s.Hub.Approvals.DenyAgents(revoked)
	}
	for _, r := range gone {
		var err error
		if eng := s.Engines[r.Engine]; eng != nil {
			err = eng.Forget(r)
		}
		detail := fmt.Sprintf("forgot session %s (engine %s, engine id %q), %s since %s", r.ID, r.Engine, r.EngineID, r.State, r.Updated.Format(time.DateOnly))
		if r.Error != "" {
			detail += ": " + r.Error
		}
		if err != nil {
			detail += "; " + err.Error()
		}
		s.Hub.Audit.Add(hub.Event{Kind: "system", Server: s.Name(), Tool: "prune", Agent: r.Agent, Outcome: map[bool]string{true: "ok", false: "error"}[err == nil], Error: detail})
	}
}

func (s *Sessions) view(r vault.Session) map[string]any {
	out := map[string]any{"session": r.ID, "agent": r.Agent, "engine": r.Engine, "state": r.State,
		"dir": r.Dir, "mode": r.Mode, "created": r.Created}
	if a, ok := s.Hub.Store.ActiveAgent(r.Agent); ok {
		out["agent_name"] = a.Name
	}
	if r.EngineID != "" {
		out["engine_id"] = r.EngineID
	}
	if r.Error != "" {
		out["error"] = r.Error
	}
	return out
}

func (s *Sessions) find(match func(vault.Session) bool) (vault.Session, bool) {
	var out vault.Session
	ok := false
	s.Hub.Store.View(func(st *vault.State) {
		if i := slices.IndexFunc(st.Sessions, match); i >= 0 {
			out, ok = st.Sessions[i], true
		}
	})
	return out, ok
}

func (s *Sessions) update(id string, fn func(*vault.Session)) (vault.Session, error) {
	var out vault.Session
	err := s.Hub.Store.Update(func(st *vault.State) error {
		i := slices.IndexFunc(st.Sessions, func(r vault.Session) bool { return r.ID == id })
		if i < 0 {
			return fmt.Errorf("no session %q", id)
		}
		fn(&st.Sessions[i])
		st.Sessions[i].Updated = time.Now().UTC()
		out = st.Sessions[i]
		return nil
	})
	return out, err
}

func (s *Sessions) claim(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy == nil {
		s.busy, s.pending = map[string]bool{}, map[string]int{}
	}
	if s.busy[key] {
		return false
	}
	s.busy[key] = true
	return true
}

func (s *Sessions) release(key string) {
	s.mu.Lock()
	delete(s.busy, key)
	s.mu.Unlock()
}

func recSpec(r vault.Session, scopes []string) rules.Spec {
	return rules.Spec{Engine: r.Engine, Mode: r.Mode, Restricted: r.Restricted, Dir: r.Dir, AddDirs: r.AddDirs, Scopes: scopes}
}

// engineContext outlives the caller's request: a caller that drops the
// connection mid-start must not leave a half-launched session behind.
func engineContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), engineTimeout)
}

func randomID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

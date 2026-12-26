// Package rules decides whether an action on agent sessions and tokens is
// allowed, needs the owner's approval, or is denied. The decision depends on
// what the action grants (the session's capability level, folders, scopes),
// never on a tool name or an argument from the model. docs/OFFICE.md → Rules.
package rules

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hunbow-n/ithildin/internal/vault"
)

type Effect string

const (
	Deny  Effect = "deny"
	Ask   Effect = "ask"
	Allow Effect = "allow"
)

type Action string

const (
	Read   Action = "read"   // list or read sessions
	Issue  Action = "issue"  // issue a child token; vault narrows it
	Input  Action = "input"  // send input to a session
	Stop   Action = "stop"   // stop a session
	Resume Action = "resume" // resume a session
	Start  Action = "start"  // start a new session
)

// Spec is what a session runs with. It is a closed set: an adapter must not
// pass anything that changes what the session may do (allowed tools, extra
// settings, hooks, plugins) beyond these fields, or Level is wrong.
type Spec struct {
	Engine     string   // "claude"
	Mode       string   // the engine's permission mode
	Restricted bool     // Claude --restricted: no tools that run commands or code
	Dir        string   // working folder, absolute
	AddDirs    []string // extra folders, absolute
	Scopes     []string // scopes of the session's token
}

// Level is the session's capability, 1 (no shell) to 4 (no checks). Unknown
// engines and modes are 4. The adapter must enforce the level it was given:
// pass the mode explicitly, and below 4 disable bypassPermissions, because
// user settings can otherwise raise it.
func Level(s Spec) int {
	if s.Engine != "claude" {
		return 4
	}
	switch s.Mode {
	case "manual", "default", "acceptEdits", "auto", "plan", "dontAsk":
		// dontAsk still runs whatever the user's settings allow, Bash included.
		if s.Restricted && !slices.ContainsFunc(s.Scopes, mayRun) {
			return 1
		}
		return 3
	}
	return 4 // bypassPermissions, or a mode this table does not know
}

// mayRun reports whether a scope may reach an MCP tool that runs commands.
// Any upstream server can (an IDE's terminal tool), so only the builtin
// archive and Ithildin servers, and denies, keep a restricted session at 1.
func mayRun(scope string) bool {
	if strings.HasPrefix(scope, "-") {
		return false
	}
	server, _, _ := strings.Cut(scope, ":")
	return server != "chats" && server != "ithil"
}

type Limits struct {
	StartsPerHour int // new sessions per hour per top-level token tree
	Running       int // running sessions per top-level token tree
}

var DefaultLimits = Limits{StartsPerHour: 5, Running: 10}

// Usage counts the top-level token tree of the initiator, not counting this
// request. Pending is the start and resume requests waiting for approval:
// they count against both limits so a flood of requests cannot wear the
// owner down into approving without reading.
type Usage struct {
	StartedLastHour int
	Running         int
	Pending         int
}

// Request is an action to decide. Zero values fail closed: no roots, no
// limits or no ceiling deny sessions.
type Request struct {
	Action   Action
	ForAgent bool // the initiator is a descendant the caller acts for
	// Ceiling is the highest level the initiator may hold: the level of its
	// own session, or 4 for a token without one. Applies with ForAgent.
	Ceiling int
	Spec    Spec
	Prev    *Spec // the parameters a resumed session ran with
	// Roots are the folders sessions may run in: the initiator's project
	// restriction (Agent.ProjectScope().Keys()). An unrestricted token has
	// none, so it cannot start sessions until the owner sets its projects.
	Roots  []string
	Usage  Usage
	Limits Limits
	// Unknown: the outcome of the session's last input or resume is unknown,
	// so another one may start a second turn.
	Unknown bool
}

type Decision struct {
	Effect Effect
	Rule   string // the rule that matched, for the log and the approval prompt
	Level  int    // the session's level, 0 for actions without a session
}

type rule struct {
	name   string
	effect Effect
	match  func(r Request, level int) bool
}

func session(r Request) bool { return r.Action == Start || r.Action == Resume }

// table is checked in order deny → ask → allow; the first match decides and
// no match denies.
var table = []rule{
	{"limit-running", Deny, func(r Request, _ int) bool {
		return session(r) && r.Usage.Running+r.Usage.Pending >= r.Limits.Running
	}},
	{"limit-hourly", Deny, func(r Request, _ int) bool {
		return r.Action == Start && r.Usage.StartedLastHour+r.Usage.Pending >= r.Limits.StartsPerHour
	}},
	{"outside-roots", Deny, func(r Request, _ int) bool {
		outside := func(d string) bool { return !inside(r.Roots, d) }
		return session(r) && slices.ContainsFunc(append([]string{r.Spec.Dir}, r.Spec.AddDirs...), outside)
	}},
	{"resume-unknown", Deny, func(r Request, _ int) bool { return r.Action == Resume && r.Prev == nil }},
	{"agent-level-4", Deny, func(r Request, level int) bool { return r.ForAgent && session(r) && level == 4 }},
	{"agent-above-ceiling", Deny, func(r Request, level int) bool { return r.ForAgent && session(r) && level > r.Ceiling }},
	{"agent-widen", Deny, func(r Request, _ int) bool { return r.ForAgent && r.Action == Resume && widens(*r.Prev, r.Spec) }},

	{"start", Ask, func(r Request, _ int) bool { return r.Action == Start }},
	{"level-4", Ask, func(r Request, level int) bool { return session(r) && level == 4 }},
	{"widen", Ask, func(r Request, _ int) bool { return r.Action == Resume && widens(*r.Prev, r.Spec) }},
	{"input-after-unknown", Ask, func(r Request, _ int) bool { return r.Action == Input && r.Unknown }},
	{"resume-after-unknown", Ask, func(r Request, _ int) bool { return r.Action == Resume && r.Unknown }},

	{"resume-same", Allow, func(r Request, _ int) bool { return r.Action == Resume }},
	{"read", Allow, func(r Request, _ int) bool { return r.Action == Read }},
	{"issue", Allow, func(r Request, _ int) bool { return r.Action == Issue }},
	{"input", Allow, func(r Request, _ int) bool { return r.Action == Input }},
	{"stop", Allow, func(r Request, _ int) bool { return r.Action == Stop }},
}

// Decide returns the first rule that matches. Who may act on which session
// (own and descendants' only) is checked by the caller before.
func Decide(r Request) Decision {
	level := 0
	if session(r) {
		level = Level(r.Spec)
	}
	for _, ru := range table {
		if ru.match(r, level) {
			return Decision{Effect: ru.effect, Rule: ru.name, Level: level}
		}
	}
	return Decision{Effect: Deny, Rule: "no-rule", Level: level}
}

// inside reports whether dir, with symlinks resolved, is a root or lies under
// one. A folder that does not exist is outside. The adapter must start the
// session in the resolved path, so a symlink swapped later cannot move it.
func inside(roots []string, dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	for _, root := range roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(r, d); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

// widens reports whether cur grants more than prev: another engine, a higher
// level, a folder or a scope prev did not have. Scopes compare as strings,
// so a narrower spelling ("server:tool" after "server") also counts and asks.
func widens(prev, cur Spec) bool {
	if cur.Engine != prev.Engine || Level(cur) > Level(prev) {
		return true
	}
	dirs := append([]string{filepath.Clean(prev.Dir)}, cleaned(prev.AddDirs)...)
	for _, d := range append([]string{cur.Dir}, cur.AddDirs...) {
		if !slices.Contains(dirs, filepath.Clean(d)) {
			return true
		}
	}
	return slices.ContainsFunc(cur.Scopes, func(s string) bool { return !slices.Contains(prev.Scopes, s) })
}

func cleaned(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.Clean(p)
	}
	return out
}

var ErrNotDescendant = errors.New("for_agent must name an active agent the caller issued, directly or deeper")

// Initiator returns the agent the rules treat as acting: the caller, or the
// caller's active descendant named by forAgent. Its scopes, projects and
// session level are then the ceiling.
func Initiator(s *vault.Store, caller vault.Agent, forAgent string) (vault.Agent, error) {
	if forAgent == "" {
		return caller, nil
	}
	if !s.Descends(forAgent, caller.ID) {
		return vault.Agent{}, ErrNotDescendant
	}
	a, ok := s.ActiveAgent(forAgent)
	if !ok {
		return vault.Agent{}, ErrNotDescendant
	}
	return a, nil
}

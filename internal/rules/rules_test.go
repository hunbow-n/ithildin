package rules

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestLevel(t *testing.T) {
	for _, tc := range []struct {
		spec Spec
		want int
	}{
		{Spec{Engine: "claude", Mode: "manual", Restricted: true}, 1},
		{Spec{Engine: "claude", Mode: "dontAsk", Restricted: true}, 1},
		{Spec{Engine: "claude", Mode: "manual", Restricted: true, Scopes: []string{"chats", "ithil:status", "-idea"}}, 1},
		{Spec{Engine: "claude", Mode: "manual", Restricted: true, Scopes: []string{"*"}}, 3},
		{Spec{Engine: "claude", Mode: "manual", Restricted: true, Scopes: []string{"chats", "idea:execute_terminal_command"}}, 3},
		{Spec{Engine: "claude", Mode: "manual"}, 3},
		{Spec{Engine: "claude", Mode: "default"}, 3},
		{Spec{Engine: "claude", Mode: "acceptEdits"}, 3},
		{Spec{Engine: "claude", Mode: "auto"}, 3},
		{Spec{Engine: "claude", Mode: "plan"}, 3},
		{Spec{Engine: "claude", Mode: "dontAsk"}, 3},
		{Spec{Engine: "claude", Mode: "bypassPermissions"}, 4},
		{Spec{Engine: "claude", Mode: "bypassPermissions", Restricted: true}, 4},
		{Spec{Engine: "claude", Mode: ""}, 4}, // the user's defaultMode could be bypass
		{Spec{Engine: "claude", Mode: "yolo"}, 4},
		{Spec{Engine: "codex", Mode: "manual"}, 4}, // no adapter yet
		{Spec{}, 4},
	} {
		if got := Level(tc.spec); got != tc.want {
			t.Errorf("Level(%+v) = %d, want %d", tc.spec, got, tc.want)
		}
	}
}

func TestDecide(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(tmp, "proj")
	sub := filepath.Join(root, "app")
	other := filepath.Join(tmp, "other")
	evil := filepath.Join(tmp, "proj-evil")
	for _, d := range []string{sub, other, evil} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}

	spec := Spec{Engine: "claude", Mode: "manual", Dir: sub, Scopes: []string{"chats"}}
	base := func(a Action, agent bool, edit func(*Request)) Request {
		prev := spec
		r := Request{Action: a, ForAgent: agent, Ceiling: 4, Spec: spec, Prev: &prev,
			Roots: []string{root}, Limits: DefaultLimits}
		if edit != nil {
			edit(&r)
		}
		return r
	}
	mode := func(m string) func(*Request) { return func(r *Request) { r.Spec.Mode = m } }

	for _, tc := range []struct {
		name   string
		req    Request
		effect Effect
		rule   string
	}{
		{"caller start asks", base(Start, false, nil), Ask, "start"},
		{"agent start asks", base(Start, true, nil), Ask, "start"},
		{"caller level 4 asks", base(Start, false, mode("bypassPermissions")), Ask, "start"},
		{"agent level 4 denied", base(Start, true, mode("bypassPermissions")), Deny, "agent-level-4"},
		{"agent unknown mode denied", base(Start, true, mode("")), Deny, "agent-level-4"},
		{"agent unknown engine denied", base(Start, true, func(r *Request) { r.Spec.Engine = "codex" }), Deny, "agent-level-4"},
		{"agent above own session denied", base(Start, true, func(r *Request) { r.Ceiling = 1 }), Deny, "agent-above-ceiling"},
		{"agent at own level asks", base(Start, true, func(r *Request) { r.Ceiling = 1; r.Spec.Restricted = true }), Ask, "start"},
		{"agent without ceiling denied", base(Start, true, func(r *Request) { r.Ceiling = 0 }), Deny, "agent-above-ceiling"},

		{"root itself", base(Start, false, func(r *Request) { r.Spec.Dir = root }), Ask, "start"},
		{"outside denied before ask", base(Start, false, func(r *Request) { r.Spec.Dir = other }), Deny, "outside-roots"},
		{"no roots denied", base(Start, false, func(r *Request) { r.Roots = nil }), Deny, "outside-roots"},
		{"prefix is not inside", base(Start, false, func(r *Request) { r.Spec.Dir = evil }), Deny, "outside-roots"},
		{"dot-dot escape", base(Start, false, func(r *Request) { r.Spec.Dir = sub + "/../../other" }), Deny, "outside-roots"},
		{"symlink out of root", base(Start, false, func(r *Request) { r.Spec.Dir = link }), Deny, "outside-roots"},
		{"relative folder", base(Start, false, func(r *Request) { r.Spec.Dir = "proj" }), Deny, "outside-roots"},
		{"missing folder", base(Start, false, func(r *Request) { r.Spec.Dir = filepath.Join(root, "gone") }), Deny, "outside-roots"},
		{"extra folder outside", base(Start, false, func(r *Request) { r.Spec.AddDirs = []string{other} }), Deny, "outside-roots"},
		{"resume into outside folder", base(Resume, false, func(r *Request) { r.Spec.Dir = other }), Deny, "outside-roots"},

		{"running under limit", base(Start, false, func(r *Request) { r.Usage.Running = 9 }), Ask, "start"},
		{"running limit counts pending", base(Start, false, func(r *Request) { r.Usage = Usage{Running: 9, Pending: 1} }), Deny, "limit-running"},
		{"running limit on resume", base(Resume, false, func(r *Request) { r.Usage.Running = 10 }), Deny, "limit-running"},
		{"hourly under limit", base(Start, false, func(r *Request) { r.Usage.StartedLastHour = 4 }), Ask, "start"},
		{"hourly limit counts pending", base(Start, false, func(r *Request) { r.Usage = Usage{StartedLastHour: 4, Pending: 1} }), Deny, "limit-hourly"},
		{"hourly limit not on resume", base(Resume, false, func(r *Request) { r.Usage.StartedLastHour = 5 }), Allow, "resume-same"},
		{"no limits denied", base(Start, false, func(r *Request) { r.Limits = Limits{} }), Deny, "limit-running"},

		{"resume same allowed", base(Resume, true, nil), Allow, "resume-same"},
		{"resume narrower allowed", base(Resume, true, func(r *Request) { r.Prev.AddDirs = []string{root}; r.Prev.Scopes = []string{"chats", "ithil"} }), Allow, "resume-same"},
		{"resume unknown session denied", base(Resume, false, func(r *Request) { r.Prev = nil }), Deny, "resume-unknown"},
		{"caller widen folder asks", base(Resume, false, func(r *Request) { r.Spec.Dir = root }), Ask, "widen"},
		{"agent widen folder denied", base(Resume, true, func(r *Request) { r.Spec.Dir = root }), Deny, "agent-widen"},
		{"agent widen extra folder denied", base(Resume, true, func(r *Request) { r.Spec.AddDirs = []string{root} }), Deny, "agent-widen"},
		{"agent widen scopes denied", base(Resume, true, func(r *Request) { r.Spec.Scopes = []string{"chats", "ithil"} }), Deny, "agent-widen"},
		{"caller widen scopes asks", base(Resume, false, func(r *Request) { r.Spec.Scopes = []string{"*"} }), Ask, "widen"},
		{"agent widen level denied", base(Resume, true, func(r *Request) { r.Ceiling = 3; r.Prev.Restricted = true }), Deny, "agent-widen"},
		{"agent engine change denied", base(Resume, true, func(r *Request) { r.Prev.Engine = "other" }), Deny, "agent-widen"},
		{"level 4 resume asks before allow", base(Resume, false, func(r *Request) { r.Spec.Mode = "bypassPermissions"; r.Prev.Mode = "bypassPermissions" }), Ask, "level-4"},
		{"agent level 4 resume denied", base(Resume, true, func(r *Request) { r.Spec.Mode = "bypassPermissions"; r.Prev.Mode = "bypassPermissions" }), Deny, "agent-level-4"},

		{"read", base(Read, true, nil), Allow, "read"},
		{"issue", base(Issue, true, nil), Allow, "issue"},
		{"input", base(Input, true, nil), Allow, "input"},
		{"input after an unknown outcome asks", base(Input, true, func(r *Request) { r.Unknown = true }), Ask, "input-after-unknown"},
		{"resume after an unknown outcome asks", base(Resume, true, func(r *Request) { r.Unknown = true }), Ask, "resume-after-unknown"},
		{"stop", base(Stop, true, nil), Allow, "stop"},
		{"unknown action denied", base("delete", false, nil), Deny, "no-rule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.req)
			if got.Effect != tc.effect || got.Rule != tc.rule {
				t.Fatalf("Decide = %s by %q, want %s by %q", got.Effect, got.Rule, tc.effect, tc.rule)
			}
		})
	}
}

func TestInitiator(t *testing.T) {
	dir := t.TempDir()
	s, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	office, _, err := s.AddAgent("office", []string{"chats"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := s.AddAgent("other", []string{"chats"}, time.Hour)
	child, _, err := s.AddChild(office.ID, "e7", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	grand, _, err := s.AddChild(child.ID, "run1", []string{"chats"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	gone, _, _ := s.AddChild(office.ID, "gone", []string{"chats"}, 0)
	if _, err := s.RevokeAgent(gone.ID, ""); err != nil {
		t.Fatal(err)
	}

	if a, err := Initiator(s, office, ""); err != nil || a.ID != office.ID {
		t.Fatalf("no for_agent: %v %v", a.ID, err)
	}
	for _, want := range []vault.Agent{child, grand} {
		if a, err := Initiator(s, office, want.ID); err != nil || a.ID != want.ID {
			t.Fatalf("own descendant %s: %v %v", want.Name, a.ID, err)
		}
	}
	for name, id := range map[string]string{"parent": office.ID, "foreign": other.ID, "revoked": gone.ID, "unknown": "nope"} {
		if _, err := Initiator(s, child, id); !errors.Is(err, ErrNotDescendant) {
			t.Errorf("%s: err = %v, want ErrNotDescendant", name, err)
		}
	}
}

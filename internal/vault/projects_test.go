package vault

import (
	"slices"
	"testing"
	"time"
)

func TestProjectScopeInheritanceAndNarrowing(t *testing.T) {
	s, _ := open(t)

	// Backward compatibility: root token without Projects is unrestricted.
	legacy, legacyTok, err := s.AddAgent("legacy", []string{"*"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authLegacy, err := s.Authenticate(legacyTok)
	if err != nil {
		t.Fatal(err)
	}
	if authLegacy.ProjectScope().Restricted || !authLegacy.AllowsProject("/any/path") || !authLegacy.AllowsProject("") || !authLegacy.AllowsProject("(none)") {
		t.Fatalf("legacy token should be unrestricted: %+v", authLegacy.ProjectScope())
	}

	// Validation rejects empty, "(none)", and relative paths.
	for _, bad := range [][]string{{""}, {"(none)"}, {"relative/path"}, {"."}} {
		if _, _, err := s.AddAgentWithProjects("bad", []string{"*"}, bad, 0); err == nil {
			t.Fatalf("AddAgentWithProjects(%v) unexpectedly succeeded", bad)
		}
	}

	// Root token with two projects.
	root, rootTok, err := s.AddAgentWithProjects("office", []string{"*", "ithil:issue_agent"}, []string{"/work/alpha/", "/work/beta", "/work/alpha"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(root.Projects, []string{"/work/alpha", "/work/beta"}) {
		t.Fatalf("normalized projects = %v", root.Projects)
	}
	authRoot, err := s.Authenticate(rootTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authRoot.AllowsProject("/work/alpha") || !authRoot.AllowsProject("/work/beta") {
		t.Fatalf("root should allow alpha and beta")
	}
	if authRoot.AllowsProject("/work/gamma") || authRoot.AllowsProject("") || authRoot.AllowsProject("(none)") {
		t.Fatalf("root should reject gamma, empty and (none)")
	}

	// Child omitting projects inherits parent's projects.
	childInh, childInhTok, err := s.AddChildWithProjects(root.ID, "inh", []string{"chats"}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(childInh.Projects, []string{"/work/alpha", "/work/beta"}) {
		t.Fatalf("inherited projects = %v", childInh.Projects)
	}
	authChildInh, err := s.Authenticate(childInhTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authChildInh.AllowsProject("/work/alpha") || !authChildInh.AllowsProject("/work/beta") || authChildInh.AllowsProject("/work/gamma") {
		t.Fatalf("inherited child scope wrong: %+v", authChildInh.ProjectScope())
	}

	// Child narrowing to alpha only.
	childA, childATok, err := s.AddChildWithProjects(root.ID, "only-a", []string{"chats"}, []string{"/work/alpha"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	authChildA, err := s.Authenticate(childATok)
	if err != nil {
		t.Fatal(err)
	}
	if !authChildA.AllowsProject("/work/alpha") || authChildA.AllowsProject("/work/beta") {
		t.Fatalf("narrowed child scope wrong: %+v", authChildA.ProjectScope())
	}

	// Child cannot widen or pick a foreign project.
	if _, _, err := s.AddChildWithProjects(root.ID, "wide", []string{"chats"}, []string{"/work/alpha", "/work/gamma"}, 0); err == nil {
		t.Fatal("child widening should fail")
	}
	if _, _, err := s.SetAgentProjects(childA.ID, []string{"/work/gamma"}); err == nil {
		t.Fatal("SetAgentProjects widening child should fail")
	}
	if _, _, err := s.SetAgentProjects(childA.ID, nil); err == nil {
		t.Fatal("SetAgentProjects clearing restricted child should fail")
	}

	// Narrowing parent to beta makes childA (which only had alpha) deny-all, NOT unrestricted!
	if _, _, err := s.SetAgentProjects(root.ID, []string{"/work/beta"}); err != nil {
		t.Fatal(err)
	}
	authChildAAfter, err := s.Authenticate(childATok)
	if err != nil {
		t.Fatal(err)
	}
	sc := authChildAAfter.ProjectScope()
	if !sc.Restricted || !sc.DenyAll() || authChildAAfter.AllowsProject("/work/alpha") || authChildAAfter.AllowsProject("/work/beta") {
		t.Fatalf("disjoint intersection must be deny-all, got %+v", sc)
	}
	// Issuing a child from a deny-all parent must fail.
	if _, _, err := s.AddChildWithProjects(childA.ID, "leaf", []string{"chats"}, nil, 0); err == nil {
		t.Fatal("AddChild from deny-all parent should fail")
	}

	// Child created when parent was unrestricted becomes restricted when parent is later narrowed.
	dynChild, dynChildTok, err := s.AddChildWithProjects(legacy.ID, "dyn", []string{"chats"}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(dynChild.Projects) != 0 {
		t.Fatalf("expected unrestricted child initially, got %v", dynChild.Projects)
	}
	if _, _, err := s.SetAgentProjects(legacy.ID, []string{"/work/alpha"}); err != nil {
		t.Fatal(err)
	}
	authDyn, err := s.Authenticate(dynChildTok)
	if err != nil {
		t.Fatal(err)
	}
	if !authDyn.AllowsProject("/work/alpha") || authDyn.AllowsProject("/work/beta") {
		t.Fatalf("dynamic parent narrowing did not restrict child: %+v", authDyn.ProjectScope())
	}

	// Clearing root restriction restores unrestricted access.
	if _, _, err := s.SetAgentProjects(legacy.ID, nil); err != nil {
		t.Fatal(err)
	}
	authDynAfter, err := s.Authenticate(dynChildTok)
	if err != nil {
		t.Fatal(err)
	}
	if authDynAfter.ProjectScope().Restricted {
		t.Fatalf("expected unrestricted after clearing root projects: %+v", authDynAfter.ProjectScope())
	}
}

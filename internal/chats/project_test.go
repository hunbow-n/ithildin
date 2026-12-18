package chats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hunbow-n/ithildin/internal/vault"
)

func TestProjectResolverWorktreesSymlinksAndSubmodules(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	mainRepo := filepath.Join(home, "work", "alpha")
	wtDir := filepath.Join(home, "work", "alpha-wt")
	subDir := filepath.Join(mainRepo, "pkg", "nested")
	wtSubDir := filepath.Join(wtDir, "pkg", "nested")
	submodDir := filepath.Join(mainRepo, "deps", "submod")
	bareRepo := filepath.Join(home, "repos", "gamma.git")
	bareWT := filepath.Join(home, "work", "gamma-wt")
	symlinkRepo := filepath.Join(home, "links", "alpha-link")

	for _, d := range []string{
		filepath.Join(mainRepo, ".git", "worktrees", "alpha-wt"),
		subDir,
		wtSubDir,
		submodDir,
		filepath.Join(mainRepo, ".git", "modules", "submod"),
		filepath.Join(bareRepo, "worktrees", "gamma-wt"),
		bareWT,
		filepath.Dir(symlinkRepo),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Worktree .git file (relative gitdir) + commondir pointing to mainRepo/.git.
	wtGitDir := filepath.Join(mainRepo, ".git", "worktrees", "alpha-wt")
	relGitDir, err := filepath.Rel(wtDir, wtGitDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+relGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Submodule .git file without commondir: must resolve to submodDir itself.
	if err := os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: ../../.git/modules/submod\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Bare repo worktree: commondir points to bareRepo (not ending in .git).
	bareWTGitDir := filepath.Join(bareRepo, "worktrees", "gamma-wt")
	if err := os.WriteFile(filepath.Join(bareWT, ".git"), []byte("gitdir: "+bareWTGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bareWTGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink to mainRepo.
	if err := os.Symlink(mainRepo, symlinkRepo); err != nil {
		t.Fatal(err)
	}

	pr := NewProjectResolver(home, map[string]string{
		filepath.Join(home, "work"): "work-codex",
	})
	wantMain := NormalizePath(mainRepo)
	wantSubmod := NormalizePath(submodDir)
	wantBare := NormalizePath(bareRepo)

	for _, cwd := range []string{mainRepo, subDir, wtDir, wtSubDir, symlinkRepo, filepath.Join(symlinkRepo, "pkg", "nested")} {
		gotKey, gotName := pr.Resolve(cwd)
		if gotKey != wantMain || gotName != "alpha" {
			t.Errorf("Resolve(%q) = (%q, %q), want (%q, %q)", cwd, gotKey, gotName, wantMain, "alpha")
		}
	}

	if gotKey, gotName := pr.Resolve(submodDir); gotKey != wantSubmod || gotName != "submod" {
		t.Errorf("submodule Resolve = (%q, %q), want (%q, %q)", gotKey, gotName, wantSubmod, "submod")
	}

	if gotKey, _ := pr.Resolve(bareWT); gotKey != wantBare {
		t.Errorf("bare worktree Resolve = %q, want %q (must not climb to parent of bare repos)", gotKey, wantBare)
	}

	if gotKey, _ := pr.Resolve(""); gotKey != "(none)" {
		t.Errorf("empty cwd Resolve = %q, want (none)", gotKey)
	}
}

func TestRegroupKeepsDeletedFolderProject(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	sub1 := filepath.Join(proj, "sub1")
	sub2 := filepath.Join(proj, "sub2")
	for _, d := range []string{filepath.Join(proj, ".git"), sub1, sub2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pr := NewProjectResolver(base, map[string]string{})
	k1, n1 := pr.Resolve(sub1)
	k2, n2 := pr.Resolve(sub2)
	if k1 != k2 {
		t.Fatalf("expected same project key before delete: %q vs %q", k1, k2)
	}
	t1 := thread("claude", "t1", "T1", Message{Role: "user", Text: "hello"})
	t1.Cwd = sub1
	t2 := thread("claude", "t2", "T2", Message{Role: "user", Text: "world"})
	t2.Cwd = sub2
	if err := s.Put(ctx, t1, k1, n1, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, t2, k2, n2, nil); err != nil {
		t.Fatal(err)
	}

	// Delete the entire project directory from disk, then run Regroup.
	if err := os.RemoveAll(proj); err != nil {
		t.Fatal(err)
	}
	moved, err := s.Regroup(ctx, pr.Cached())
	if err != nil {
		t.Fatal(err)
	}
	if moved != 0 {
		t.Fatalf("Regroup moved %d threads whose cwd was deleted, want 0", moved)
	}
	ps, err := s.Projects(ctx)
	if err != nil || len(ps) != 1 || ps[0].Key != k1 || ps[0].Threads != 2 {
		t.Fatalf("projects after Regroup on deleted dir = %+v, err=%v", ps, err)
	}
}

func TestFTSDedupIsPerProject(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	longBody := "unique_cross_project_marker " + strings.Repeat("shared instruction block ", 40)
	if len(longBody) <= 512 {
		t.Fatalf("test body too short: %d", len(longBody))
	}

	ta := thread("claude", "a1", "Alpha thread", Message{Role: "user", Text: longBody})
	ta.Cwd = "/proj/alpha"
	tb := thread("claude", "b1", "Beta thread", Message{Role: "user", Text: longBody})
	tb.Cwd = "/proj/beta"
	if err := s.Put(ctx, ta, "/proj/alpha", "alpha", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, tb, "/proj/beta", "beta", nil); err != nil {
		t.Fatal(err)
	}

	scopeB := vault.ProjectScope{Restricted: true, Allowed: map[string]struct{}{"/proj/beta": {}}}
	hits, err := s.Scoped(scopeB).Search(ctx, Query{Text: "unique_cross_project_marker"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Thread.SourceID != "b1" {
		t.Fatalf("scoped search for project B = %+v, want thread b1", hits)
	}
}

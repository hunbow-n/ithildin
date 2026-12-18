package chats

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// NormalizePath cleans p and resolves symlinks on macOS (including /var ->
// /private/var and APFS case folding) by evaluating the deepest existing
// ancestor and re-joining any remaining non-existent tail.
func NormalizePath(p string) string {
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
	}
}

// gitProjectRoot reports whether dir is a git repository or worktree root and
// returns its canonical project root. For git worktrees (.git file with
// gitdir: and <gitdir>/commondir), it resolves to the main repository root
// (or the bare repository directory when commondir does not end in ".git").
// For git submodules (no commondir file), dir itself is returned.
func gitProjectRoot(dir string) (string, bool) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return dir, true
	}
	if !info.Mode().IsRegular() {
		return "", false
	}
	f, err := os.Open(gitPath)
	if err != nil {
		return dir, true
	}
	b, _ := io.ReadAll(io.LimitReader(f, 4096))
	f.Close()

	gitdir := ""
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:"); ok {
			gitdir = strings.TrimSpace(rest)
			break
		}
	}
	if gitdir == "" {
		return dir, true
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	gitdir = NormalizePath(gitdir)

	commonBytes, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		// Submodule or separate-git-dir without commondir: keep dir itself.
		return dir, true
	}
	common := strings.TrimSpace(string(commonBytes))
	if common == "" {
		return dir, true
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitdir, common)
	}
	common = NormalizePath(common)
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common), true
	}
	// Bare repository: common itself is the repository root.
	return common, true
}

const codexRootsTTL = 30 * time.Second

// ProjectResolver maps a working directory to a canonical project (key, name):
// enclosing git repository (with worktree resolution) inside a Codex root >
// Codex project root > cwd itself; empty cwd maps to "(none)".
//
// ProjectResolver is safe for concurrent use.
type ProjectResolver struct {
	home     string
	codexDir string

	mu       sync.RWMutex
	roots    map[string]string
	rootsAt  time.Time
	rootsSet bool // true when roots were supplied explicitly and should not auto-reload
}

// NewProjectResolver builds a resolver for home. When roots is non-nil, those
// Codex project roots are used directly; when nil, Codex roots are loaded
// lazily from CodexHome(home) and refreshed periodically (or via SetRoots).
func NewProjectResolver(home string, roots map[string]string) *ProjectResolver {
	pr := &ProjectResolver{
		home:     NormalizePath(home),
		codexDir: CodexHome(home),
	}
	if roots != nil {
		pr.roots = normalizeRoots(roots)
		pr.rootsSet = true
	}
	return pr
}

func normalizeRoots(roots map[string]string) map[string]string {
	out := make(map[string]string, len(roots))
	for k, v := range roots {
		nk := NormalizePath(k)
		if nk != "" {
			out[nk] = v
		}
	}
	return out
}

// SetRoots updates the cached Codex project roots (for example after a sync run).
func (p *ProjectResolver) SetRoots(roots map[string]string) {
	if p == nil {
		return
	}
	norm := normalizeRoots(roots)
	p.mu.Lock()
	p.roots = norm
	p.rootsAt = time.Now()
	p.mu.Unlock()
}

func (p *ProjectResolver) currentRoots() map[string]string {
	p.mu.RLock()
	if p.rootsSet || (!p.rootsAt.IsZero() && time.Since(p.rootsAt) < codexRootsTTL) {
		r := p.roots
		p.mu.RUnlock()
		return r
	}
	p.mu.RUnlock()

	loaded := normalizeRoots(CodexRoots(p.codexDir))
	p.mu.Lock()
	if !p.rootsSet {
		p.roots = loaded
		p.rootsAt = time.Now()
	}
	r := p.roots
	p.mu.Unlock()
	return r
}

// Resolve returns the canonical project key and display name for cwd.
func (p *ProjectResolver) Resolve(cwd string) (key, name string) {
	if cwd == "" {
		return "(none)", "Без папки"
	}
	norm := NormalizePath(cwd)
	roots := p.currentRoots()
	return p.find(norm, roots)
}

// Cached returns a single-threaded caching wrapper around Resolve, suitable
// for batch operations like Syncer.Run and Store.Regroup.
func (p *ProjectResolver) Cached() func(cwd string) (key, name string) {
	cache := map[string][2]string{}
	roots := p.currentRoots()
	return func(cwd string) (string, string) {
		if cwd == "" {
			return "(none)", "Без папки"
		}
		if v, ok := cache[cwd]; ok {
			return v[0], v[1]
		}
		key, name := p.find(NormalizePath(cwd), roots)
		cache[cwd] = [2]string{key, name}
		return key, name
	}
}

func (p *ProjectResolver) find(cwd string, roots map[string]string) (string, string) {
	// A Codex root that is the home folder itself (Codex lets you open ~)
	// would swallow every project, so it only claims the home folder.
	best := ""
	for root := range roots {
		if root == p.home && cwd != root {
			continue
		}
		if (cwd == root || strings.HasPrefix(cwd, root+"/")) && len(root) > len(best) {
			best = root
		}
	}
	// A git repository inside a Codex root is the more specific project.
	for d := cwd; d != "/" && d != "." && d != p.home && len(d) > len(best); d = filepath.Dir(d) {
		if root, ok := gitProjectRoot(d); ok {
			if name := roots[root]; name != "" {
				return root, name
			}
			return root, filepath.Base(root)
		}
	}
	if best != "" {
		return best, roots[best]
	}
	if cwd == p.home && cwd != "" {
		return cwd, "~"
	}
	return cwd, filepath.Base(cwd)
}

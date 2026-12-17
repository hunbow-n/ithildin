package chats

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

// Syncer imports agent histories into the Store. Re-running it is cheap:
// unchanged threads are skipped by their change marker.
type Syncer struct {
	Store             *Store
	Home              string
	Redact            Redactor
	ClaudeProfilesDir string
	runMu             sync.Mutex

	mu   sync.Mutex
	last Report
}

// Report describes one sync run.
type Report struct {
	Started  time.Time      `json:"started"`
	Millis   int64          `json:"ms"`
	Scanned  map[string]int `json:"scanned"`
	Imported map[string]int `json:"imported"`
	Skipped  int            `json:"unchanged"`
	Merged   int            `json:"merged_duplicates"`
	Errors   []string       `json:"errors,omitempty"`
	Running  bool           `json:"running"`
}

func (s *Syncer) Last() Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// projectResolver maps a working directory to a project: a Codex project
// root when one contains it, else the enclosing git repository, else the
// directory itself.
type projectResolver struct {
	home  string
	roots map[string]string
	cache map[string][2]string
}

func (p *projectResolver) resolve(cwd string) (key, name string) {
	if cwd == "" {
		return "(none)", "Без папки"
	}
	if v, ok := p.cache[cwd]; ok {
		return v[0], v[1]
	}
	key, name = p.find(filepath.Clean(cwd))
	p.cache[cwd] = [2]string{key, name}
	return
}

func (p *projectResolver) find(cwd string) (string, string) {
	// A Codex root that is the home folder itself (Codex lets you open ~)
	// would swallow every project, so it only claims the home folder.
	best := ""
	for root := range p.roots {
		if root == p.home && cwd != root {
			continue
		}
		if (cwd == root || strings.HasPrefix(cwd, root+"/")) && len(root) > len(best) {
			best = root
		}
	}
	// A git repository inside a Codex root is the more specific project.
	for d := cwd; d != "/" && d != "." && d != p.home && len(d) > len(best); d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, filepath.Base(d)
		}
	}
	if best != "" {
		return best, p.roots[best]
	}
	if cwd == p.home {
		return cwd, "~"
	}
	return cwd, filepath.Base(cwd)
}

// Run imports everything that changed since the last run.
func (s *Syncer) Run(ctx context.Context) Report {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	r := Report{Started: time.Now(), Scanned: map[string]int{}, Imported: map[string]int{}, Running: true}
	s.mu.Lock()
	s.last.Running = true
	s.mu.Unlock()
	defer func() {
		r.Millis = time.Since(r.Started).Milliseconds()
		r.Running = false
		s.mu.Lock()
		s.last = r
		s.mu.Unlock()
	}()
	codexDir := CodexHome(s.Home)
	metas, roots, err := CodexThreads(ctx, codexDir)
	if err != nil && !os.IsNotExist(err) {
		if _, statErr := os.Stat(codexDir); statErr == nil {
			r.Errors = append(r.Errors, "codex: "+err.Error())
		}
	}
	pr := &projectResolver{home: s.Home, roots: roots, cache: map[string][2]string{}}
	put := func(t *Thread) {
		key, name := pr.resolve(t.Cwd)
		if err := s.Store.Put(ctx, t, key, name, s.Redact); err != nil {
			r.Errors = append(r.Errors, t.Source+" "+t.SourceID+": "+err.Error())
			return
		}
		r.Imported[t.Source]++
	}

	// Claude Code first: Codex imports of Claude sessions merge into these.
	files, _ := filepath.Glob(filepath.Join(s.Home, ".claude", "projects", "*", "*.jsonl"))
	sort.Strings(files)
	if s.ClaudeProfilesDir != "" {
		profiles, err := os.ReadDir(s.ClaudeProfilesDir)
		if err != nil && !os.IsNotExist(err) {
			r.Errors = append(r.Errors, "claude profiles: "+err.Error())
		}
		for _, profile := range profiles {
			if !profile.IsDir() {
				continue
			}
			matches, err := filepath.Glob(filepath.Join(s.ClaudeProfilesDir, profile.Name(), "config", "projects", "*", "*.jsonl"))
			if err != nil {
				r.Errors = append(r.Errors, "claude profiles: "+err.Error())
				continue
			}
			files = append(files, matches...)
		}
	}
	claudeIDs := map[string]bool{}
	for _, f := range files {
		if ctx.Err() != nil {
			return r
		}
		r.Scanned["claude"]++
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if claudeIDs[id] {
			continue
		}
		claudeIDs[id] = true
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		if s.Store.ThreadVersion("claude", id) == versionOf(st) {
			r.Skipped++
			continue
		}
		t, err := ParseClaude(f)
		if err != nil {
			r.Errors = append(r.Errors, "claude "+id+": "+err.Error())
			continue
		}
		if len(t.Msgs) == 0 {
			continue
		}
		put(t)
	}
	// Sessions Claude Code already deleted stay in the archive.
	for _, id := range s.Store.SourceIDs("claude") {
		claudeIDs[id] = true
	}

	if len(metas) > 0 {
		hist, err := openRO(filepath.Join(codexDir, "thread_history_1.sqlite"))
		if err != nil {
			r.Errors = append(r.Errors, "codex history: "+err.Error())
			hist = nil
		}
		imported := codexImportedFromClaude(codexDir)
		for _, m := range metas {
			if ctx.Err() != nil {
				break
			}
			r.Scanned["codex"]++
			if cid, ok := imported[m.ID]; ok && claudeIDs[cid] {
				r.Merged++
				continue
			}
			if s.Store.ThreadVersion("codex", m.ID) == CodexVersion(ctx, hist, m) {
				r.Skipped++
				continue
			}
			t, err := ParseCodex(ctx, hist, m)
			if err != nil {
				r.Errors = append(r.Errors, "codex "+m.ID+": "+err.Error())
				continue
			}
			if len(t.Msgs) == 0 {
				continue
			}
			if cid, ok := imported[m.ID]; ok {
				t.Parent = "claude:" + cid
			}
			put(t)
		}
		if hist != nil {
			closeRO(hist)
		}
	}

	qfiles, _ := filepath.Glob(filepath.Join(s.Home, ".qwen", "projects", "*", "chats", "*.jsonl"))
	for _, f := range qfiles {
		if ctx.Err() != nil {
			return r
		}
		r.Scanned["qwen"]++
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if s.Store.ThreadVersion("qwen", id) == versionOf(st) {
			r.Skipped++
			continue
		}
		t, err := ParseQwen(f)
		if err != nil {
			r.Errors = append(r.Errors, "qwen "+id+": "+err.Error())
			continue
		}
		t.SourceID = id
		if len(t.Msgs) == 0 {
			continue
		}
		put(t)
	}

	if ocPath := OpenCodeDB(s.Home); statOK(ocPath) {
		s.syncOpenCode(ctx, ocPath, &r, put)
	}

	for _, f := range DSHSessions(s.Home) {
		if ctx.Err() != nil {
			return r
		}
		r.Scanned["dsh"]++
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		// dsh names the session folder after the session id.
		if s.Store.ThreadVersion("dsh", filepath.Base(filepath.Dir(f))) == versionOf(st) {
			r.Skipped++
			continue
		}
		t, err := ParseDSH(f)
		if err != nil {
			r.Errors = append(r.Errors, "dsh "+filepath.Base(filepath.Dir(f))+": "+err.Error())
			continue
		}
		if len(t.Msgs) == 0 {
			continue
		}
		put(t)
	}

	agyFiles := AntigravitySessions(s.Home)
	var agyMeta map[string]antigravityMeta
	if len(agyFiles) > 0 {
		agyMeta = AntigravitySummaries(ctx, s.Home)
	}
	for _, f := range agyFiles {
		if ctx.Err() != nil {
			return r
		}
		r.Scanned["antigravity"]++
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		id := AntigravitySessionID(f)
		meta := agyMeta[id]
		ver := antigravityVersion(st, meta)
		if s.Store.ThreadVersion("antigravity", id) == ver {
			r.Skipped++
			continue
		}
		t, err := ParseAntigravity(f)
		if err != nil {
			r.Errors = append(r.Errors, "antigravity "+id+": "+err.Error())
			continue
		}
		t.Version = ver
		if meta.Cwd != "" {
			t.Cwd = meta.Cwd
		}
		if meta.Title != "" {
			t.Title = meta.Title
		}
		if meta.ParentID != "" {
			t.Parent = "antigravity:" + meta.ParentID
			t.Subagent = true
		}
		if len(t.Msgs) == 0 {
			continue
		}
		put(t)
	}
	// Re-group threads whose project rule changed (cheap: cached per cwd).
	if n, err := s.Store.Regroup(ctx, pr.resolve); err != nil {
		r.Errors = append(r.Errors, "regroup: "+err.Error())
	} else if n > 0 {
		r.Imported["regrouped"] = n
	}
	if len(r.Imported) > 0 {
		_, _ = s.Store.Prune()
		_ = s.Store.Compact()
		debug.FreeOSMemory()
	}
	return r
}

func statOK(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// syncOpenCode imports changed OpenCode sessions.
func (s *Syncer) syncOpenCode(ctx context.Context, path string, r *Report, put func(*Thread)) {
	db, err := openRO(path)
	if err != nil {
		r.Errors = append(r.Errors, "opencode: "+err.Error())
		return
	}
	defer closeRO(db)
	metas, err := OpenCodeSessions(ctx, db)
	if err != nil {
		r.Errors = append(r.Errors, "opencode: "+err.Error())
		return
	}
	for _, m := range metas {
		if ctx.Err() != nil {
			return
		}
		r.Scanned["opencode"]++
		if s.Store.ThreadVersion("opencode", m.ID) == m.Version() {
			r.Skipped++
			continue
		}
		t, err := ParseOpenCode(ctx, db, m)
		if err != nil {
			r.Errors = append(r.Errors, "opencode "+m.ID+": "+err.Error())
			continue
		}
		if len(t.Msgs) == 0 {
			continue
		}
		put(t)
	}
}

func versionOf(st os.FileInfo) string {
	return itoa(st.Size()) + "-" + itoa(st.ModTime().UnixNano())
}

func itoa(n int64) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// SourceIDs lists stored thread ids of one source.
func (s *Store) SourceIDs(source string) []string {
	rows, err := s.db.Query(`SELECT source_id FROM threads WHERE source=?`, source)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

package chats

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// Query is a search request. Variants are alternative phrasings (synonyms,
// translations) that the calling agent may add; any of them can match.
type Query struct {
	Text        string             `json:"query"`
	Variants    []string           `json:"variants,omitempty"`
	Project     string             `json:"project,omitempty"` // name substring
	Source      string             `json:"source,omitempty"`  // claude | codex | qwen | opencode | dsh | antigravity
	Since       int64              `json:"since_ms,omitempty"`
	Until       int64              `json:"until_ms,omitempty"`
	Limit       int                `json:"limit,omitempty"`
	Subagent    bool               `json:"include_subagents,omitempty"`
	Scope       vault.ProjectScope `json:"-"`
	SourceScope vault.SourceScope  `json:"-"`
}

// projectInClause builds a SQL IN predicate for scope on col (e.g. "p.key").
// When denyAll is true, the caller must return an empty result without running
// the query.
func projectInClause(col string, scope vault.ProjectScope) (clause string, args []any, denyAll bool) {
	if !scope.Restricted {
		return "", nil, false
	}
	keys := scope.Keys()
	if len(keys) == 0 {
		return "", nil, true
	}
	placeholders := make([]string, len(keys))
	args = make([]any, len(keys))
	for i, k := range keys {
		placeholders[i] = "?"
		args[i] = k
	}
	return col + " IN (" + strings.Join(placeholders, ",") + ")", args, false
}

// sourceInClause builds a SQL predicate for scope on col (e.g. "t.source").
// When denyAll is true, the caller must return an empty result without running
// the query.
func sourceInClause(col string, scope vault.SourceScope) (clause string, args []any, denyAll bool) {
	if !scope.Restricted {
		return "", nil, false
	}
	if scope.AllowOnly {
		keys := scope.AllowedKeys()
		if len(keys) == 0 {
			return "", nil, true
		}
		placeholders := make([]string, len(keys))
		args = make([]any, len(keys))
		for i, k := range keys {
			placeholders[i] = "?"
			args[i] = k
		}
		return col + " IN (" + strings.Join(placeholders, ",") + ")", args, false
	}
	denied := scope.DeniedKeys()
	if len(denied) == 0 {
		return "", nil, false
	}
	placeholders := make([]string, len(denied))
	args = make([]any, len(denied))
	for i, k := range denied {
		placeholders[i] = "?"
		args[i] = k
	}
	return col + " != '' AND " + col + " NOT IN (" + strings.Join(placeholders, ",") + ")", args, false
}

// ScopedStore is a read view of Store restricted by project and chat source scopes.
type ScopedStore struct {
	store   *Store
	scope   vault.ProjectScope
	sources vault.SourceScope
}

// Scoped returns a view of Store that enforces scope on every query.
func (s *Store) Scoped(scope vault.ProjectScope) ScopedStore {
	return ScopedStore{store: s, scope: scope}
}

// ScopedFor returns a view of Store that enforces both project and source
// restrictions on every query.
func (s *Store) ScopedFor(scope vault.ProjectScope, sources vault.SourceScope) ScopedStore {
	return ScopedStore{store: s, scope: scope, sources: sources}
}

func (ss ScopedStore) Search(ctx context.Context, q Query) ([]Hit, error) {
	q.Scope = ss.scope
	q.SourceScope = ss.sources
	return ss.store.Search(ctx, q)
}

func (ss ScopedStore) FindThread(ctx context.Context, ref string) (Thread, error) {
	return ss.store.findThread(ctx, ref, ss.scope, ss.sources)
}

func (ss ScopedStore) Projects(ctx context.Context) ([]Project, error) {
	return ss.ProjectsOf(ctx, "")
}

func (ss ScopedStore) ProjectsOf(ctx context.Context, source string) ([]Project, error) {
	return ss.store.projectsOf(ctx, source, ss.scope, ss.sources)
}

func (ss ScopedStore) Threads(ctx context.Context, projectID int64, source string, limit int) ([]Thread, error) {
	return ss.store.threads(ctx, projectID, source, limit, ss.scope, ss.sources)
}

func (ss ScopedStore) Stats() (Stats, error) {
	return ss.store.statsScoped(ss.scope, ss.sources)
}

// Hit is one thread that matched, with its best message.
type Hit struct {
	Thread  Thread  `json:"thread"`
	Seq     int     `json:"seq"`
	Role    string  `json:"role"`
	Time    int64   `json:"ts_ms"`
	Snippet string  `json:"snippet"`
	Score   float64 `json:"score"`
	Matches int     `json:"matches"`
	// Partial: the thread contains only some of the query words.
	Partial bool `json:"partial,omitempty"`
}

// ftsExpr builds an FTS5 MATCH expression: within one phrasing all terms
// must match (as stem prefixes), phrasings are OR-ed.
func ftsExpr(q Query) (string, [][]string) { return ftsExprMode(q, " AND ") }

func ftsExprMode(q Query, join string) (string, [][]string) {
	var groups []string
	var terms [][]string
	for _, text := range append([]string{q.Text}, q.Variants...) {
		ts := QueryTerms(text)
		if len(ts) == 0 {
			continue
		}
		parts := make([]string, len(ts))
		for i, t := range ts {
			parts[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"*`
		}
		groups = append(groups, "("+strings.Join(parts, join)+")")
		terms = append(terms, ts)
	}
	return strings.Join(groups, " OR "), terms
}

// Search returns matching threads, best first. Threads that contain every
// word come first; if there are fewer than the limit, threads that contain
// only some of the words follow, so a half-remembered query still finds
// something.
func (s *Store) Search(ctx context.Context, q Query) ([]Hit, error) {
	if q.Limit <= 0 || q.Limit > 50 {
		q.Limit = 10
	}
	hits, err := s.search(ctx, q, " AND ")
	if err != nil || len(hits) >= q.Limit {
		return hits, err
	}
	n := 0
	for _, t := range append([]string{q.Text}, q.Variants...) {
		n = max(n, len(QueryTerms(t)))
	}
	if n < 2 {
		return hits, nil
	}
	more, err := s.search(ctx, q, " OR ")
	if err != nil {
		return hits, nil
	}
	seen := map[int64]bool{}
	for _, h := range hits {
		seen[h.Thread.ID] = true
	}
	for _, h := range more {
		if len(hits) >= q.Limit {
			break
		}
		if !seen[h.Thread.ID] {
			h.Partial = true
			hits = append(hits, h)
		}
	}
	return hits, nil
}

func (s *Store) search(ctx context.Context, q Query, join string) ([]Hit, error) {
	expr, terms := ftsExprMode(q, join)
	if expr == "" {
		return nil, fmt.Errorf("empty query")
	}
	if q.Limit <= 0 || q.Limit > 50 {
		q.Limit = 10
	}
	scopeClause, scopeArgs, denyAll := projectInClause("p.key", q.Scope)
	if denyAll {
		return nil, nil
	}
	srcClause, srcArgs, srcDeny := sourceInClause("t.source", q.SourceScope)
	if srcDeny || (q.Source != "" && !q.SourceScope.Allows(q.Source)) {
		return nil, nil
	}
	where := []string{"fts MATCH ?"}
	args := []any{expr}
	if scopeClause != "" {
		where = append(where, scopeClause)
		args = append(args, scopeArgs...)
	}
	if srcClause != "" {
		where = append(where, srcClause)
		args = append(args, srcArgs...)
	}
	if q.Source != "" {
		where = append(where, "t.source = ?")
		args = append(args, q.Source)
	}
	if q.Project != "" {
		where = append(where, "lower(p.name) LIKE ?")
		args = append(args, "%"+strings.ToLower(q.Project)+"%")
	}
	if q.Since > 0 {
		where = append(where, "m.ts_ms >= ?")
		args = append(args, q.Since)
	}
	if q.Until > 0 {
		where = append(where, "m.ts_ms <= ?")
		args = append(args, q.Until)
	}
	if !q.Subagent {
		where = append(where, "t.subagent = 0")
	}
	// bm25 is negative: smaller is better. Your own words weigh most.
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.thread_id, m.seq, m.role, m.ts_ms, m.hash, m.chunk, m.off, m.size, bm25(fts, 4.0, 1.5, 0.5) AS r
		FROM fts JOIN messages m ON m.id = fts.rowid
		JOIN threads t ON t.id = m.thread_id
		LEFT JOIN projects p ON p.id = t.project_id
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY r LIMIT 400`, args...)
	if err != nil {
		return nil, err
	}
	type cand struct {
		tid     int64
		seq     int
		role    string
		ts      int64
		hash    []byte
		chunk   int
		off     int
		size    int
		score   float64
		matches int
		title   bool
	}
	best := map[int64]*cand{}
	now := float64(time.Now().UnixMilli())
	for rows.Next() {
		var c cand
		var r float64
		if err := rows.Scan(&c.tid, &c.seq, &c.role, &c.ts, &c.hash, &c.chunk, &c.off, &c.size, &r); err != nil {
			rows.Close()
			return nil, err
		}
		// Gentle recency boost: a year-old hit keeps ~70% of its score.
		ageDays := math.Max(0, (now-float64(c.ts))/86400000)
		c.score = -r * (1 / (1 + ageDays/730))
		if b, ok := best[c.tid]; ok {
			b.matches++
			if c.score > b.score {
				c.matches = b.matches
				best[c.tid] = &c
			}
			continue
		}
		c.matches = 1
		best[c.tid] = &c
	}
	rows.Close()
	// Thread titles: a title hit is strong evidence on its own.
	trows, err := s.db.QueryContext(ctx, `SELECT titles.rowid, bm25(titles) FROM titles
		JOIN threads t ON t.id = titles.rowid
		LEFT JOIN projects p ON p.id = t.project_id
		WHERE titles MATCH ? `+titleFilter(q, scopeClause, srcClause)+` ORDER BY 2 LIMIT 50`, titleArgs(expr, q, scopeArgs, srcArgs)...)
	if err != nil {
		return nil, fmt.Errorf("title search: %w", err)
	}
	{
		for trows.Next() {
			var tid int64
			var r float64
			if trows.Scan(&tid, &r) != nil {
				continue
			}
			bonus := -r * 6
			if b, ok := best[tid]; ok {
				b.score += bonus
				b.title = true
				continue
			}
			best[tid] = &cand{tid: tid, score: bonus, title: true, chunk: -2}
		}
		trows.Close()
	}
	list := make([]*cand, 0, len(best))
	for _, c := range best {
		// Threads with several matching messages rank higher.
		if c.matches > 1 {
			c.score *= 1 + 0.15*math.Log1p(float64(c.matches-1))
		}
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].score > list[j].score })
	if len(list) > q.Limit {
		list = list[:q.Limit]
	}
	var hits []Hit
	for _, c := range list {
		t, err := s.thread(ctx, c.tid)
		if err != nil {
			continue
		}
		var text string
		if c.chunk == -2 {
			text = t.Title
			c.ts = t.Updated
		} else {
			text, _ = s.text(c.tid, c.chunk, c.off, c.size, c.hash)
		}
		hits = append(hits, Hit{Thread: t, Seq: c.seq, Role: c.role, Time: c.ts, Score: math.Round(c.score*100) / 100,
			Matches: c.matches, Snippet: snippet(text, terms, 220)})
	}
	return hits, nil
}

// snippet cuts text around the first word whose stem matches a term and
// marks matched words with «».
func snippet(text string, terms [][]string, width int) string {
	want := map[string]bool{}
	for _, g := range terms {
		for _, t := range g {
			want[t] = true
		}
	}
	type span struct{ s, e int }
	var hits []span
	Words(text, func(w string, s, e int) bool {
		st := Stem(w)
		for t := range want {
			if strings.HasPrefix(st, t) {
				hits = append(hits, span{s, e})
				break
			}
		}
		return len(hits) < 50
	})
	start := 0
	if len(hits) > 0 {
		start = hits[0].s - width/3
	}
	if start < 0 {
		start = 0
	}
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	end := start + width*2
	if end > len(text) {
		end = len(text)
	}
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end++
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	pos := start
	for _, h := range hits {
		if h.s < start || h.e > end {
			continue
		}
		b.WriteString(text[pos:h.s])
		b.WriteString("«" + text[h.s:h.e] + "»")
		pos = h.e
	}
	b.WriteString(text[pos:end])
	if end < len(text) {
		b.WriteString("…")
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func (s *Store) thread(ctx context.Context, id int64) (Thread, error) {
	var t Thread
	var sub int
	var proj, pkey sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT t.id, t.source, t.source_id, t.title, t.cwd, t.branch, t.model, t.parent, t.subagent,
		t.created_ms, t.updated_ms, t.messages, coalesce(t.project_id,0), p.name, p.key, t.source_path
		FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE t.id=?`, id).
		Scan(&t.ID, &t.Source, &t.SourceID, &t.Title, &t.Cwd, &t.Branch, &t.Model, &t.Parent, &sub,
			&t.Created, &t.Updated, &t.Messages, &t.ProjectID, &proj, &pkey, &t.SourcePath)
	t.Subagent = sub == 1
	t.Project = proj.String
	t.ProjectKey = pkey.String
	return t, err
}

// Thread returns a thread's metadata.
func (s *Store) Thread(ctx context.Context, id int64) (Thread, error) { return s.thread(ctx, id) }

// FindThread looks a thread up by "source:source_id" or by source id alone.
func (s *Store) FindThread(ctx context.Context, ref string) (Thread, error) {
	return s.findThread(ctx, ref, vault.ProjectScope{}, vault.SourceScope{})
}

func (s *Store) findThread(ctx context.Context, ref string, scope vault.ProjectScope, sources vault.SourceScope) (Thread, error) {
	scopeClause, scopeArgs, denyAll := projectInClause("p.key", scope)
	srcClause, srcArgs, srcDeny := sourceInClause("t.source", sources)
	if denyAll || srcDeny {
		return Thread{}, fmt.Errorf("no thread %q", ref)
	}
	var id int64
	src, sid, ok := strings.Cut(ref, ":")
	var q, order string
	var args, orderArgs []any
	if ok && vault.IsKnownChatSource(src) {
		if !sources.Allows(src) {
			return Thread{}, fmt.Errorf("no thread %q", ref)
		}
		q = `SELECT t.id FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE t.source=? AND t.source_id=?`
		args = []any{src, sid}
	} else {
		q = `SELECT t.id FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE (t.source_id=? OR CAST(t.id AS TEXT)=?)`
		args = []any{ref, ref}
		// An archive id wins over another thread whose source id is the same digits.
		order, orderArgs = ` ORDER BY CAST(t.id AS TEXT)=? DESC`, []any{ref}
	}
	if scopeClause != "" {
		q += ` AND ` + scopeClause
		args = append(args, scopeArgs...)
	}
	if srcClause != "" {
		q += ` AND ` + srcClause
		args = append(args, srcArgs...)
	}
	if err := s.db.QueryRowContext(ctx, q+order+` LIMIT 1`, append(args, orderArgs...)...).Scan(&id); err != nil {
		return Thread{}, fmt.Errorf("no thread %q", ref)
	}
	t, err := s.thread(ctx, id)
	if err != nil || !scope.Allows(t.ProjectKey) || !sources.Allows(t.Source) {
		return Thread{}, fmt.Errorf("no thread %q", ref)
	}
	return t, nil
}

// MessagesOpts selects part of a thread.
type MessagesOpts struct {
	From, To     int  // seq range, inclusive; 0 = open
	IncludeTools bool // tool calls and outputs
	IncludeMeta  bool // injected instructions and thinking
	MaxBytes     int  // per-message cap, 0 = no cap
}

// Messages returns a thread's messages in order.
func (s *Store) Messages(ctx context.Context, threadID int64, o MessagesOpts) ([]Message, error) {
	q := `SELECT seq, role, kind, ts_ms, model, name, hash, chunk, off, size FROM messages WHERE thread_id=?`
	args := []any{threadID}
	if o.From > 0 {
		q += ` AND seq >= ?`
		args = append(args, o.From)
	}
	if o.To > 0 {
		q += ` AND seq <= ?`
		args = append(args, o.To)
	}
	if !o.IncludeTools {
		q += ` AND kind NOT IN ('tool_call','tool_output')`
	}
	if !o.IncludeMeta {
		q += ` AND kind NOT IN ('meta','thinking')`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	type row struct {
		m                Message
		hash             []byte
		chunk, off, size int
	}
	var rs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.m.Seq, &r.m.Role, &r.m.Kind, &r.m.Time, &r.m.Model, &r.m.Name, &r.hash, &r.chunk, &r.off, &r.size); err != nil {
			return nil, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	for _, r := range rs {
		txt, err := s.text(threadID, r.chunk, r.off, r.size, r.hash)
		if err != nil {
			return nil, err
		}
		if o.MaxBytes > 0 && len(txt) > o.MaxBytes {
			cut := o.MaxBytes
			for cut > 0 && !utf8.RuneStart(txt[cut]) {
				cut--
			}
			txt = txt[:cut] + fmt.Sprintf("… [%d bytes more]", len(txt)-cut)
		}
		r.m.Text = txt
		out = append(out, r.m)
	}
	return out, nil
}

// Project is a folder of threads.
type Project struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Key     string `json:"path"`
	Threads int    `json:"threads"`
	Updated int64  `json:"updated_ms"`
}

// Projects lists projects with thread counts, most recently active first.
func (s *Store) Projects(ctx context.Context) ([]Project, error) {
	return s.ProjectsOf(ctx, "")
}

// ProjectsOf is Projects counting only one agent's threads ("" for all);
// projects without such threads are left out.
func (s *Store) ProjectsOf(ctx context.Context, source string) ([]Project, error) {
	return s.projectsOf(ctx, source, vault.ProjectScope{}, vault.SourceScope{})
}

func (s *Store) projectsOf(ctx context.Context, source string, scope vault.ProjectScope, sources vault.SourceScope) ([]Project, error) {
	scopeClause, scopeArgs, denyAll := projectInClause("p.key", scope)
	srcClause, srcArgs, srcDeny := sourceInClause("t.source", sources)
	if denyAll || srcDeny || (source != "" && !sources.Allows(source)) {
		return []Project{}, nil
	}
	q := `SELECT p.id, p.name, p.key, count(t.id), coalesce(max(t.updated_ms),0)
		FROM projects p JOIN threads t ON t.project_id=p.id AND t.subagent=0 AND (?='' OR t.source=?)`
	args := []any{source, source}
	var where []string
	if scopeClause != "" {
		where = append(where, scopeClause)
		args = append(args, scopeArgs...)
	}
	if srcClause != "" {
		where = append(where, srcClause)
		args = append(args, srcArgs...)
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` GROUP BY p.id ORDER BY max(t.updated_ms) DESC, p.id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Key, &p.Threads, &p.Updated); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Threads lists threads, optionally of one project, newest first.
func (s *Store) Threads(ctx context.Context, projectID int64, source string, limit int) ([]Thread, error) {
	return s.threads(ctx, projectID, source, limit, vault.ProjectScope{}, vault.SourceScope{})
}

func (s *Store) threads(ctx context.Context, projectID int64, source string, limit int, scope vault.ProjectScope, sources vault.SourceScope) ([]Thread, error) {
	if limit <= 0 {
		limit = 100
	}
	scopeClause, scopeArgs, denyAll := projectInClause("p.key", scope)
	srcClause, srcArgs, srcDeny := sourceInClause("t.source", sources)
	if denyAll || srcDeny || (source != "" && !sources.Allows(source)) {
		return []Thread{}, nil
	}
	q := `SELECT t.id FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE t.subagent=0`
	args := []any{}
	if scopeClause != "" {
		q += ` AND ` + scopeClause
		args = append(args, scopeArgs...)
	}
	if srcClause != "" {
		q += ` AND ` + srcClause
		args = append(args, srcArgs...)
	}
	if projectID > 0 {
		q += ` AND t.project_id=?`
		args = append(args, projectID)
	}
	if source != "" {
		q += ` AND t.source=?`
		args = append(args, source)
	}
	q += ` ORDER BY t.updated_ms DESC, t.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]Thread, 0, len(ids))
	for _, id := range ids {
		if t, err := s.thread(ctx, id); err == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

// ResumeCommand returns the shell command that reopens a thread in its
// own agent.
func ResumeCommand(t Thread) string {
	cd := ""
	if t.Cwd != "" {
		cd = "cd " + shellQuote(t.Cwd) + " && "
	}
	switch t.Source {
	case "claude":
		if info, err := os.Stat(t.SourcePath); err != nil || !info.Mode().IsRegular() {
			return ""
		}
		dir := filepath.Dir(filepath.Dir(filepath.Dir(t.SourcePath)))
		if filepath.Base(dir) == "config" && filepath.Base(filepath.Dir(filepath.Dir(dir))) == "claude-profiles" {
			return cd + "ithil claude use " + shellQuote(filepath.Base(filepath.Dir(dir))) + " -- --resume " + shellQuote(t.SourceID)
		}
		id := t.SourceID
		if id == "" || strings.Trim(id, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			id = shellQuote(id)
		}
		return cd + "claude --resume " + id
	case "codex":
		return cd + "codex resume " + t.SourceID
	case "qwen":
		return cd + "qwen --resume " + t.SourceID
	case "opencode":
		return cd + "opencode --session " + shellQuote(t.SourceID)
	case "dsh":
		// The app is where dsh sessions continue; dsh:// cannot open one
		// session yet, so the user picks it from the app's list.
		if !dshAppInstalled() {
			return ""
		}
		return "open -b " + DSHBundleID
	case "antigravity":
		return cd + "agy --resume " + shellQuote(t.SourceID)
	}
	return ""
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func titleFilter(q Query, scopeClause, srcClause string) string {
	f := ""
	if scopeClause != "" {
		f += " AND " + scopeClause
	}
	if srcClause != "" {
		f += " AND " + srcClause
	}
	if q.Source != "" {
		f += " AND t.source = ?"
	}
	if q.Project != "" {
		f += " AND lower(p.name) LIKE ?"
	}
	if q.Since > 0 {
		f += " AND t.updated_ms >= ?"
	}
	if q.Until > 0 {
		f += " AND t.created_ms <= ?"
	}
	if !q.Subagent {
		f += " AND t.subagent = 0"
	}
	return f
}

func titleArgs(expr string, q Query, scopeArgs, srcArgs []any) []any {
	args := []any{expr}
	args = append(args, scopeArgs...)
	args = append(args, srcArgs...)
	if q.Source != "" {
		args = append(args, q.Source)
	}
	if q.Project != "" {
		args = append(args, "%"+strings.ToLower(q.Project)+"%")
	}
	if q.Since > 0 {
		args = append(args, q.Since)
	}
	if q.Until > 0 {
		args = append(args, q.Until)
	}
	return args
}

func (s *Store) statsScoped(scope vault.ProjectScope, sources vault.SourceScope) (Stats, error) {
	if !scope.Restricted && !sources.Restricted {
		return s.Stats()
	}
	st := Stats{BySource: map[string]int{}}
	scopeClause, scopeArgs, denyAll := projectInClause("p.key", scope)
	srcClause, srcArgs, srcDeny := sourceInClause("t.source", sources)
	if denyAll || srcDeny {
		return st, nil
	}
	var conds []string
	var whereArgs []any
	if scopeClause != "" {
		conds = append(conds, scopeClause)
		whereArgs = append(whereArgs, scopeArgs...)
	}
	if srcClause != "" {
		conds = append(conds, srcClause)
		whereArgs = append(whereArgs, srcArgs...)
	}
	whereSQL := strings.Join(conds, " AND ")
	if err := s.db.QueryRow(`SELECT count(DISTINCT t.project_id) FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE `+whereSQL, whereArgs...).Scan(&st.Projects); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE `+whereSQL, whereArgs...).Scan(&st.Threads); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(CASE WHEN m.indexed=1 THEN 1 ELSE 0 END),0), coalesce(sum(m.size),0)
		FROM messages m JOIN threads t ON t.id=m.thread_id LEFT JOIN projects p ON p.id=t.project_id WHERE `+whereSQL, whereArgs...).
		Scan(&st.Messages, &st.Indexed, &st.RawBytes); err != nil {
		return st, err
	}
	var chunkBytes, imgBytes int64
	if err := s.db.QueryRow(`SELECT coalesce(sum(length(c.z)),0)
		FROM chunks c JOIN threads t ON t.id=c.thread_id LEFT JOIN projects p ON p.id=t.project_id WHERE `+whereSQL, whereArgs...).
		Scan(&chunkBytes); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(length(i.data)),0) FROM images i
		WHERE substr(i.hash,1,16) IN (
			SELECT DISTINCT m.hash FROM messages m JOIN threads t ON t.id=m.thread_id LEFT JOIN projects p ON p.id=t.project_id
			WHERE m.chunk < 0 AND `+whereSQL+`
		)`, whereArgs...).Scan(&st.Blobs, &imgBytes); err != nil {
		return st, err
	}
	st.ZBytes = chunkBytes + imgBytes
	rows, err := s.db.Query(`SELECT t.source, count(*) FROM threads t LEFT JOIN projects p ON p.id=t.project_id WHERE `+whereSQL+` GROUP BY t.source`, whereArgs...)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		_ = rows.Scan(&k, &n)
		st.BySource[k] = n
	}
	return st, nil
}

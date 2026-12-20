// Package chats keeps a searchable, encrypted archive of AI agent chats
// (Claude Code, Codex, Qwen, OpenCode, DeepSeek Harness, Antigravity) grouped by project.
//
// Storage: one SQLite file encrypted page by page (Adiantum VFS). Message
// texts are stored once per distinct content (SHA-256), zstd-compressed.
// Search: FTS5 with a Russian/English Snowball tokenizer and BM25, over
// three columns (user, assistant, tools) weighted differently.
package chats

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum"
)

// Message kinds.
const (
	KindText       = "text"
	KindToolCall   = "tool_call"
	KindToolOutput = "tool_output"
	KindThinking   = "thinking"
	KindImage      = "image"
	KindMeta       = "meta" // injected instructions and context: stored, not indexed
)

// Message is one item of a thread.
type Message struct {
	Seq   int    `json:"seq"`
	Role  string `json:"role"` // user | assistant | tool | system
	Kind  string `json:"kind"`
	Time  int64  `json:"ts_ms"`
	Model string `json:"model,omitempty"`
	Text  string `json:"text"`
	Name  string `json:"name,omitempty"` // tool name
}

// Thread is one conversation.
type Thread struct {
	ID         int64     `json:"id"`
	Source     string    `json:"source"` // claude | codex | qwen | opencode | dsh | antigravity
	SourceID   string    `json:"source_id"`
	Title      string    `json:"title"`
	Cwd        string    `json:"cwd,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Model      string    `json:"model,omitempty"`
	Parent     string    `json:"parent,omitempty"`
	Created    int64     `json:"created_ms"`
	Updated    int64     `json:"updated_ms"`
	Messages   int       `json:"messages"`
	ProjectID  int64     `json:"project_id"`
	Project    string    `json:"project,omitempty"`
	ProjectKey string    `json:"-"`
	Subagent   bool      `json:"subagent,omitempty"`
	SourcePath string    `json:"-"`
	Version    string    `json:"-"` // change marker from the source (mtime/size or updated_at)
	Msgs       []Message `json:"-"`
}

// Store is the archive.
type Store struct {
	db  *sql.DB
	enc *zstd.Encoder
	dec *zstd.Decoder
	mu  sync.Mutex // serialises writers

	cacheMu sync.Mutex
	cache   map[chunkKey][]byte
}

const schema = `
PRAGMA journal_mode = WAL;
PRAGMA synchronous = NORMAL;
PRAGMA temp_store = memory;
PRAGMA foreign_keys = ON;
PRAGMA cache_size = -8000;
CREATE TABLE IF NOT EXISTS projects (
	id INTEGER PRIMARY KEY,
	key TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS threads (
	id INTEGER PRIMARY KEY,
	source TEXT NOT NULL,
	source_id TEXT NOT NULL,
	project_id INTEGER REFERENCES projects(id),
	title TEXT NOT NULL DEFAULT '',
	cwd TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	parent TEXT NOT NULL DEFAULT '',
	subagent INTEGER NOT NULL DEFAULT 0,
	created_ms INTEGER NOT NULL DEFAULT 0,
	updated_ms INTEGER NOT NULL DEFAULT 0,
	messages INTEGER NOT NULL DEFAULT 0,
	source_path TEXT NOT NULL DEFAULT '',
	version TEXT NOT NULL DEFAULT '',
	UNIQUE(source, source_id)
);
CREATE INDEX IF NOT EXISTS threads_project ON threads(project_id, updated_ms DESC);
CREATE INDEX IF NOT EXISTS threads_updated ON threads(updated_ms DESC);
-- Message texts of a thread, packed in order into ~512 KB chunks and
-- zstd-compressed together: repeats inside a thread compress away.
CREATE TABLE IF NOT EXISTS chunks (
	thread_id INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	n INTEGER NOT NULL,
	z BLOB NOT NULL,
	size INTEGER NOT NULL,
	PRIMARY KEY (thread_id, n)
) WITHOUT ROWID;
-- Images are stored once per content, uncompressed (already compressed).
CREATE TABLE IF NOT EXISTS images (
	hash BLOB PRIMARY KEY,
	data BLOB NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY,
	thread_id INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	role TEXT NOT NULL,
	kind TEXT NOT NULL,
	ts_ms INTEGER NOT NULL DEFAULT 0,
	model TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	hash BLOB NOT NULL,
	size INTEGER NOT NULL,
	chunk INTEGER NOT NULL,
	off INTEGER NOT NULL,
	indexed INTEGER NOT NULL DEFAULT 0,
	UNIQUE(thread_id, seq)
);
CREATE INDEX IF NOT EXISTS messages_indexed_hash ON messages(hash) WHERE indexed=1;
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(
	user, assistant, tools,
	content='', contentless_delete=1,
	tokenize='ithil_stem'
);
CREATE VIRTUAL TABLE IF NOT EXISTS titles USING fts5(
	title,
	content='', contentless_delete=1,
	tokenize='ithil_stem'
);
PRAGMA user_version = 2;
`

// Open opens or creates the archive at path, encrypted with key (32 bytes).
func Open(path string, key []byte) (*Store, error) {
	if len(key) != 32 {
		return nil, errors.New("chats: key must be 32 bytes")
	}
	dsn := "file:" + path + "?vfs=adiantum&_pragma=hexkey('" + hex.EncodeToString(key) + "')&_pragma=busy_timeout(10000)"
	db, err := driver.Open(dsn, func(c *sqlite3.Conn) error {
		return fts5.RegisterCustom(c, func(a *fts5.API) error {
			return a.CreateTokenizer("ithil_stem", func([]string) (fts5.Tokenizer, error) { return stemTokenizer{}, nil })
		})
	})
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("chats: open archive: %w", err)
	}
	for _, suf := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suf, 0o600)
	}
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithWindowSize(1<<20), zstd.WithEncoderConcurrency(1))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	db.SetMaxOpenConns(2)
	return &Store{db: db, enc: enc, dec: dec, cache: map[chunkKey][]byte{}}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for maintenance tools.
func (s *Store) DB() *sql.DB { return s.db }

// ThreadVersion returns the stored change marker for a thread.
func (s *Store) ThreadVersion(source, sourceID string) string {
	var v string
	_ = s.db.QueryRow(`SELECT version FROM threads WHERE source=? AND source_id=?`, source, sourceID).Scan(&v)
	return v
}

func (s *Store) projectID(tx *sql.Tx, key, name string) (int64, error) {
	var id int64
	err := tx.QueryRow(`SELECT id FROM projects WHERE key=?`, key).Scan(&id)
	if err == nil {
		if name != "" {
			_, _ = tx.Exec(`UPDATE projects SET name=? WHERE id=? AND name<>?`, name, id, name)
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO projects(key, name) VALUES(?, ?)`, key, name)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// column picks the FTS column for a message, or -1 to skip indexing.
func column(m Message) int {
	switch {
	case m.Kind == KindMeta || m.Kind == KindImage || m.Kind == KindThinking:
		return -1
	case m.Role == "user" && m.Kind == KindText:
		return 0
	case m.Role == "assistant" && m.Kind == KindText:
		return 1
	default:
		return 2
	}
}

// maxIndexBytes bounds how much of one message goes into the index: tool
// outputs can be megabytes of logs.
const maxIndexBytes = 16 << 10

// maxToolIndexBytes bounds tool calls and outputs, which rank low anyway.
const maxToolIndexBytes = 4 << 10

// chunkSize is the raw size of one compressed chunk of a thread.
const chunkSize = 512 << 10

// Redactor removes secrets from text before it is indexed or returned.
type Redactor func(string) string

// Put replaces a thread and its messages in one transaction.
func (s *Store) Put(ctx context.Context, t *Thread, projectKey, projectName string, redact Redactor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var tid int64
	// The thread's cached chunks are stale once it is rewritten.
	defer func() { s.dropCache(tid) }()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	pid, err := s.projectID(tx, projectKey, projectName)
	if err != nil {
		return err
	}
	err = tx.QueryRow(`SELECT id FROM threads WHERE source=? AND source_id=?`, t.Source, t.SourceID).Scan(&tid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.Exec(`INSERT INTO threads(source, source_id) VALUES(?, ?)`, t.Source, t.SourceID)
		if err != nil {
			return err
		}
		tid, _ = res.LastInsertId()
	case err != nil:
		return err
	default:
		// Drop old index rows, then the messages.
		if _, err := tx.Exec(`DELETE FROM fts WHERE rowid IN (SELECT id FROM messages WHERE thread_id=? AND indexed=1)`, tid); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE thread_id=?`, tid); err != nil {
			return err
		}
	}
	sub := 0
	if t.Subagent {
		sub = 1
	}
	if _, err := tx.Exec(`UPDATE threads SET project_id=?, title=?, cwd=?, branch=?, model=?, parent=?, subagent=?,
		created_ms=?, updated_ms=?, messages=?, source_path=?, version=? WHERE id=?`,
		pid, t.Title, t.Cwd, t.Branch, t.Model, t.Parent, sub, t.Created, t.Updated, len(t.Msgs), t.SourcePath, t.Version, tid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM chunks WHERE thread_id=?`, tid); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM titles WHERE rowid=?`, tid); err != nil {
		return err
	}
	if t.Title != "" {
		if _, err := tx.Exec(`INSERT INTO titles(rowid, title) VALUES(?, ?)`, tid, t.Title); err != nil {
			return err
		}
	}
	insChunk, err := tx.Prepare(`INSERT INTO chunks(thread_id, n, z, size) VALUES(?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer insChunk.Close()
	insImage, err := tx.Prepare(`INSERT INTO images(hash, data) VALUES(?, ?) ON CONFLICT(hash) DO NOTHING`)
	if err != nil {
		return err
	}
	defer insImage.Close()
	seenText, err := tx.Prepare(`SELECT 1 FROM messages m JOIN threads t ON t.id=m.thread_id WHERE m.hash=? AND m.indexed=1 AND t.project_id=? AND t.source=? LIMIT 1`)
	if err != nil {
		return err
	}
	defer seenText.Close()
	insMsg, err := tx.Prepare(`INSERT INTO messages(thread_id, seq, role, kind, ts_ms, model, name, hash, size, chunk, off, indexed) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer insMsg.Close()
	insFTS := [3]*sql.Stmt{}
	for i, col := range []string{"user", "assistant", "tools"} {
		if insFTS[i], err = tx.Prepare(`INSERT INTO fts(rowid, ` + col + `) VALUES(?, ?)`); err != nil {
			return err
		}
		defer insFTS[i].Close()
	}
	var buf []byte
	n := 0
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if _, err := insChunk.Exec(tid, n, s.enc.EncodeAll(buf, nil), len(buf)); err != nil {
			return err
		}
		n++
		buf = buf[:0]
		return nil
	}
	for _, m := range t.Msgs {
		h := sha256.Sum256([]byte(m.Text))
		chunk, off := -1, 0
		if m.Kind == KindImage && strings.HasPrefix(m.Text, "data:") {
			if _, err := insImage.Exec(h[:], []byte(m.Text)); err != nil {
				return err
			}
		} else {
			if len(buf) > 0 && len(buf)+len(m.Text) > chunkSize {
				if err := flush(); err != nil {
					return err
				}
			}
			chunk, off = n, len(buf)
			buf = append(buf, m.Text...)
		}
		col := column(m)
		indexed := 0
		if col >= 0 && strings.TrimSpace(m.Text) != "" {
			// Long texts repeated across threads (pasted instructions,
			// file dumps) are indexed once.
			dup := false
			if len(m.Text) > 512 {
				var one int
				dup = seenText.QueryRow(h[:16], pid, t.Source).Scan(&one) == nil
			}
			if !dup {
				indexed = 1
			}
		}
		res, err := insMsg.Exec(tid, m.Seq, m.Role, m.Kind, m.Time, m.Model, m.Name, h[:16], len(m.Text), chunk, off, indexed)
		if err != nil {
			return err
		}
		if indexed == 1 {
			mid, _ := res.LastInsertId()
			txt := m.Text
			limit := maxIndexBytes
			if col == 2 {
				limit = maxToolIndexBytes
			}
			if len(txt) > limit {
				cut := limit
				for cut > 0 && !utf8.RuneStart(txt[cut]) {
					cut--
				}
				txt = txt[:cut]
			}
			if m.Name != "" {
				txt = m.Name + " " + txt
			}
			if redact != nil {
				txt = redact(txt)
			}
			if _, err := insFTS[col].Exec(mid, txt); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return tx.Commit()
}

type chunkKey struct {
	tid int64
	n   int
}

// text returns one message's text from its chunk (or the image table).
func (s *Store) text(tid int64, chunk, off, size int, hash []byte) (string, error) {
	if chunk < 0 {
		var data []byte
		err := s.db.QueryRow(`SELECT data FROM images WHERE substr(hash,1,16)=?`, hash).Scan(&data)
		return string(data), err
	}
	b, err := s.chunk(tid, chunk)
	if err != nil {
		return "", err
	}
	if off+size > len(b) {
		return "", fmt.Errorf("chats: damaged chunk %d of thread %d", chunk, tid)
	}
	return string(b[off : off+size]), nil
}

func (s *Store) chunk(tid int64, n int) ([]byte, error) {
	k := chunkKey{tid, n}
	s.cacheMu.Lock()
	if b, ok := s.cache[k]; ok {
		s.cacheMu.Unlock()
		return b, nil
	}
	s.cacheMu.Unlock()
	var z []byte
	if err := s.db.QueryRow(`SELECT z FROM chunks WHERE thread_id=? AND n=?`, tid, n).Scan(&z); err != nil {
		return nil, err
	}
	b, err := s.dec.DecodeAll(z, nil)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	if len(s.cache) >= 16 {
		for key := range s.cache {
			delete(s.cache, key)
			break
		}
	}
	s.cache[k] = b
	s.cacheMu.Unlock()
	return b, nil
}

func (s *Store) dropCache(tid int64) {
	s.cacheMu.Lock()
	for k := range s.cache {
		if k.tid == tid {
			delete(s.cache, k)
		}
	}
	s.cacheMu.Unlock()
}

// Prune removes images no message references.
func (s *Store) Prune() (int64, error) {
	res, err := s.db.Exec(`DELETE FROM images WHERE substr(hash,1,16) NOT IN (SELECT hash FROM messages WHERE chunk < 0)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Regroup moves threads to the project resolve now gives for their
// working directory and drops projects left empty. It returns how many
// threads moved.
func (s *Store) Regroup(ctx context.Context, resolve func(cwd string) (key, name string)) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, coalesce(t.cwd,''), coalesce(p.key,'') FROM threads t LEFT JOIN projects p ON p.id=t.project_id`)
	if err != nil {
		return 0, err
	}
	type move struct {
		id        int64
		key, name string
	}
	var moves []move
	for rows.Next() {
		var id int64
		var cwd, cur string
		if err := rows.Scan(&id, &cwd, &cur); err != nil {
			rows.Close()
			return 0, err
		}
		if cwd != "" && cur != "" {
			if _, err := os.Stat(cwd); os.IsNotExist(err) {
				// Keep existing project grouping when the thread's folder was
				// deleted from disk so old threads are not split into subfolders.
				continue
			}
		}
		if key, name := resolve(cwd); key != cur {
			moves = append(moves, move{id, key, name})
		}
	}
	rows.Close()
	if len(moves) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, m := range moves {
		pid, err := s.projectID(tx, m.key, m.name)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE threads SET project_id=? WHERE id=?`, pid, m.id); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM projects WHERE id NOT IN (SELECT DISTINCT project_id FROM threads WHERE project_id IS NOT NULL)`); err != nil {
		return 0, err
	}
	return len(moves), tx.Commit()
}

// Compact checkpoints the WAL into the main file and rebuilds the file
// when more than a quarter of it is free pages left by re-imports.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var free, total int64
	_ = s.db.QueryRow(`PRAGMA freelist_count`).Scan(&free)
	_ = s.db.QueryRow(`PRAGMA page_count`).Scan(&total)
	if total > 0 && free*4 > total {
		if _, err := s.db.Exec(`VACUUM`); err != nil {
			return err
		}
	}
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// Stats summarises the archive.
type Stats struct {
	Projects   int            `json:"projects"`
	Threads    int            `json:"threads"`
	Messages   int            `json:"messages"`
	Indexed    int            `json:"indexed"`
	Blobs      int            `json:"images"`
	RawBytes   int64          `json:"raw_bytes"`
	ZBytes     int64          `json:"stored_bytes"`
	BySource   map[string]int `json:"by_source"`
	LastSyncMs int64          `json:"last_sync_ms"`
}

func (s *Store) Stats() (Stats, error) {
	st := Stats{BySource: map[string]int{}}
	err := s.db.QueryRow(`SELECT (SELECT count(*) FROM projects), (SELECT count(*) FROM threads),
		(SELECT count(*) FROM messages), (SELECT count(*) FROM messages WHERE indexed=1),
		(SELECT count(*) FROM images), (SELECT coalesce(sum(size),0) FROM messages),
		(SELECT coalesce(sum(length(z)),0) FROM chunks) + (SELECT coalesce(sum(length(data)),0) FROM images)`).
		Scan(&st.Projects, &st.Threads, &st.Messages, &st.Indexed, &st.Blobs, &st.RawBytes, &st.ZBytes)
	if err != nil {
		return st, err
	}
	rows, err := s.db.Query(`SELECT source, count(*) FROM threads GROUP BY source`)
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

func nowMs() int64 { return time.Now().UnixMilli() }

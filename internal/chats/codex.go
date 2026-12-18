package chats

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ncruces/go-sqlite3/driver"
)

// Codex keeps thread metadata in state_5.sqlite and items in
// thread_history_1.sqlite; older threads may live only in rollout files.

type CodexThread struct {
	Thread
	ProjectName string
}

// openRO opens a Codex database read-only. If SQLite cannot open it in
// place (no access to the -shm file, a sandbox), it reads a private copy.
func openRO(path string) (*sql.DB, error) {
	db, err := driver.Open("file:" + path + "?mode=ro&_pragma=busy_timeout(5000)")
	if err == nil {
		if err = db.Ping(); err == nil {
			var n int
			if err = db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n); err == nil {
				return db, nil
			}
		}
		db.Close()
	}
	tmp, terr := os.MkdirTemp("", "ithildin-codex-")
	if terr != nil {
		return nil, err
	}
	base := filepath.Base(path)
	for _, suf := range []string{"", "-wal", "-shm"} {
		if b, rerr := os.ReadFile(path + suf); rerr == nil {
			_ = os.WriteFile(filepath.Join(tmp, base+suf), b, 0o600)
		}
	}
	db, err = driver.Open("file:" + filepath.Join(tmp, base) + "?_pragma=busy_timeout(5000)")
	if err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	tempDirs.Store(db, tmp)
	return db, nil
}

var tempDirs sync.Map

// closeRO closes a database from openRO and removes its private copy.
func closeRO(db *sql.DB) {
	db.Close()
	if d, ok := tempDirs.LoadAndDelete(db); ok {
		os.RemoveAll(d.(string))
	}
}

// CodexHome returns ~/.codex.
func CodexHome(home string) string { return filepath.Join(home, ".codex") }

// CodexRoots returns Codex project roots from state_5.sqlite, or an empty map
// if Codex is not installed or unreadable.
func CodexRoots(dir string) map[string]string {
	state, err := openRO(filepath.Join(dir, "state_5.sqlite"))
	if err != nil {
		return map[string]string{}
	}
	defer closeRO(state)
	return codexRoots(state)
}

// codexRoots maps project root paths to Codex project names.
func codexRoots(state *sql.DB) map[string]string {
	out := map[string]string{}
	rows, err := state.Query(`SELECT r.path, p.name FROM project_roots r JOIN projects p ON p.id=r.project_id`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var path, name string
		if rows.Scan(&path, &name) == nil {
			out[path] = name
		}
	}
	return out
}

// codexImportedFromClaude returns Codex thread ids that are copies of
// Claude sessions, mapped to the Claude session id.
func codexImportedFromClaude(dir string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(filepath.Join(dir, "external_agent_session_imports.json"))
	if err != nil {
		return out
	}
	var f struct {
		Records []struct {
			SourcePath       string `json:"source_path"`
			ImportedThreadID string `json:"imported_thread_id"`
		} `json:"records"`
	}
	if json.Unmarshal(b, &f) != nil {
		return out
	}
	for _, r := range f.Records {
		out[r.ImportedThreadID] = strings.TrimSuffix(filepath.Base(r.SourcePath), ".jsonl")
	}
	return out
}

type codexMeta struct {
	ID, Title, Name, Cwd, Branch, Model, Source, Rollout string
	Created, Updated                                     int64
	Archived                                             bool
}

// CodexThreads lists threads with their change markers.
func CodexThreads(ctx context.Context, dir string) ([]codexMeta, map[string]string, error) {
	state, err := openRO(filepath.Join(dir, "state_5.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	defer closeRO(state)
	rows, err := state.QueryContext(ctx, `SELECT id, title, coalesce(name,''), cwd, coalesce(git_branch,''), coalesce(model,''), source,
		rollout_path, coalesce(created_at_ms, created_at*1000), coalesce(updated_at_ms, updated_at*1000), archived FROM threads`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []codexMeta
	for rows.Next() {
		var m codexMeta
		var arch int
		if err := rows.Scan(&m.ID, &m.Title, &m.Name, &m.Cwd, &m.Branch, &m.Model, &m.Source, &m.Rollout, &m.Created, &m.Updated, &arch); err != nil {
			return nil, nil, err
		}
		m.Archived = arch == 1
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	names := codexNames(dir)
	for i := range out {
		if strings.TrimSpace(out[i].Name) == "" {
			out[i].Name = names[out[i].ID]
		}
	}
	return out, codexRoots(state), nil
}

// codexNames reads display names from session_index.jsonl (last wins).
func codexNames(dir string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(filepath.Join(dir, "session_index.jsonl"))
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var e struct {
			ID   string `json:"id"`
			Name string `json:"thread_name"`
		}
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.ID != "" && e.Name != "" {
			out[e.ID] = e.Name
		}
	}
	return out
}

func codexTitle(m codexMeta) string {
	if strings.TrimSpace(m.Name) != "" {
		return strings.TrimSpace(m.Name)
	}
	return titleFrom(m.Title)
}

// ParseCodex loads one thread's items from thread_history, falling back to
// the rollout file.
func ParseCodex(ctx context.Context, hist *sql.DB, m codexMeta) (*Thread, error) {
	t := &Thread{Source: "codex", SourceID: m.ID, Title: codexTitle(m), Cwd: m.Cwd, Branch: m.Branch, Model: m.Model,
		Created: m.Created, Updated: m.Updated, SourcePath: m.Rollout, Subagent: strings.Contains(m.Source, "subagent")}
	if strings.Contains(m.Source, "parent_thread_id") {
		var s struct {
			Subagent struct {
				ThreadSpawn struct {
					Parent string `json:"parent_thread_id"`
				} `json:"thread_spawn"`
			} `json:"subagent"`
		}
		if json.Unmarshal([]byte(m.Source), &s) == nil {
			t.Parent = s.Subagent.ThreadSpawn.Parent
		}
	}
	n := 0
	if hist != nil {
		rows, err := hist.QueryContext(ctx, `SELECT item_type, item_json, created_at_ms FROM thread_items WHERE thread_id=? ORDER BY rollout_ordinal`, m.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var typ, js string
			var ts int64
			if err := rows.Scan(&typ, &js, &ts); err != nil {
				rows.Close()
				return nil, err
			}
			n++
			for _, msg := range codexItem(typ, js, ts, m.Model) {
				msg.Seq = len(t.Msgs) + 1
				t.Msgs = append(t.Msgs, msg)
			}
		}
		rows.Close()
	}
	if n == 0 && m.Rollout != "" {
		if err := parseRollout(m.Rollout, t); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	t.Version = CodexVersion(ctx, hist, m)
	return t, nil
}

// CodexVersion is a cheap change marker: last update and item count, or
// the rollout file's size for threads that live only in a rollout.
func CodexVersion(ctx context.Context, hist *sql.DB, m codexMeta) string {
	var n int
	if hist != nil {
		_ = hist.QueryRowContext(ctx, `SELECT count(*) FROM thread_items WHERE thread_id=?`, m.ID).Scan(&n)
	}
	if n == 0 && m.Rollout != "" {
		if st, err := os.Stat(m.Rollout); err == nil {
			return fmt.Sprintf("%d-r%d-%s", m.Updated, st.Size(), codexTitle(m))
		}
	}
	return fmt.Sprintf("%d-%d-%s", m.Updated, n, codexTitle(m))
}

func codexItem(typ, js string, ts int64, model string) []Message {
	var it map[string]any
	if json.Unmarshal([]byte(js), &it) != nil {
		return nil
	}
	str := func(k string) string { return jsonText(it[k]) }
	switch typ {
	case "userMessage":
		var parts []string
		if c, ok := it["content"].([]any); ok {
			for _, p := range c {
				if pm, ok := p.(map[string]any); ok {
					switch pm["type"] {
					case "text":
						parts = append(parts, jsonText(pm["text"]))
					case "image", "localImage":
						parts = append(parts, "[image "+jsonText(pm["path"])+jsonText(pm["url"])+"]")
					}
				}
			}
		}
		txt := strings.Join(parts, "\n")
		kind := KindText
		if isMetaText(txt) {
			kind = KindMeta
		}
		return []Message{{Role: "user", Kind: kind, Time: ts, Text: txt}}
	case "agentMessage":
		return []Message{{Role: "assistant", Kind: KindText, Time: ts, Model: model, Text: str("text")}}
	case "reasoning":
		var parts []string
		for _, k := range []string{"summary", "content"} {
			if arr, ok := it[k].([]any); ok {
				for _, p := range arr {
					parts = append(parts, jsonText(p))
				}
			}
		}
		if len(parts) == 0 {
			return nil
		}
		return []Message{{Role: "assistant", Kind: KindThinking, Time: ts, Model: model, Text: strings.Join(parts, "\n")}}
	case "commandExecution":
		out := []Message{{Role: "assistant", Kind: KindToolCall, Time: ts, Name: "shell", Text: str("command")}}
		if o := str("aggregatedOutput"); o != "" {
			out = append(out, Message{Role: "tool", Kind: KindToolOutput, Time: ts, Name: "shell", Text: o})
		}
		return out
	case "fileChange":
		var b strings.Builder
		if ch, ok := it["changes"].([]any); ok {
			for _, c := range ch {
				if cm, ok := c.(map[string]any); ok {
					b.WriteString(jsonText(cm["path"]) + "\n" + jsonText(cm["diff"]) + "\n")
				}
			}
		}
		return []Message{{Role: "assistant", Kind: KindToolCall, Time: ts, Name: "edit", Text: b.String()}}
	case "mcpToolCall":
		name := str("server") + "." + str("tool")
		out := []Message{{Role: "assistant", Kind: KindToolCall, Time: ts, Name: name, Text: jsonText(it["arguments"])}}
		if r := it["result"]; r != nil {
			out = append(out, Message{Role: "tool", Kind: KindToolOutput, Time: ts, Name: name, Text: jsonText(r)})
		}
		return out
	case "webSearch":
		return []Message{{Role: "assistant", Kind: KindToolCall, Time: ts, Name: "web_search", Text: str("query")}}
	case "imageView", "imageGeneration":
		return []Message{{Role: "tool", Kind: KindImage, Time: ts, Text: "[image " + str("path") + "]"}}
	default:
		return []Message{{Role: "system", Kind: KindMeta, Time: ts, Name: typ, Text: js}}
	}
}

// parseRollout reads a legacy rollout-*.jsonl file.
func parseRollout(path string, t *Thread) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	add := func(m Message) {
		m.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, m)
	}
	for sc.Scan() {
		var e struct {
			Timestamp string         `json:"timestamp"`
			Type      string         `json:"type"`
			Payload   map[string]any `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Type != "response_item" {
			continue
		}
		ts := parseTime(e.Timestamp)
		p := e.Payload
		switch p["type"] {
		case "message":
			var parts []string
			if c, ok := p["content"].([]any); ok {
				for _, x := range c {
					if xm, ok := x.(map[string]any); ok {
						parts = append(parts, jsonText(xm["text"]))
					}
				}
			}
			txt := strings.Join(parts, "\n")
			role := jsonText(p["role"])
			kind := KindText
			if role == "developer" || role == "system" || isMetaText(txt) {
				role, kind = "system", KindMeta
			}
			add(Message{Role: role, Kind: kind, Time: ts, Text: txt})
		case "function_call", "custom_tool_call":
			add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Name: jsonText(p["name"]), Text: jsonText(p["arguments"]) + jsonText(p["input"])})
		case "function_call_output", "custom_tool_call_output":
			add(Message{Role: "tool", Kind: KindToolOutput, Time: ts, Text: jsonText(p["output"])})
		case "reasoning":
			if s, ok := p["summary"].([]any); ok && len(s) > 0 {
				add(Message{Role: "assistant", Kind: KindThinking, Time: ts, Text: jsonText(s)})
			}
		}
	}
	return sc.Err()
}

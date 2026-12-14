package chats

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
)

// OpenCode 2.x keeps sessions in ~/.local/share/opencode/opencode.db:
// session_v2, session_message and, since 2.4, assistant content in
// session_part. The 1.x tables (session, message, part) are not read:
// session_v2 holds the migrated 1.x sessions too. A database without
// session_v2 (1.x not yet migrated) has nothing to import.

// OpenCodeDB returns the path of OpenCode's database.
func OpenCodeDB(home string) string {
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

type openCodeMeta struct {
	ID, Title, Cwd, Model, Parent string
	Created, Updated, Count       int64
}

// Version is the change marker: last update and message count.
func (m openCodeMeta) Version() string { return fmt.Sprintf("%d-%d", m.Updated, m.Count) }

// OpenCodeSessions lists sessions with their change markers.
func OpenCodeSessions(ctx context.Context, db *sql.DB) ([]openCodeMeta, error) {
	if ok, err := hasTable(ctx, db, "session_v2"); !ok || err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id, coalesce(s.title,''), s.directory,
		coalesce(json_extract(s.model,'$.id'),''), coalesce(s.parent_id,''), s.time_created, s.time_updated,
		(SELECT count(*) FROM session_message m WHERE m.session_id=s.id)
		FROM session_v2 s`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openCodeMeta
	for rows.Next() {
		var m openCodeMeta
		if err := rows.Scan(&m.ID, &m.Title, &m.Cwd, &m.Model, &m.Parent, &m.Created, &m.Updated, &m.Count); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type openCodeContent struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Name  string `json:"name"`
	State struct {
		Input   any `json:"input"`
		Content any `json:"content"`
		Error   any `json:"error"`
	} `json:"state"`
}

// ParseOpenCode loads one session's messages.
func ParseOpenCode(ctx context.Context, db *sql.DB, m openCodeMeta) (*Thread, error) {
	t := &Thread{Source: "opencode", SourceID: m.ID, Title: m.Title, Cwd: m.Cwd, Model: m.Model,
		Created: m.Created, Updated: m.Updated, Subagent: m.Parent != "", Version: m.Version()}
	if m.Parent != "" {
		t.Parent = "opencode:" + m.Parent
	}
	// Assistant messages of 2.4+ keep their content here, not in data.content.
	parts := map[string][]openCodeContent{}
	hasParts, err := hasTable(ctx, db, "session_part")
	if err != nil {
		return nil, err
	}
	if hasParts {
		prows, err := db.QueryContext(ctx, `SELECT message_id, data FROM session_part WHERE session_id=? ORDER BY message_id, ordinal`, m.ID)
		if err != nil {
			return nil, err
		}
		for prows.Next() {
			var id, data string
			if err := prows.Scan(&id, &data); err != nil {
				prows.Close()
				return nil, err
			}
			var c openCodeContent
			if json.Unmarshal([]byte(data), &c) == nil {
				parts[id] = append(parts[id], c)
			}
		}
		prows.Close()
	}

	rows, err := db.QueryContext(ctx, `SELECT id, type, data, time_created FROM session_message WHERE session_id=? ORDER BY seq`, m.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var firstUser string
	add := func(msg Message) {
		msg.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, msg)
	}
	for rows.Next() {
		var id, typ, data string
		var ts int64
		if err := rows.Scan(&id, &typ, &data, &ts); err != nil {
			return nil, err
		}
		var d struct {
			Text    string            `json:"text"`
			Content []openCodeContent `json:"content"`
			Model   struct {
				ID string `json:"id"`
			} `json:"model"`
		}
		if json.Unmarshal([]byte(data), &d) != nil {
			continue
		}
		switch typ {
		case "user":
			kind := KindText
			if isMetaText(d.Text) {
				kind = KindMeta
			} else if firstUser == "" {
				firstUser = d.Text
			}
			add(Message{Role: "user", Kind: kind, Time: ts, Text: d.Text})
		case "system", "synthetic":
			add(Message{Role: "system", Kind: KindMeta, Time: ts, Text: d.Text})
		case "assistant":
			for _, c := range append(d.Content, parts[id]...) {
				switch c.Type {
				case "text":
					add(Message{Role: "assistant", Kind: KindText, Time: ts, Model: d.Model.ID, Text: c.Text})
				case "reasoning":
					add(Message{Role: "assistant", Kind: KindThinking, Time: ts, Model: d.Model.ID, Text: c.Text})
				case "tool":
					add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Name: c.Name, Text: jsonText(c.State.Input)})
					out, _ := blockText(c.State.Content)
					if c.State.Error != nil {
						out = jsonText(c.State.Error)
					}
					add(Message{Role: "tool", Kind: KindToolOutput, Time: ts, Name: c.Name, Text: out})
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if t.Title == "" {
		t.Title = titleFrom(firstUser)
	}
	return t, nil
}

func hasTable(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	return n > 0, err
}

package chats

import (
	"bufio"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Antigravity stores conversation transcripts at
// ~/.gemini/antigravity-cli/brain/<conversation-id>/.system_generated/logs/transcript_full.jsonl
// (with a truncated sibling transcript.jsonl, and the same layout under
// ~/.gemini/antigravity/brain/... for desktop/IDE builds).
// Workspace paths, titles, and parent links live in conversation_summaries.db.

// AntigravitySessions lists Antigravity transcript files under home,
// preferring transcript_full.jsonl over the truncated transcript.jsonl.
func AntigravitySessions(home string) []string {
	var out []string
	seen := map[string]bool{}
	for _, root := range []string{"antigravity-cli", "antigravity"} {
		for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
			files, _ := filepath.Glob(filepath.Join(home, ".gemini", root, "brain", "*", ".system_generated", "logs", name))
			for _, f := range files {
				id := AntigravitySessionID(f)
				if seen[id] {
					continue
				}
				seen[id] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// AntigravitySessionID extracts the conversation ID from a transcript path.
func AntigravitySessionID(path string) string {
	return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
}

type antigravityMeta struct {
	Title    string
	Cwd      string
	ParentID string
}

// AntigravitySummaries reads conversation metadata (workspace cwd, title,
// parent conversation id) from conversation_summaries.db in read-only mode.
// Missing or unreadable databases are ignored so sync falls back gracefully.
func AntigravitySummaries(ctx context.Context, home string) map[string]antigravityMeta {
	out := map[string]antigravityMeta{}
	// Load legacy desktop root first so antigravity-cli overrides on conflict.
	for _, root := range []string{"antigravity", "antigravity-cli"} {
		p := filepath.Join(home, ".gemini", root, "conversation_summaries.db")
		if !statOK(p) {
			continue
		}
		db, err := openRO(p)
		if err != nil {
			continue
		}
		rows, err := db.QueryContext(ctx, `
			SELECT conversation_id, COALESCE(title, ''), COALESCE(workspace_uris, ''), COALESCE(parent_conversation_id, '')
			FROM conversation_summaries`)
		if err == nil {
			for rows.Next() {
				var id, title, uris, parent string
				if rows.Scan(&id, &title, &uris, &parent) != nil || id == "" {
					continue
				}
				out[id] = antigravityMeta{
					Title:    strings.TrimSpace(title),
					Cwd:      firstWorkspaceCwd(uris),
					ParentID: strings.TrimSpace(parent),
				}
			}
			rows.Close()
		}
		closeRO(db)
	}
	return out
}

func firstWorkspaceCwd(urisJSON string) string {
	if strings.TrimSpace(urisJSON) == "" {
		return ""
	}
	var uris []string
	if json.Unmarshal([]byte(urisJSON), &uris) != nil {
		return ""
	}
	for _, raw := range uris {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "/") {
			return raw
		}
		if u, err := url.Parse(raw); err == nil && u.Scheme == "file" && u.Path != "" {
			return u.Path
		}
	}
	return ""
}

func antigravityVersion(st os.FileInfo, m antigravityMeta) string {
	v := versionOf(st)
	if m.Cwd != "" || m.Title != "" || m.ParentID != "" {
		v += "|" + m.Cwd + "|" + m.Title + "|" + m.ParentID
	}
	return v
}

type antigravityEntry struct {
	Source    string `json:"source"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Model     string `json:"model"`
	Content   string `json:"content"`
	Thinking  string `json:"thinking"`
	ToolCalls []struct {
		Name string `json:"name"`
		Args any    `json:"args"`
	} `json:"tool_calls"`
}

// extractAntigravityUserText strips the <USER_REQUEST>...</USER_REQUEST> wrapper
// and trailing <ADDITIONAL_METADATA> block that Antigravity adds to user turns.
func extractAntigravityUserText(s string) string {
	const openTag, closeTag = "<USER_REQUEST>", "</USER_REQUEST>"
	if start := strings.Index(s, openTag); start >= 0 {
		rest := s[start+len(openTag):]
		if end := strings.Index(rest, closeTag); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
	}
	return strings.TrimSpace(s)
}

// ParseAntigravity reads one Antigravity transcript JSONL file.
func ParseAntigravity(path string) (*Thread, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	t := &Thread{
		Source:     "antigravity",
		SourcePath: path,
		SourceID:   AntigravitySessionID(path),
		Version:    versionOf(st),
	}
	var firstUser string
	add := func(m Message) {
		m.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, m)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		var e antigravityEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		ts := parseTime(e.CreatedAt)
		if ts > 0 {
			if t.Created == 0 || ts < t.Created {
				t.Created = ts
			}
			if ts > t.Updated {
				t.Updated = ts
			}
		}
		if e.Model != "" {
			t.Model = e.Model
		}
		switch e.Type {
		case "USER_INPUT":
			txt := extractAntigravityUserText(e.Content)
			if txt == "" {
				continue
			}
			kind := KindText
			if e.Source != "" && e.Source != "USER_EXPLICIT" {
				kind = KindMeta
			} else if isMetaText(txt) {
				kind = KindMeta
			}
			if kind == KindText && firstUser == "" {
				firstUser = txt
			}
			add(Message{Role: "user", Kind: kind, Time: ts, Text: txt})
		case "PLANNER_RESPONSE":
			if txt := strings.TrimSpace(e.Thinking); txt != "" {
				add(Message{Role: "assistant", Kind: KindThinking, Time: ts, Model: e.Model, Text: txt})
			}
			if txt := strings.TrimSpace(e.Content); txt != "" {
				add(Message{Role: "assistant", Kind: KindText, Time: ts, Model: e.Model, Text: txt})
			}
			for _, tc := range e.ToolCalls {
				if tc.Name == "" {
					continue
				}
				add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Model: e.Model, Name: tc.Name, Text: jsonText(tc.Args)})
			}
		case "GENERIC":
			if txt := strings.TrimSpace(e.Content); txt != "" {
				add(Message{Role: "tool", Kind: KindToolOutput, Time: ts, Text: txt})
			}
		case "ERROR_MESSAGE", "SYSTEM_MESSAGE":
			if txt := strings.TrimSpace(e.Content); txt != "" {
				add(Message{Role: "system", Kind: KindMeta, Time: ts, Text: txt})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	t.Title = titleFrom(firstUser)
	return t, nil
}

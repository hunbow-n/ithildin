package chats

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func parseTime(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// metaPrefixes mark user-role text that the agent injected, not the user.
var metaPrefixes = []string{"<system-reminder>", "<command-name>", "<command-message>", "<local-command-", "<command-args>",
	"Caveat: The messages below", "<user-prompt-submit-hook>", "<environment_context>", "<user_instructions>",
	"<permissions instructions>", "# AGENTS.md instructions", "<turn_aborted>", "[Request interrupted"}

func isMetaText(s string) bool {
	t := strings.TrimSpace(s)
	for _, p := range metaPrefixes {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

func jsonText(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// blockText flattens tool_result content (string or blocks).
func blockText(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, false
	case []any:
		var parts []string
		image := false
		for _, b := range x {
			m, ok := b.(map[string]any)
			if !ok {
				continue
			}
			switch m["type"] {
			case "text":
				parts = append(parts, jsonText(m["text"]))
			case "image":
				image = true
				parts = append(parts, imageData(m))
			default:
				parts = append(parts, jsonText(m))
			}
		}
		return strings.Join(parts, "\n"), image
	}
	return jsonText(v), false
}

func imageData(m map[string]any) string {
	if src, ok := m["source"].(map[string]any); ok {
		return "data:" + jsonText(src["media_type"]) + ";base64," + jsonText(src["data"])
	}
	return "[image]"
}

type claudeEntry struct {
	Type        string          `json:"type"`
	SessionID   string          `json:"sessionId"`
	Timestamp   string          `json:"timestamp"`
	Cwd         string          `json:"cwd"`
	GitBranch   string          `json:"gitBranch"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	AITitle     string          `json:"aiTitle"`
	Summary     string          `json:"summary"`
	CustomTitle string          `json:"customTitle"`
	Message     json.RawMessage `json:"message"`
}

type claudeMessage struct {
	Role    string `json:"role"`
	Model   string `json:"model"`
	Content any    `json:"content"`
}

// ParseClaude reads one Claude Code session file.
func ParseClaude(path string) (*Thread, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	t := &Thread{Source: "claude", SourcePath: path, SourceID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Version: fmt.Sprintf("%d-%d", st.Size(), st.ModTime().UnixNano())}
	var firstUser string
	add := func(m Message) {
		m.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, m)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		var e claudeEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		ts := parseTime(e.Timestamp)
		switch e.Type {
		case "ai-title":
			if e.AITitle != "" {
				t.Title = e.AITitle
			}
			continue
		case "custom-title":
			if e.CustomTitle != "" {
				t.Title = e.CustomTitle
			}
			continue
		case "summary":
			if t.Title == "" && e.Summary != "" {
				t.Title = e.Summary
			}
			continue
		case "user", "assistant":
		default:
			continue
		}
		if e.Cwd != "" {
			t.Cwd = e.Cwd
		}
		if e.GitBranch != "" {
			t.Branch = e.GitBranch
		}
		if ts > 0 {
			if t.Created == 0 || ts < t.Created {
				t.Created = ts
			}
			if ts > t.Updated {
				t.Updated = ts
			}
		}
		var msg claudeMessage
		if json.Unmarshal(e.Message, &msg) != nil {
			continue
		}
		if msg.Model != "" && msg.Model != "<synthetic>" {
			t.Model = msg.Model
		}
		role := e.Type
		side := e.IsSidechain
		switch c := msg.Content.(type) {
		case string:
			kind := KindText
			if e.IsMeta || isMetaText(c) {
				kind = KindMeta
			}
			if side {
				kind, role = KindToolOutput, "tool"
			}
			if role == "user" && kind == KindText && firstUser == "" {
				firstUser = c
			}
			add(Message{Role: role, Kind: kind, Time: ts, Model: msg.Model, Text: c})
		case []any:
			for _, bv := range c {
				b, ok := bv.(map[string]any)
				if !ok {
					continue
				}
				switch b["type"] {
				case "text":
					txt := jsonText(b["text"])
					kind := KindText
					if e.IsMeta || isMetaText(txt) {
						kind = KindMeta
					}
					r := role
					if side {
						kind, r = KindToolOutput, "tool"
					}
					if r == "user" && kind == KindText && firstUser == "" {
						firstUser = txt
					}
					add(Message{Role: r, Kind: kind, Time: ts, Model: msg.Model, Text: txt})
				case "thinking":
					add(Message{Role: "assistant", Kind: KindThinking, Time: ts, Model: msg.Model, Text: jsonText(b["thinking"])})
				case "tool_use":
					name := jsonText(b["name"])
					add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Model: msg.Model, Name: name, Text: jsonText(b["input"])})
				case "tool_result":
					txt, img := blockText(b["content"])
					kind := KindToolOutput
					if img && len(txt) > 0 && strings.HasPrefix(txt, "data:") {
						kind = KindImage
					}
					add(Message{Role: "tool", Kind: kind, Time: ts, Text: txt})
				case "image":
					add(Message{Role: role, Kind: KindImage, Time: ts, Text: imageData(b)})
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if t.Title == "" {
		t.Title = titleFrom(firstUser)
	}
	return t, nil
}

// titleFrom makes a short title from a first message.
func titleFrom(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if i := strings.Index(s, "## My request:"); i >= 0 {
		s = strings.TrimSpace(s[i+len("## My request:"):])
	}
	s = strings.ReplaceAll(s, "&#x20;", " ")
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 90 {
		s = string(r[:90]) + "…"
	}
	if s == "" {
		s = "(untitled)"
	}
	return s
}

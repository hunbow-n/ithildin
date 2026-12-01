package chats

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type qwenEntry struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
	GitBranch string `json:"gitBranch"`
	Model     string `json:"model"`
	Message   *struct {
		Role  string           `json:"role"`
		Parts []map[string]any `json:"parts"`
	} `json:"message"`
}

// ParseQwen reads one Qwen Code chat file (Gemini-style parts).
func ParseQwen(path string) (*Thread, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, _ := f.Stat()
	t := &Thread{Source: "qwen", SourcePath: path, SourceID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
		Version: fmt.Sprintf("%d-%d", st.Size(), st.ModTime().UnixNano())}
	var firstUser string
	add := func(m Message) {
		m.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, m)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		var e qwenEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Message == nil {
			continue
		}
		if e.Type != "user" && e.Type != "assistant" && e.Type != "tool_result" {
			continue
		}
		ts := parseTime(e.Timestamp)
		if e.SessionID != "" {
			t.SourceID = e.SessionID
		}
		if e.Cwd != "" {
			t.Cwd = e.Cwd
		}
		if e.GitBranch != "" {
			t.Branch = e.GitBranch
		}
		if e.Model != "" {
			t.Model = e.Model
		}
		if ts > 0 {
			if t.Created == 0 || ts < t.Created {
				t.Created = ts
			}
			if ts > t.Updated {
				t.Updated = ts
			}
		}
		role := "assistant"
		if e.Type == "user" {
			role = "user"
		}
		for _, p := range e.Message.Parts {
			switch {
			case p["functionCall"] != nil:
				fc, _ := p["functionCall"].(map[string]any)
				add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Name: jsonText(fc["name"]), Text: jsonText(fc["args"])})
			case p["functionResponse"] != nil:
				fr, _ := p["functionResponse"].(map[string]any)
				add(Message{Role: "tool", Kind: KindToolOutput, Time: ts, Name: jsonText(fr["name"]), Text: jsonText(fr["response"])})
			case p["inlineData"] != nil:
				d, _ := p["inlineData"].(map[string]any)
				add(Message{Role: role, Kind: KindImage, Time: ts, Text: "data:" + jsonText(d["mimeType"]) + ";base64," + jsonText(d["data"])})
			case p["text"] != nil:
				txt := jsonText(p["text"])
				kind := KindText
				if th, _ := p["thought"].(bool); th {
					kind = KindThinking
				} else if isMetaText(txt) {
					kind = KindMeta
				}
				if role == "user" && kind == KindText && firstUser == "" {
					firstUser = txt
				}
				add(Message{Role: role, Kind: kind, Time: ts, Model: e.Model, Text: txt})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	t.Title = titleFrom(firstUser)
	return t, nil
}

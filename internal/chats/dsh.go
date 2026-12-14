package chats

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"
)

// DeepSeek Harness keeps one append-only event log per session:
// ~/.dsh/sessions/<project>/<session>/session.v4.jsonl.zstd, a JSON line per
// event in concatenated zstd frames. The first line is the session header.

// DSHSessions lists the session logs of the current format.
//
// shortcut: reads only the v4 log; older generations (dsh migrates them on
// open) are skipped until someone still has them.
func DSHSessions(home string) []string {
	files, _ := filepath.Glob(filepath.Join(home, ".dsh", "sessions", "*", "*", "session.v4.jsonl.zstd"))
	return files
}

// DSHBundleID identifies the DeepSeek Harness app.
const DSHBundleID = "com.deepseek.dsh"

// dshApps are where the app is looked for; tests point it elsewhere.
var dshApps = func() []string {
	home, _ := os.UserHomeDir()
	return []string{"/Applications/DeepSeek Harness.app", filepath.Join(home, "Applications", "DeepSeek Harness.app")}
}

func dshAppInstalled() bool {
	for _, p := range dshApps() {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

type dshEvent struct {
	Type            string          `json:"type"`
	Time            int64           `json:"time"`
	ID              string          `json:"id"`        // header
	CreatedAt       int64           `json:"createdAt"` // header
	Cwd             string          `json:"cwd"`       // header
	DelegationDepth int             `json:"delegationDepth"`
	Data            json.RawMessage `json:"data"`
}

type dshMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"content"`
	Source struct {
		Kind  string `json:"kind"`
		Model string `json:"model"`
	} `json:"source"`
	ToolCallID string `json:"toolCallId"`
}

// ParseDSH reads one DeepSeek Harness session log. A log being written can
// end in a torn frame; the complete lines before it are kept.
func ParseDSH(path string) (*Thread, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer dec.Close()

	t := &Thread{Source: "dsh", SourcePath: path, SourceID: filepath.Base(filepath.Dir(path)), Version: versionOf(st)}
	var firstUser, title string
	header := false
	tools := map[string]string{} // tool call id -> tool name
	add := func(m Message) {
		m.Seq = len(t.Msgs) + 1
		t.Msgs = append(t.Msgs, m)
	}
	r := bufio.NewReaderSize(dec, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			// A failed read must not archive a cut thread; anything else is
			// the end, or a torn tail whose partial line is dropped.
			if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
				return nil, err
			}
			break
		}
		var e dshEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		ts := e.Time
		if e.Type == "session" {
			header = true
			if e.ID != "" {
				t.SourceID = e.ID
			}
			t.Cwd, t.Created, t.Subagent = e.Cwd, e.CreatedAt, e.DelegationDepth > 0
			ts = e.CreatedAt
		}
		if ts > t.Updated {
			t.Updated = ts
		}
		var d struct {
			Message *dshMessage `json:"message"`
			dshMessage
			Title string `json:"title"`
			Model string `json:"model"`
		}
		switch e.Type {
		case "user/message", "system/message", "developer/message", "assistant/message", "tool/result",
			"session/title", "request/context":
			if json.Unmarshal(e.Data, &d) != nil {
				continue
			}
		default:
			continue
		}
		m := &d.dshMessage // user/message has the message as data itself
		if d.Message != nil {
			m = d.Message
		}
		switch e.Type {
		case "session/title":
			title = d.Title
		case "request/context":
			if d.Model != "" {
				t.Model = d.Model
			}
		case "user/message":
			kind := KindText
			if m.Source.Kind != "user" { // time context, job and subagent reports
				kind = KindMeta
			}
			for _, c := range m.Content {
				if c.Type == "text" {
					if kind == KindText && firstUser == "" {
						firstUser = c.Text
					}
					add(Message{Role: "user", Kind: kind, Time: ts, Text: c.Text})
				}
			}
		case "system/message", "developer/message":
			for _, c := range m.Content {
				if c.Type == "text" {
					add(Message{Role: "system", Kind: KindMeta, Time: ts, Text: c.Text})
				}
			}
		case "assistant/message":
			model := m.Source.Model
			if model != "" {
				t.Model = model
			}
			for _, c := range m.Content {
				switch c.Type {
				case "text":
					add(Message{Role: "assistant", Kind: KindText, Time: ts, Model: model, Text: c.Text})
				case "reasoning":
					add(Message{Role: "assistant", Kind: KindThinking, Time: ts, Model: model, Text: c.Text})
				case "tool-call":
					tools[c.ID] = c.Name
					add(Message{Role: "assistant", Kind: KindToolCall, Time: ts, Name: c.Name, Text: c.Arguments})
				}
			}
		case "tool/result":
			for _, c := range m.Content {
				if c.Type == "text" {
					add(Message{Role: "tool", Kind: KindToolOutput, Time: ts, Name: tools[m.ToolCallID], Text: c.Text})
				}
			}
		}
	}
	if !header {
		return nil, errors.New("no session header")
	}
	t.Title = title
	if t.Title == "" {
		t.Title = titleFrom(firstUser)
	}
	return t, nil
}

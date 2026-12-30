package server

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
)

// chatLogMax bounds what one chat run keeps for the app to replay; older
// events go, and a client that asks for them gets a gap and reads the
// thread's history from the archive instead.
const chatLogMax = 16 << 20

// chatLog is the content stream of one chat run as the app gets it: every
// line Claude writes, each string masked, numbered from 1. Text that
// streams in (stream_event deltas) goes out as chat_text events of what can
// be shown so far (mask.Masker.SafeCut), so a secret still arriving never
// shows in part. docs/OFFICE.md → Native chat.
type chatLog struct {
	mask func(string) string
	cut  func(string) int

	mu     sync.Mutex
	events [][]byte
	first  int64 // number of events[0]
	size   int
	ended  bool
	done   chan struct{} // closed once the run ended
	wake   chan struct{} // closed and replaced on each change
	blocks map[string]*chatBlock
}

// chatBlock is a content block that is streaming: what Claude sent so far
// and what of it went out masked.
type chatBlock struct {
	kind  string // text | thinking
	raw   string
	shown string
}

func newChatLog(mask func(string) string, cut func(string) int) *chatLog {
	return &chatLog{mask: mask, cut: cut, first: 1, done: make(chan struct{}), wake: make(chan struct{}), blocks: map[string]*chatBlock{}}
}

// add takes one line from Claude.
func (l *chatLog) add(line []byte) {
	var m struct {
		Type   string `json:"type"`
		Parent string `json:"parent_tool_use_id"`
		Event  struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		} `json:"event"`
	}
	if json.Unmarshal(line, &m) != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if m.Type != "stream_event" {
		l.push(l.maskLine(line))
		return
	}
	key := m.Parent + "\x00" + strconv.Itoa(m.Event.Index)
	switch m.Event.Type {
	case "message_start":
		for k := range l.blocks {
			if strings.HasPrefix(k, m.Parent+"\x00") {
				delete(l.blocks, k)
			}
		}
	case "content_block_delta":
		var kind, piece string
		switch d := m.Event.Delta; d.Type {
		case "text_delta":
			kind, piece = "text", d.Text
		case "thinking_delta":
			kind, piece = "thinking", d.Thinking
		default:
			// A tool's input (it comes whole in the assistant message, and
			// re-masking a long Write on every piece would stall the reader),
			// a signature, or a delta not known to be safe in part.
			return
		}
		b := l.blocks[key]
		if b == nil {
			b = &chatBlock{kind: kind}
			l.blocks[key] = b
		}
		b.raw += piece
		l.text(m.Parent, m.Event.Index, b, l.cut(b.raw), false)
		return // the delta itself never goes out
	case "content_block_stop":
		if b := l.blocks[key]; b != nil {
			l.text(m.Parent, m.Event.Index, b, len(b.raw), true)
			delete(l.blocks, key)
		}
	}
	l.push(l.maskLine(line))
}

// text sends what of b can be shown up to cut: the new part, or the whole
// text again if masking changed what was shown.
func (l *chatLog) text(parent string, index int, b *chatBlock, cut int, done bool) {
	shown := l.mask(b.raw[:cut])
	ev := map[string]any{"type": "chat_text", "index": index, "kind": b.kind}
	if parent != "" {
		ev["parent_tool_use_id"] = parent
	}
	switch {
	case strings.HasPrefix(shown, b.shown):
		if len(shown) == len(b.shown) && !done {
			return
		}
		ev["append"] = shown[len(b.shown):]
	default:
		ev["replace"] = shown
	}
	if done {
		ev["done"] = true
	}
	b.shown = shown
	out, _ := json.Marshal(ev)
	l.push(out)
}

// end adds the run's last event, of Ithildin's own.
func (l *chatLog) end(ev map[string]any) {
	out, _ := json.Marshal(ev)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.push(l.maskLine(out))
	l.ended = true
	close(l.done)
	close(l.wake)
	l.wake = make(chan struct{})
}

func (l *chatLog) endedCh() <-chan struct{} { return l.done }

func (l *chatLog) push(ev []byte) {
	if ev == nil || l.ended {
		return
	}
	l.events = append(l.events, ev)
	l.size += len(ev)
	for l.size > chatLogMax && len(l.events) > 1 {
		l.size -= len(l.events[0])
		l.events[0] = nil
		l.events = l.events[1:]
		l.first++
	}
	close(l.wake)
	l.wake = make(chan struct{})
}

// since returns the events after number after, the number of the last one,
// whether some asked for are gone, whether the run ended, and a channel
// closed on the next change.
func (l *chatLog) since(after int64) (evs [][]byte, last int64, gap, ended bool, wake <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	last = l.first + int64(len(l.events)) - 1
	if after < l.first-1 {
		gap, after = true, l.first-1
	}
	if after < last {
		evs = append(evs, l.events[after-l.first+1:]...)
	}
	return evs, last, gap, l.ended, l.wake
}

// maskLine masks every string of a JSON line, keys too, and keeps numbers
// as they are; a line that is not JSON is dropped.
func (l *chatLog) maskLine(line []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	out, err := json.Marshal(maskJSON(v, l.mask))
	if err != nil {
		return nil
	}
	return out
}

func maskJSON(v any, mask func(string) string) any {
	switch t := v.(type) {
	case string:
		return mask(t)
	case []any:
		for i := range t {
			t[i] = maskJSON(t[i], mask)
		}
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[mask(k)] = maskJSON(x, mask)
		}
		return out
	}
	return v
}

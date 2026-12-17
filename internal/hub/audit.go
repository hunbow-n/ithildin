package hub

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// Event is one line of the audit log. It never holds argument or result
// values, only their sizes.
type Event struct {
	Time     time.Time      `json:"time"`
	Kind     string         `json:"kind"` // tool | proxy | approval | system
	Agent    string         `json:"agent,omitempty"`
	Server   string         `json:"server,omitempty"`
	Tool     string         `json:"tool,omitempty"`
	Outcome  string         `json:"outcome"` // ok | error | denied | blocked | timeout | unknown
	Error    string         `json:"error,omitempty"`
	Millis   float64        `json:"ms"`
	ArgBytes int            `json:"arg_bytes,omitempty"`
	Masked   map[string]int `json:"masked,omitempty"`
	Model    string         `json:"model,omitempty"`
	Approval string         `json:"approval,omitempty"` // request id, so a link to a decided request can say how it ended
}

// Audit appends events to a JSONL file and keeps the latest in memory.
type Audit struct {
	mu     sync.Mutex
	f      *os.File
	recent []Event
	max    int
}

func OpenAudit(path string) (*Audit, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Audit{f: f, max: 500}, nil
}

func (a *Audit) Add(e Event) {
	if a == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b, _ := json.Marshal(e)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f != nil {
		_, _ = a.f.Write(append(b, '\n'))
	}
	a.recent = append(a.recent, e)
	if len(a.recent) > a.max {
		a.recent = a.recent[len(a.recent)-a.max:]
	}
}

// Recent returns up to n latest events, newest first.
func (a *Audit) Recent(n int) []Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n <= 0 || n > len(a.recent) {
		n = len(a.recent)
	}
	out := make([]Event, n)
	for i := 0; i < n; i++ {
		out[i] = a.recent[len(a.recent)-1-i]
	}
	return out
}

func (a *Audit) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return nil
	}
	return a.f.Close()
}

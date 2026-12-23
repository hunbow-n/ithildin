package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultAuditMaxEvents = 500
	defaultAuditMaxBytes  = 10 << 20 // 10 MiB before rotating to audit.1.jsonl
	maxAuditLineBytes     = 64 << 10 // 64 KiB cap per line during tail recovery
	maxAuditScanBytes     = 4 << 20  // 4 MiB cap per file during tail recovery
	auditReadChunkBytes   = 32 << 10
	auditFileMode         = 0o600
)

var urlPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// SanitizeError strips URL credentials/query parameters, masks secrets, and
// caps length so diagnostic errors never leak keys or arguments.
func SanitizeError(s string, redact func(string) string) string {
	if s == "" {
		return ""
	}
	s = urlPattern.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	})
	if redact != nil {
		s = redact(s)
	}
	if len(s) > 512 {
		cut := 512
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// Event is one line of the audit log. It never holds argument or result
// values, only their sizes.
type Event struct {
	Time     time.Time      `json:"time"`
	Kind     string         `json:"kind"` // tool | proxy | approval | system
	Agent    string         `json:"agent,omitempty"`
	Server   string         `json:"server,omitempty"`
	Tool     string         `json:"tool,omitempty"`
	Outcome  string         `json:"outcome"` // ok | error | denied | blocked | timeout | unknown | pending | interrupted
	Error    string         `json:"error,omitempty"`
	Millis   float64        `json:"ms"`
	ArgBytes int            `json:"arg_bytes,omitempty"`
	Masked   map[string]int `json:"masked,omitempty"`
	Model    string         `json:"model,omitempty"`
	Approval string         `json:"approval,omitempty"` // request id, so a link to a decided request can say how it ended
	Actor    string         `json:"actor,omitempty"`
	Before   []string       `json:"before,omitempty"`
	After    []string       `json:"after,omitempty"`
}

// AuditStatus reports write and rotation diagnostics for the audit log.
type AuditStatus struct {
	LastError     string    `json:"last_error,omitempty"`
	LastErrorTime time.Time `json:"last_error_time,omitzero"`
	WriteErrors   int64     `json:"write_errors,omitempty"`
	RotateErrors  int64     `json:"rotate_errors,omitempty"`
}

// Audit appends events to a JSONL file, rotates it at a fixed size threshold,
// and keeps the latest events in memory.
type Audit struct {
	mu           sync.Mutex
	path         string
	prevPath     string
	f            *os.File
	size         int64
	maxBytes     int64
	recent       []Event
	max          int
	redact       func(string) string
	needsNewline bool
	lastError    string
	lastErrorAt  time.Time
	writeErrors  int64
	rotateErrors int64
}

func prevAuditPath(path string) string {
	ext := filepath.Ext(path)
	if ext == "" {
		return path + ".1"
	}
	return strings.TrimSuffix(path, ext) + ".1" + ext
}

// OpenAudit opens the audit log, restores up to the recent limit from the
// current and previous log files with bounded tail reads, and prepares it for
// appending with 0600 permissions.
func OpenAudit(path string) (*Audit, error) {
	return openAudit(path, defaultAuditMaxEvents, defaultAuditMaxBytes)
}

func openAudit(path string, maxEvents int, maxBytes int64) (*Audit, error) {
	if maxEvents <= 0 {
		maxEvents = defaultAuditMaxEvents
	}
	if maxBytes <= 0 {
		maxBytes = defaultAuditMaxBytes
	}
	prev := prevAuditPath(path)
	recent := loadRecentEvents(path, prev, maxEvents)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, auditFileMode)
	if err != nil {
		return nil, err
	}
	_ = f.Chmod(auditFileMode)

	var size int64
	var needsNewline bool
	if info, err := f.Stat(); err == nil {
		size = info.Size()
		if size > 0 {
			var last [1]byte
			if n, rerr := f.ReadAt(last[:], size-1); n == 1 && rerr == nil && last[0] != '\n' {
				needsNewline = true
			}
		}
	}

	return &Audit{
		path:         path,
		prevPath:     prev,
		f:            f,
		size:         size,
		maxBytes:     maxBytes,
		recent:       recent,
		max:          maxEvents,
		needsNewline: needsNewline,
	}, nil
}

// SetRedact configures a secret redactor applied to error strings before they
// are persisted or exposed in diagnostics.
func (a *Audit) SetRedact(fn func(string) string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.redact = fn
	a.mu.Unlock()
}

// Status returns the current write/rotation diagnostic state.
func (a *Audit) Status() AuditStatus {
	if a == nil {
		return AuditStatus{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return AuditStatus{
		LastError:     a.lastError,
		LastErrorTime: a.lastErrorAt,
		WriteErrors:   a.writeErrors,
		RotateErrors:  a.rotateErrors,
	}
}

func (a *Audit) Add(e Event) {
	if a == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if e.Error != "" {
		e.Error = SanitizeError(e.Error, a.redact)
	}
	a.appendRecentLocked(e)

	b, err := json.Marshal(e)
	if err != nil {
		a.recordErrorLocked("write", err)
		return
	}
	line := append(b, '\n')

	if a.f == nil {
		if rerr := a.reopenLocked(); rerr != nil {
			a.recordErrorLocked("write", rerr)
			return
		}
	}
	rotatedFailed := false
	if a.maxBytes > 0 && a.size > 0 && a.size+int64(len(line)) > a.maxBytes {
		rotatedFailed = !a.rotateLocked()
	}
	if a.f == nil {
		return
	}

	payload := line
	if a.needsNewline {
		payload = make([]byte, 1+len(line))
		payload[0] = '\n'
		copy(payload[1:], line)
	}
	n, err := a.f.Write(payload)
	if n > 0 {
		a.size += int64(n)
	}
	if err != nil {
		if n > 0 && payload[n-1] != '\n' {
			a.needsNewline = true
		}
		a.recordErrorLocked("write", err)
		return
	}
	a.needsNewline = false
	if !rotatedFailed {
		a.clearErrorLocked()
	}
}

func (a *Audit) appendRecentLocked(e Event) {
	// A decided/interrupted approval supersedes its earlier in-memory pending row.
	if e.Kind == "approval" && e.Approval != "" && e.Outcome != "pending" {
		for i := len(a.recent) - 1; i >= 0; i-- {
			prev := a.recent[i]
			if prev.Kind == "approval" && prev.Approval == e.Approval && prev.Outcome == "pending" {
				a.recent = append(a.recent[:i], a.recent[i+1:]...)
				break
			}
		}
	}
	a.recent = append(a.recent, e)
	if len(a.recent) > a.max {
		a.recent = a.recent[len(a.recent)-a.max:]
	}
}

func (a *Audit) rotateLocked() bool {
	if err := os.Rename(a.path, a.prevPath); err != nil {
		a.recordErrorLocked("rotate", err)
		return false
	}
	_ = os.Chmod(a.prevPath, auditFileMode)

	nf, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, auditFileMode)
	if err != nil {
		if a.f != nil {
			_ = a.f.Close()
			a.f = nil
		}
		a.size = 0
		a.needsNewline = false
		a.recordErrorLocked("rotate", err)
		return false
	}
	_ = nf.Chmod(auditFileMode)
	if a.f != nil {
		_ = a.f.Close()
	}
	a.f = nf
	a.size = 0
	a.needsNewline = false
	return true
}

func (a *Audit) reopenLocked() error {
	f, err := os.OpenFile(a.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, auditFileMode)
	if err != nil {
		return err
	}
	_ = f.Chmod(auditFileMode)
	var size int64
	var needsNewline bool
	if info, err := f.Stat(); err == nil {
		size = info.Size()
		if size > 0 {
			var last [1]byte
			if n, rerr := f.ReadAt(last[:], size-1); n == 1 && rerr == nil && last[0] != '\n' {
				needsNewline = true
			}
		}
	}
	a.f = f
	a.size = size
	a.needsNewline = needsNewline
	return nil
}

func (a *Audit) recordErrorLocked(op string, err error) {
	if op == "rotate" {
		a.rotateErrors++
	} else {
		a.writeErrors++
	}
	msg := SanitizeError(op+": "+err.Error(), a.redact)
	if a.lastError != msg {
		slog.Warn("audit log "+op+" failed", "path", a.path, "err", msg)
	}
	a.lastError = msg
	a.lastErrorAt = time.Now().UTC()
}

func (a *Audit) clearErrorLocked() {
	if a.lastError != "" {
		slog.Info("audit log recovered", "path", a.path)
		a.lastError = ""
		a.lastErrorAt = time.Time{}
	}
}

// Recent returns up to n latest events, newest first.
func (a *Audit) Recent(n int) []Event {
	if a == nil {
		return nil
	}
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
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.f == nil {
		return nil
	}
	err := a.f.Close()
	a.f = nil
	return err
}

func loadRecentEvents(curPath, prevPath string, maxEvents int) []Event {
	decided := map[string]bool{}
	cur, curInfo, err := readAuditTail(curPath, maxEvents, decided, nil)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("audit log read failed", "path", curPath, "err", err)
	}

	newestFirst := cur
	if len(newestFirst) < maxEvents && prevPath != "" {
		prev, _, perr := readAuditTail(prevPath, maxEvents-len(newestFirst), decided, curInfo)
		if perr != nil && !errors.Is(perr, os.ErrNotExist) {
			slog.Warn("audit previous log read failed", "path", prevPath, "err", perr)
		}
		newestFirst = append(newestFirst, prev...)
	}

	if len(newestFirst) == 0 {
		return nil
	}
	// Reverse newestFirst into chronological order (oldest -> newest).
	out := make([]Event, len(newestFirst))
	for i := range newestFirst {
		out[i] = newestFirst[len(newestFirst)-1-i]
	}
	return out
}

// readAuditTail returns nothing when the opened file is skip, so the check
// applies to the file actually read rather than to an earlier stat.
func readAuditTail(path string, limit int, decided map[string]bool, skip os.FileInfo) ([]Event, os.FileInfo, error) {
	if limit <= 0 {
		return nil, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if skip != nil && os.SameFile(skip, info) {
		return nil, info, nil
	}
	size := info.Size()
	if size <= 0 {
		return nil, info, nil
	}

	var (
		out       []Event
		pos       = size
		scanned   int64
		carry     []byte
		oversized bool
		buf       = make([]byte, auditReadChunkBytes)
	)

	processLine := func(line []byte) {
		if oversized {
			return
		}
		ev, ok := parseAuditLine(line)
		if !ok {
			return
		}
		if ev.Kind == "approval" && ev.Approval != "" {
			if ev.Outcome == "pending" {
				if decided[ev.Approval] {
					return
				}
				ev.Outcome = "interrupted"
				if ev.Error == "" {
					ev.Error = "interrupted by daemon restart"
				}
				decided[ev.Approval] = true
			} else {
				decided[ev.Approval] = true
			}
		}
		out = append(out, ev)
	}

	for pos > 0 && len(out) < limit && scanned < maxAuditScanBytes {
		want := int64(len(buf))
		if want > pos {
			want = pos
		}
		if rem := maxAuditScanBytes - scanned; want > rem {
			want = rem
		}
		pos -= want
		n, rerr := f.ReadAt(buf[:want], pos)
		if n <= 0 && rerr != nil {
			break
		}
		chunk := buf[:n]
		scanned += int64(n)

		end := len(chunk)
		for i := len(chunk) - 1; i >= 0; i-- {
			if chunk[i] == '\n' {
				part := chunk[i+1 : end]
				if !oversized {
					if len(part)+len(carry) > maxAuditLineBytes {
						oversized = true
						carry = nil
					} else if len(part) > 0 || len(carry) > 0 {
						line := make([]byte, len(part)+len(carry))
						copy(line, part)
						copy(line[len(part):], carry)
						processLine(line)
						if len(out) >= limit {
							return out, info, nil
						}
					}
				}
				carry = nil
				oversized = false
				end = i
			}
		}

		if end > 0 && !oversized {
			if end+len(carry) > maxAuditLineBytes {
				oversized = true
				carry = nil
			} else {
				next := make([]byte, end+len(carry))
				copy(next, chunk[:end])
				copy(next[end:], carry)
				carry = next
			}
		}

		if rerr != nil && !errors.Is(rerr, io.EOF) {
			break
		}
	}

	if pos == 0 && !oversized && len(carry) > 0 && len(out) < limit {
		processLine(carry)
	}
	return out, info, nil
}

func parseAuditLine(line []byte) (Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Event{}, false
	}
	var ev Event
	if err := json.Unmarshal(trimmed, &ev); err != nil {
		return Event{}, false
	}
	if ev.Kind == "" {
		return Event{}, false
	}
	return ev, true
}

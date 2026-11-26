// Package tunlock reads Tunlock's state. It never changes it: the only
// call is `tunlock status --porcelain`.
package tunlock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Status is the subset of `tunlock status --porcelain` Ithildin uses.
type Status struct {
	Installed bool      `json:"installed"`
	Mode      string    `json:"mode"`  // protected | off
	Phase     string    `json:"phase"` // open | blocked | ...
	EgressOK  bool      `json:"egress_ok"`
	EgressIP  string    `json:"egress_ip,omitempty"`
	Country   string    `json:"egress_country,omitempty"`
	Stale     bool      `json:"stale"`
	Error     string    `json:"error,omitempty"`
	Checked   time.Time `json:"checked"`
	ReadError string    `json:"read_error,omitempty"`
}

// Protected reports whether traffic leaves only through a verified tunnel.
func (s Status) Protected() bool {
	return s.Mode == "protected" && s.Phase == "open" && s.EgressOK && !s.Stale
}

// Reader caches status for a short time.
type Reader struct {
	Path string
	TTL  time.Duration
	// Policy: "when-protected" or "off".
	Policy string

	mu   sync.Mutex
	last Status
}

func NewReader(policy string) *Reader {
	path := "/usr/local/bin/tunlock"
	if p, err := exec.LookPath("tunlock"); err == nil {
		path = p
	}
	return &Reader{Path: path, TTL: 3 * time.Second, Policy: policy}
}

func (r *Reader) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.last.Checked.IsZero() && time.Since(r.last.Checked) < r.TTL {
		return r.last
	}
	r.last = read(r.Path)
	return r.last
}

func read(path string) Status {
	st := Status{Checked: time.Now().UTC()}
	if _, err := os.Stat(path); err != nil {
		return st
	}
	st.Installed = true
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "status", "--porcelain").Output()
	if err != nil && len(out) == 0 {
		st.ReadError = err.Error()
		return st
	}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "mode":
			st.Mode = v
		case "phase":
			st.Phase = v
		case "egress_ok":
			st.EgressOK = v == "1"
		case "egress_ip":
			st.EgressIP = v
		case "egress_country":
			st.Country = v
		case "stale":
			st.Stale = v == "1"
		case "error":
			st.Error = v
		}
	}
	return st
}

var ErrNotVerified = errors.New("tunlock: protected mode is on but the exit is not verified")

// Check implements hub.Gate. With policy "when-protected" it blocks while
// Tunlock is in protected mode but not verified, and when Tunlock is
// installed but its state cannot be read. Tunlock switched off by the
// user, or not installed, does not block.
func (r *Reader) Check() error {
	if r.Policy == "off" {
		return nil
	}
	s := r.Status()
	if !s.Installed {
		return nil
	}
	if s.ReadError != "" || s.Mode == "" {
		return fmt.Errorf("tunlock: cannot read status (%s); outbound calls are blocked until it answers", s.ReadError)
	}
	if s.Mode != "protected" || s.Protected() {
		return nil
	}
	reason := s.Phase
	if s.Error != "" {
		reason += ", " + s.Error
	}
	if s.Stale {
		reason += ", stale"
	}
	return fmt.Errorf("%w (%s); Ithildin does not send traffic until Tunlock confirms the exit", ErrNotVerified, reason)
}

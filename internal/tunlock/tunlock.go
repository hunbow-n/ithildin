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
	Installed bool   `json:"installed"`
	Mode      string `json:"mode"`  // protected | off
	Phase     string `json:"phase"` // open | blocked | ...
	EgressOK  bool   `json:"egress_ok"`
	EgressIP  string `json:"egress_ip,omitempty"`
	Country   string `json:"egress_country,omitempty"`
	Stale     bool   `json:"stale"`
	// Verdict is Tunlock's own summary (protected | blocked | direct |
	// unprotected | error | unknown); Reason is its machine-readable cause.
	Verdict string `json:"verdict,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Config is the sha256 of the configuration the guard runs; it needs a
	// Tunlock with run --hold.
	Config    string    `json:"config,omitempty"`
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
	// Policy: "wait" (hold calls until Tunlock verifies the exit),
	// "block" (refuse them at once) or "off". The legacy value
	// "when-protected" means "wait".
	Policy string
	// MaxWait bounds how long Wait holds a call; 0 means DefaultMaxWait.
	MaxWait time.Duration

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
	out, err := Command(ctx, path, "status", "--porcelain").Output()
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
		case "verdict":
			st.Verdict = v
		case "reason":
			st.Reason = v
		case "config":
			st.Config = v
		}
	}
	return st
}

// DefaultMaxWait is how long a call waits for Tunlock before failing.
const DefaultMaxWait = 3 * time.Minute

// Policy names.
const (
	PolicyWait  = "wait"
	PolicyBlock = "block"
	PolicyOff   = "off"
)

// NormPolicy maps legacy and empty values to a known policy.
func NormPolicy(p string) string {
	switch p {
	case PolicyBlock, PolicyOff:
		return p
	}
	return PolicyWait
}

// Waits reports whether calls should be held rather than refused.
func (r *Reader) Waits() bool { return NormPolicy(r.Policy) == PolicyWait }

// Limit is the longest a call is held.
func (r *Reader) Limit() time.Duration {
	if r.MaxWait > 0 {
		return r.MaxWait
	}
	return DefaultMaxWait
}

// fresh re-reads the status, ignoring the cache.
func (r *Reader) fresh() {
	r.mu.Lock()
	r.last = Status{}
	r.mu.Unlock()
}

// Wait implements hub.Gate. Under "wait" it holds the caller until Tunlock
// confirms the exit (checking about twice a second), the context ends, or
// Limit passes; then it returns Check's error. Under other policies it is
// Check.
func (r *Reader) Wait(ctx context.Context) error {
	err := r.Check()
	if err == nil || !r.Waits() {
		return err
	}
	deadline := time.NewTimer(r.Limit())
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return err
		case <-deadline.C:
			return fmt.Errorf("waited %s: %w", r.Limit().Round(time.Second), err)
		case <-tick.C:
			r.fresh()
			if err = r.Check(); err == nil {
				return nil
			}
		}
	}
}

var ErrNotVerified = errors.New("tunlock: protected mode is on but the exit is not verified")

// Check reports whether a call may go out now. Unless the policy is "off" it blocks while
// Tunlock is in protected mode but not verified, and when Tunlock is
// installed but its state cannot be read. Tunlock switched off by the
// user, or not installed, does not block.
func (r *Reader) Check() error {
	if NormPolicy(r.Policy) == PolicyOff {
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

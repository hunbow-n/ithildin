package hub

import (
	"context"
	"errors"
	"testing"
	"time"
)

// waitQueued returns the id of the only pending call.
func waitQueued(t *testing.T, a *Approvals) string {
	t.Helper()
	for range 1000 {
		if l := a.List(); len(l) == 1 {
			return l[0].ID
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("call was not queued")
	return ""
}

func TestFirstDecisionWins(t *testing.T) {
	a := NewApprovals()
	done := make(chan error, 1)
	go func() { done <- a.Request(context.Background(), &Pending{Tool: "send"}) }()
	id := waitQueued(t, a)
	if !a.Decide(id, true) {
		t.Fatal("first decision refused")
	}
	if a.Decide(id, false) {
		t.Fatal("second decision accepted")
	}
	if err := <-done; err != nil {
		t.Fatalf("allowed call: %v", err)
	}
}

// A decision that lands as the call times out or is cancelled must either be
// refused or be the call's result: never "accepted" while the call fails.
func TestDecisionAtDeadlineIsHonoured(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		for i := range 300 {
			a := NewApprovals()
			a.Timeout = time.Hour
			ctx, stop := context.WithCancel(context.Background())
			if !cancel {
				a.Timeout = time.Duration(i%5) * 100 * time.Microsecond
			}
			done := make(chan error, 1)
			queued := make(chan string, 1)
			go func() { done <- a.Request(ctx, &Pending{Tool: "send"}) }()
			go func() {
				for {
					if l := a.List(); len(l) == 1 {
						queued <- l[0].ID
						return
					}
					select {
					case <-done:
						queued <- ""
						return
					default:
					}
				}
			}()
			id := <-queued
			if id == "" {
				stop()
				continue // timed out before it was seen; nothing to decide
			}
			if cancel {
				go stop()
			}
			accepted := a.Decide(id, true)
			err := <-done
			stop()
			if accepted && err != nil {
				t.Fatalf("cancel=%v: decision accepted but the call returned %v", cancel, err)
			}
			if !accepted && !errors.Is(err, ErrTimeout) && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel=%v: decision refused but the call returned %v", cancel, err)
			}
		}
	}
}

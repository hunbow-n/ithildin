//go:build darwin

package chats

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ownStart is this test process's start in the ps lstart format Claude writes.
func ownStart(t *testing.T) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(kp.Proc.P_starttime.Sec, 0).Format("Mon Jan _2 15:04:05 2006")
}

// shift moves an lstart time, as another time zone or another process would.
func shift(t *testing.T, start string, d time.Duration) string {
	v, err := time.Parse("Mon Jan _2 15:04:05 2006", start)
	if err != nil {
		t.Fatal(err)
	}
	return v.Add(d).Format("Mon Jan _2 15:04:05 2006")
}

func TestLiveClaude(t *testing.T) {
	home := t.TempDir()
	profiles := filepath.Join(home, "profiles")
	cfg := filepath.Join(home, ".claude")
	me, start := os.Getpid(), ownStart(t)

	reg(t, cfg, me, "busy-tool", "busy", start)
	writeFile(t, filepath.Join(cfg, "projects", "-work-demo", "busy-tool.jsonl"), jsonl(
		`{"type":"user","message":{"content":"secret question"}}`,
		`{"type":"assistant","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"mcp__ithildin__gitlab__create_issue"}]}}`,
		`{"type":"mode"}`,
		`{"type":"user","message":{"content":[{"type":"tool_res`)) // still being written
	reg(t, cfg, me, "idle", "idle", start)
	reg(t, cfg, me, "asks", "waiting", start)
	reg(t, cfg, me, "reused-pid", "busy", "Mon Jan  1 00:00:00 2001")
	reg(t, cfg, me, "other-start", "busy", shift(t, start, 7*time.Minute))
	reg(t, cfg, me, "zone-shift", "idle", shift(t, start, 5*time.Hour+30*time.Minute))
	reg(t, cfg, 0, "no-pid", "busy", start)
	reg(t, cfg, 99999, "dead-pid", "busy", start) // above macOS pid_max
	reg(t, filepath.Join(profiles, "work", "config"), me, "in-profile", "busy", start)
	writeFile(t, filepath.Join(profiles, "work", "config", "projects", "-p", "in-profile.jsonl"), jsonl(
		`{"type":"assistant","message":{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"Bash"}]}}`,
		`{"type":"api-request"}`))

	l := &Live{Home: home, ClaudeProfilesDir: profiles, CodexOpen: func(context.Context) map[string]int { return nil }}
	got := map[string]Session{}
	for _, s := range l.Sessions(context.Background()) {
		got[s.ID] = s
	}
	if len(got) != 5 || got["zone-shift"].ID == "" {
		t.Fatalf("sessions %v, want busy-tool, idle, asks, in-profile, zone-shift", got)
	}
	if s := got["busy-tool"]; s.State != "working" || s.Activity != ActTool || s.Tool != "mcp__ithildin__gitlab__create_issue" || s.Project != "demo" {
		t.Errorf("busy-tool = %+v", s)
	}
	if s := got["idle"]; s.State != "paused" || s.Activity != "" {
		t.Errorf("idle = %+v", s)
	}
	if s := got["asks"]; s.State != "waiting" || s.Activity != ActUser {
		t.Errorf("asks = %+v", s)
	}
	if s := got["in-profile"]; s.Profile != "work" || s.Activity != ActModel || s.Tool != "" {
		t.Errorf("in-profile = %+v", s)
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "secret") {
		t.Errorf("message text leaked: %s", b)
	}
}

func TestProcAliveSkipsZombie(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	pid := cmd.Process.Pid
	for i := 0; i < 100; i++ { // not reaped, so it turns into a zombie once it exits
		if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil && kp.Proc.P_stat == 5 {
			if procAlive(pid, "") {
				t.Fatal("a zombie counts as alive")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the child never became a zombie")
}

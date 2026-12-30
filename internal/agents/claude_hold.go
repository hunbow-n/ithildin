package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// A protected session is anchored to Tunlock (#151, docs/OFFICE.md →
// Protected sessions). Claude runs a --bg session in a spare process of its
// own daemon, outside any `tunlock run`, and each tool command in a process
// group of its own, so holding the launcher would hold nothing. Ithildin
// keeps instead an anchor, `ithil session-hold`, under `tunlock run --hold`:
// while it lives Tunlock refuses direct mode and another configuration. When
// the user ends held sessions, Tunlock signals the anchor, which kills the
// session's process tree before the rules go.

const (
	holdReady = "held"
	// holdWait bounds the guard's check (tunlock run waits up to 30 s).
	holdWait = 40 * time.Second
	// holdGrace: an anchor that never sees its session lets the hold go.
	holdGrace = 2 * time.Minute
)

func (c *ClaudeEngine) tunlockCLI() string { return orDefault(c.Tunlock, tunlock.InstalledCLI) }
func (c *ClaudeEngine) tunlockConfig() string {
	return orDefault(c.TunlockConfig, tunlock.InstalledConfig)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// claudeHold is sessions/<id>.hold: the anchor and the configuration hash
// the session was launched under.
type claudeHold struct {
	PID int    `json:"pid"`
	Pin string `json:"pin"`
}

func (c *ClaudeEngine) holdPath(s vault.Session) string {
	return filepath.Join(c.Dir, "sessions", s.ID+".hold")
}

// hold starts the session's anchor and returns once Tunlock holds it, before
// claude runs, so no turn of the session ever runs unheld.
func (c *ClaudeEngine) hold(ctx context.Context, s vault.Session, p vault.ClaudeProfile) error {
	staged, pin, err := c.route(ctx, p)
	if err != nil {
		return err
	}
	defer os.Remove(staged) // tunlock run reads it before the anchor starts
	if err := tunlock.RequireRoute(c.tunlockCLI(), pin); err != nil {
		return err
	}
	if err := c.retire(s); err != nil {
		return err
	}
	self := c.Self
	if self == "" {
		if self, err = os.Executable(); err != nil {
			return err
		}
	}
	claude, err := c.envArgs(s.Profile, nil)
	if err != nil {
		return err
	}
	args := append([]string{"run", "--hold", "--", self, "session-hold", ClaudeSessionName(s.ID), "--", "/usr/bin/env"}, claude...)
	// Not tied to ctx: the anchor outlives the call that started the session.
	cmd := exec.Command(c.tunlockCLI(), args...)
	cmd.Env = append(tunlock.InstalledEnv(), "TUNLOCK_CONF="+staged)
	// A group of its own (as --hold needs anyway), so a failed start is
	// killed whole and does not keep the pipes open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A file, not a pipe: the anchor outlives the daemon.
	stderr, err := os.CreateTemp("", "ithil-hold-*")
	if err != nil {
		return err
	}
	defer os.Remove(stderr.Name())
	defer stderr.Close()
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ready := make(chan bool, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		ready <- strings.TrimSpace(line) == holdReady
	}()
	var ok bool
	select {
	case ok = <-ready:
	case <-time.After(holdWait):
	case <-ctx.Done():
	}
	if !ok {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		said, _ := os.ReadFile(stderr.Name())
		return fmt.Errorf("Tunlock did not hold session %s: %s", s.ID, orErr(lastLine(string(said)), errors.New("no answer")))
	}
	if _, err := c.writeSessionFile(s.ID+".hold", claudeHold{PID: cmd.Process.Pid, Pin: pin}); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return err
	}
	done := make(chan struct{})
	c.watches.Store(s.ID, done)
	go func() {
		defer close(done)
		c.watchHold(s, cmd)
	}()
	return nil
}

// retire ends the anchor of an earlier run of s and waits until its exit is
// handled, so that it cannot stop the run about to start.
func (c *ClaudeEngine) retire(s vault.Session) error {
	name := ClaudeSessionName(s.ID)
	if h, err := c.readHold(s); err == nil && anchorAlive(h.PID, name) {
		_ = syscall.Kill(h.PID, syscall.SIGTERM)
		// Its signal path: claude agents, then claude stop, 5 s each at most.
		for deadline := time.Now().Add(holdWait); anchorAlive(h.PID, name); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				return fmt.Errorf("the earlier anchor of session %s did not exit; try again", s.ID)
			}
		}
	}
	if done, ok := c.watches.Load(s.ID); ok {
		select {
		case <-done.(chan struct{}):
		case <-time.After(time.Minute): // watchHold's own bound
		}
	}
	return nil
}

// watchHold reaps the anchor. An anchor gone while Claude still runs the
// session (killed outright, so it could not end the session) leaves the
// session unheld: it is stopped.
func (c *ClaudeEngine) watchHold(s vault.Session, cmd *exec.Cmd) {
	_ = cmd.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := c.claude(ctx, s, "agents", "--json", "--all")
	if err != nil {
		return
	}
	list, _ := parseClaudeAgents(out)
	for _, e := range list {
		if e.Name == ClaudeSessionName(s.ID) && e.PID > 0 && e.ID != "" {
			_, _ = c.claude(ctx, s, "stop", e.ID)
		}
	}
}

// release ends the anchor of a session that did not start.
func (c *ClaudeEngine) release(s vault.Session) {
	if h, err := c.readHold(s); err == nil && anchorAlive(h.PID, ClaudeSessionName(s.ID)) {
		_ = syscall.Kill(h.PID, syscall.SIGTERM)
	}
	_ = os.Remove(c.holdPath(s))
}

func (c *ClaudeEngine) readHold(s vault.Session) (claudeHold, error) {
	var h claudeHold
	b, err := os.ReadFile(c.holdPath(s))
	if err == nil {
		err = json.Unmarshal(b, &h)
	}
	return h, err
}

// checkHold refuses an action of a protected session unless its anchor is
// alive and Tunlock confirms the exit under the configuration the session
// was launched with.
func (c *ClaudeEngine) checkHold(s vault.Session) error {
	h, err := c.readHold(s)
	if err != nil || !anchorAlive(h.PID, ClaudeSessionName(s.ID)) {
		return fmt.Errorf("session %s is not held by Tunlock: stop it and resume it explicitly", s.ID)
	}
	return tunlock.RequireRoute(c.tunlockCLI(), h.Pin)
}

// anchorAlive checks that pid is this session's anchor, not a process that
// took its pid since.
func anchorAlive(pid int, name string) bool {
	if pid <= 1 || syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("/bin/ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), " session-hold "+name+" ")
}

// HoldClaudeSession is the anchor, run by `tunlock run --hold`: it finds
// the session named name through `claude agents` (claude is the command
// that runs claude) and, on SIGTERM, SIGINT or SIGHUP, kills the session's
// process tree, stops the session and exits. Once the session's process is
// gone it stops the session too and exits; it also exits if it never sees
// the session within holdGrace.
func HoldClaudeSession(name string, claude []string) error {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sig)
	// The only output: the pipe it goes to closes with the daemon, and a
	// later write there would kill the anchor with SIGPIPE.
	fmt.Println(holdReady)
	run := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, claude[0], append(claude[1:], args...)...)
		cmd.WaitDelay = time.Second // a child left holding the pipe
		return cmd.Output()
	}
	session := func() ([]claudeAgent, error) {
		out, err := run("agents", "--json", "--all")
		if err != nil {
			return nil, err
		}
		list, err := parseClaudeAgents(string(out))
		var mine []claudeAgent
		for _, e := range list {
			if e.Name == name {
				mine = append(mine, e)
			}
		}
		return mine, err
	}
	// Claude's daemon restarts a killed session; only stop keeps it down.
	stop := func(list []claudeAgent) {
		done := map[string]bool{}
		for _, e := range list {
			// A print-mode chat has no --bg id; ending its process is enough.
			if e.ID != "" && !done[e.ID] {
				done[e.ID] = true
				_, _ = run("stop", e.ID)
			}
		}
	}
	// Looked up apart, so a slow claude never delays the signal.
	// Processes are known by pid and start time, so a reused pid is told
	// apart. roots are the session's own processes in the latest look, only
	// ones that run claude (Claude may list a pid already reused). tracked
	// are all their descendants seen so far, and theirs: one that outlives
	// its parent (the session's process died, or a nohup) is no longer
	// found by parent. A root itself is not kept: after a handover Claude
	// may give it to another session.
	type look struct {
		list           []claudeAgent
		roots, tracked map[int]string
	}
	looks := make(chan look)
	go func() {
		tracked := map[int]string{}
		for {
			if now, err := session(); err == nil {
				roots := map[int]string{}
				// A look without the process list says nothing: the session
				// counts as alive only while its process runs.
				if procs := processes(); len(procs) > 0 {
					for _, p := range agentPIDs(now) {
						if runsClaude(procs[p]) {
							roots[p] = procs[p].start
						}
					}
					for p, st := range tracked {
						if procs[p].start != st {
							delete(tracked, p)
						}
					}
					for _, p := range descendants(procs, append(slices.Collect(maps.Keys(roots)), slices.Collect(maps.Keys(tracked))...)) {
						if _, root := roots[p]; !root {
							tracked[p] = procs[p].start
						}
					}
					looks <- look{now, roots, maps.Clone(tracked)}
				}
			}
			time.Sleep(time.Second)
		}
	}()
	var last []claudeAgent
	var roots, tracked map[int]string
	seen, listed, misses, start := false, false, 0, time.Now()
	for {
		select {
		case <-sig:
			killTrees(append(survivors(roots), survivors(tracked)...))
			if now, err := session(); err == nil {
				procs := processes()
				var claimed []int // a process claimed since the last look
				for _, p := range agentPIDs(now) {
					if runsClaude(procs[p]) {
						claimed = append(claimed, p)
					}
				}
				killTrees(claimed)
				last = append(last, now...)
			}
			stop(last)
			return nil
		case l := <-looks:
			now := l.list
			tracked = l.tracked
			was := listed
			listed = listed || len(agentPIDs(now)) > 0
			switch {
			// By the process, not Claude's list: a process killed mid-turn
			// stays listed with its pid for a while (seen on 2.1.352).
			case len(l.roots) > 0:
				last, roots, seen, misses = now, l.roots, true, 0
			case seen && misses == 0: // maybe a handover: look once more
				roots, misses = nil, 1 // no longer this session's
			case seen: // the process is gone, maybe to be restarted unheld
				// Its tool commands may live on; a root still alive went to
				// another session.
				killTrees(survivors(tracked))
				stop(last)
				return nil
			case was && len(agentPIDs(now)) == 0: // listed, never seen running, now gone
				return nil
			case time.Since(start) > holdGrace:
				return nil
			}
		}
	}
}

type proc struct {
	ppid           int
	start, command string
}

// processes lists every process with its parent, start time and command.
func processes() map[int]proc {
	cmd := exec.Command("/bin/ps", "-axo", "pid=,ppid=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C") // lstart in five fields
	out, _ := cmd.Output()
	procs := map[int]proc{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 7 { // lstart is five fields: Sun Dec 27 03:20:22 2026
			continue
		}
		pid, err := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err == nil && err2 == nil {
			procs[pid] = proc{ppid, strings.Join(f[2:7], " "), strings.Join(f[7:], " ")}
		}
	}
	return procs
}

// runsClaude: Claude Code runs a session as `claude bg-spare ...` (2.1.352).
func runsClaude(p proc) bool {
	argv0, _, _ := strings.Cut(p.command, " ")
	return filepath.Base(argv0) == "claude"
}

// survivors are the tracked processes still running under their start time.
func survivors(tracked map[int]string) []int {
	procs := processes()
	var alive []int
	for p, st := range tracked {
		if st != "" && procs[p].start == st {
			alive = append(alive, p)
		}
	}
	return alive
}

func agentPIDs(list []claudeAgent) []int {
	var pids []int
	for _, e := range list {
		if e.PID > 0 {
			pids = append(pids, e.PID)
		}
	}
	return pids
}

// killTrees kills roots and every descendant: by parent, since Claude puts
// each tool command in a process group of its own. The tree is frozen
// first, then listed again, so a fork in between is caught too.
func killTrees(roots []int) {
	if len(roots) == 0 {
		return
	}
	var all []int
	for range 2 {
		all = descendants(processes(), roots)
		for _, p := range all {
			_ = syscall.Kill(p, syscall.SIGSTOP)
		}
	}
	for _, p := range all {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
}

func descendants(procs map[int]proc, roots []int) []int {
	kids := map[int][]int{}
	for pid, p := range procs {
		kids[p.ppid] = append(kids[p.ppid], pid)
	}
	self := os.Getpid()
	seen := map[int]bool{}
	var all []int
	queue := append([]int(nil), roots...)
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p <= 1 || p == self || seen[p] {
			continue
		}
		seen[p] = true
		all = append(all, p)
		queue = append(queue, kids[p]...)
	}
	return all
}

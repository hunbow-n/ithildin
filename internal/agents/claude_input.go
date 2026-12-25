package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/vault"
)

var (
	attachQuiet   = time.Second // attach shows the session, then its output pauses this long
	attachLimit   = 20 * time.Second
	keyPause      = time.Second // lets the screen take the paste before Enter, and Enter before detaching
	confirmWithin = 20 * time.Second
)

// Input types text into a background session through claude attach, as the
// owner would. Claude Code 2.1.352 has no other way into a running --bg
// session. It types only into an idle session, checked before attaching and
// again right before typing from the status Claude writes for itself, never
// from the screen. The text goes in as a bracketed paste, so it is not read
// as keys; on 2.1.352 a paste into a session that opened a prompt meanwhile
// is queued, not taken as the answer. The new user message in the transcript
// confirms delivery; without it the outcome is unknown.
// docs/OFFICE.md → Sessions.
func (c *ClaudeEngine) Input(ctx context.Context, s vault.Session, text string) error {
	if strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
		return errors.New("text may hold no control characters but newlines and tabs")
	}
	// Verified on 2.1.352: a typed "!cmd" runs cmd in the shell without a
	// permission prompt, "/cmd" runs a Claude Code command, and "@path"
	// attaches any file, outside the session's folders too, without asking.
	if t := strings.TrimSpace(text); strings.HasPrefix(t, "!") || strings.HasPrefix(t, "/") {
		return errors.New(`text may not start with "!" or "/": Claude Code runs it as a shell or Claude command, not a task`)
	}
	if mentionRe.MatchString(text) {
		return errors.New(`text may not have a word starting with "@": Claude Code attaches that file without asking; name the file in words`)
	}
	e, err := c.agent(ctx, s)
	if err != nil {
		return err
	}
	if e.PID == 0 {
		return fmt.Errorf("Claude Code does not run session %s", s.EngineID)
	}
	conf := filepath.Join(c.Env.Home, ".claude")
	if s.Profile != "" {
		conf = vault.ClaudeProfileDir(c.Dir, s.Profile)
	}
	idle := func() error {
		status, why, err := chats.ClaudeState(conf, e.PID)
		switch {
		case err != nil:
			return fmt.Errorf("the state of session %s is unknown, nothing was typed: %w", s.EngineID, err)
		case status == "waiting":
			return fmt.Errorf("session %s waits for an answer (%s); nothing was typed", s.EngineID, why)
		case status != "idle":
			return fmt.Errorf("session %s is %s; nothing was typed, send again when its turn is over", s.EngineID, status)
		}
		return nil
	}
	if err := idle(); err != nil {
		return err
	}
	transcript := chats.ClaudeTranscript(conf, e.SessionID)
	st, err := os.Stat(transcript)
	if transcript == "" || err != nil {
		return fmt.Errorf("session %s has no transcript to confirm the input; nothing was typed", s.EngineID)
	}
	cmd, done, err := c.command(ctx, s, "attach", s.EngineID)
	if err != nil {
		return err
	}
	defer done()
	if err := typeInto(ctx, cmd, idle, text); err != nil {
		return err
	}
	if userMessageAfter(ctx, transcript, st.Size(), text) {
		return nil
	}
	return fmt.Errorf("%w: session %s did not show the input in its transcript", vault.ErrUnknownOutcome, s.EngineID)
}

var mentionRe = regexp.MustCompile(`(^|\s)@`)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[ -/]*[@-~]|\x1b\][^\x07]*\x07|\x1b.`)

// typeInto runs cmd on a pseudo-terminal, waits until its screen settles,
// checks ready and pastes text with Enter. An error before the paste means
// nothing was typed; after it, one wrapping vault.ErrUnknownOutcome.
func typeInto(ctx context.Context, cmd *exec.Cmd, ready func() error, text string) error {
	m, err := startPTY(cmd)
	if err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer func() {
		// Ends the attach client only: the session keeps running.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		m.Close()
	}()
	output, tail := make(chan struct{}, 1), make(chan string, 1)
	go func() {
		var last []byte
		buf := make([]byte, 32<<10)
		for {
			n, err := m.Read(buf)
			last = append(last, buf[:n]...)
			last = last[max(0, len(last)-4096):]
			if err != nil {
				tail <- lastLine(ansiRe.ReplaceAllString(string(last), "\n"))
				return
			}
			select {
			case output <- struct{}{}:
			default:
			}
		}
	}()
	ended := func() error {
		select {
		case t := <-tail:
			return fmt.Errorf("claude attach ended before typing: %s", t)
		case <-time.After(time.Second):
			return errors.New("claude attach ended before typing")
		}
	}

	seen, limit := false, time.After(attachLimit)
	for settled := false; !settled; {
		var pause <-chan time.Time
		if seen {
			pause = time.After(attachQuiet)
		}
		select {
		case <-output:
			seen = true
		case <-pause:
			settled = true
		case <-exited:
			return ended()
		case <-limit:
			return errors.New("claude attach did not settle; nothing was typed")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ready(); err != nil {
		return err
	}
	unknown := func(err error) error { return fmt.Errorf("%w: %v", vault.ErrUnknownOutcome, err) }
	for _, keys := range []string{"\x1b[200~" + text + "\x1b[201~", "\r"} {
		if _, err := m.Write([]byte(keys)); err != nil {
			return unknown(err)
		}
		select {
		case <-time.After(keyPause):
		case <-exited:
			return unknown(errors.New("claude attach ended while typing"))
		case <-ctx.Done():
			return unknown(ctx.Err())
		}
	}
	return nil
}

// userMessageAfter waits for a user message with text in the transcript
// after offset from.
func userMessageAfter(ctx context.Context, path string, from int64, text string) bool {
	want := strings.TrimSpace(text)
	deadline := time.Now().Add(confirmWithin)
	for {
		if f, err := os.Open(path); err == nil {
			_, err = f.Seek(from, io.SeekStart)
			found := false
			sc := bufio.NewScanner(f)
			sc.Buffer(nil, 16<<20)
			for err == nil && sc.Scan() {
				var line struct {
					Type    string `json:"type"`
					Message struct {
						Content json.RawMessage `json:"content"`
					} `json:"message"`
				}
				if json.Unmarshal(sc.Bytes(), &line) == nil && line.Type == "user" && unwrapPaste(contentText(line.Message.Content)) == want {
					found = true
					break
				}
			}
			f.Close()
			if found {
				return true
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return false
		}
	}
}

// unwrapPaste is a user message without the tag Claude Code wraps a long
// paste in (2.1.352: <pasted_content id="X">\n…\n</pasted_content id="X">).
func unwrapPaste(msg string) string {
	msg = strings.TrimSpace(msg)
	rest, ok := strings.CutPrefix(msg, `<pasted_content id="`)
	if !ok {
		return msg
	}
	id, inner, ok := strings.Cut(rest, "\">\n")
	if !ok {
		return msg
	}
	if inner, ok = strings.CutSuffix(inner, "\n</pasted_content id=\""+id+"\">"); !ok {
		return msg
	}
	return strings.TrimSpace(inner)
}

// contentText is a message's text: a string, or its text blocks joined.
func contentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

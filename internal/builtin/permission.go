package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Prompt is an engine's permission prompt: the tool call a session asks the
// owner to allow.
type Prompt struct {
	Run   string          // the engine's id of the conversation (Claude: the hook's session_id)
	Tool  string          // the engine's tool name, e.g. Bash
	Input json.RawMessage // the tool's input as the engine will run it
}

// Permission queues a permission prompt of the session the agent's token
// belongs to and waits for the owner. It returns the input the engine must
// get back with the allow (nil: run it as asked), or an error that denies the
// call. The decision is about the input the engine holds: the queue shows a
// masked preview, and the engine runs its own copy. docs/OFFICE.md → Engine
// permission prompts.
func (s *Sessions) Permission(ctx context.Context, agent vault.Agent, p Prompt) (json.RawMessage, error) {
	rec, ok := s.find(func(r vault.Session) bool { return r.Agent == agent.ID })
	if !ok {
		return nil, errors.New("the token belongs to no session Ithildin started")
	}
	eng := s.Engines[rec.Engine]
	if eng == nil {
		return nil, fmt.Errorf("session %q runs on engine %q, which Ithildin does not run", rec.ID, rec.Engine)
	}
	ectx, cancel := context.WithTimeout(ctx, engineTimeout)
	_, err := eng.Waiting(ectx, rec, p.Run)
	cancel()
	if err != nil {
		return nil, err
	}
	actx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go watchPrompt(actx, func() { stop(errAnswered) }, eng, rec, p.Run, promptPoll)
	var route func(context.Context) error
	if rec.Protected {
		route = func(ctx context.Context) error { return eng.CheckRoute(ctx, rec) }
	}
	out, err := DecidePrompt(actx, s.Hub, agent, rec.Engine+":"+p.Run, rec.Engine, p, route)
	if err != nil && context.Cause(actx) == errAnswered {
		return nil, errAnswered
	}
	return out, err
}

// DecidePrompt queues an engine's permission prompt of a session (its key
// in chats__active) for the owner and waits. It returns the input the engine
// must get back with the allow (nil: run it as asked), or an error that
// denies the call. An AskUserQuestion comes back with the owner's answers.
// route, when set, checks a protected session's Tunlock route after an
// allow (#151); a deny needs none.
func DecidePrompt(ctx context.Context, h *hub.Hub, agent vault.Agent, session, engine string, p Prompt, route func(context.Context) error) (json.RawMessage, error) {
	var questions []hub.Question
	if p.Tool == "AskUserQuestion" {
		var err error
		if questions, err = askQuestions(p.Input); err != nil {
			return nil, err
		}
	}
	answers, err := h.ApprovePrompt(ctx, agent, session, engine, p.Tool, p.Input, questions)
	if err != nil {
		return nil, err
	}
	if route != nil {
		// An allow continues the engine's work, so it passes the route check
		// of an input (#151).
		rctx, cancel := context.WithTimeout(ctx, engineTimeout)
		defer cancel()
		if err := route(rctx); err != nil {
			return nil, fmt.Errorf("allowed in Ithildin, but the session's Tunlock route failed the check, so the call is denied: %w", err)
		}
	}
	switch {
	case questions != nil:
		return withAnswers(p.Input, answers)
	case p.Tool == "ExitPlanMode":
		return p.Input, nil // Claude Code takes this allow only with the input back
	}
	return nil, nil
}

// askQuestions reads the questions of an AskUserQuestion input. Claude keys
// the answers by question text, so each text must be its own.
func askQuestions(in json.RawMessage) ([]hub.Question, error) {
	var v struct {
		Questions []hub.Question `json:"questions"`
	}
	if err := json.Unmarshal(in, &v); err != nil {
		return nil, fmt.Errorf("Ithildin cannot read the question: %w", err)
	}
	if len(v.Questions) == 0 {
		return nil, errors.New("the question has no questions")
	}
	seen := map[string]bool{}
	for _, q := range v.Questions {
		if strings.TrimSpace(q.Question) == "" || seen[q.Question] {
			return nil, errors.New("each question needs a text of its own")
		}
		seen[q.Question] = true
	}
	return v.Questions, nil
}

// withAnswers is the engine's own input (its questions as they are, unknown
// fields included) with the owner's answers: Claude Code takes an answer
// only as an allow with this updatedInput.
func withAnswers(in json.RawMessage, answers map[string]string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(in, &m); err != nil {
		return nil, err
	}
	a, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	m["answers"] = a
	return json.Marshal(m)
}

var (
	promptPoll  = 2 * time.Second
	errAnswered = errors.New("the prompt was answered in the session, not in Ithildin")
)

// watchPrompt calls answered once the engine no longer waits on the prompt.
// An answer typed in the session (claude attach, verified on 2.1.352) leaves
// the hook's request open, and the stale call would hold the session's card
// and input until the timeout. It acts only after it saw the wait and then
// missed it twice, so a prompt the engine has not drawn yet stays queued.
// With two prompts open at once, the answered one stays until the other is.
func watchPrompt(ctx context.Context, answered func(), eng Engine, rec vault.Session, run string, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	seen, missed := false, 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		waiting, err := eng.Waiting(ctx, rec, run)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil && waiting:
			seen, missed = true, 0
		case seen:
			if missed++; missed == 2 {
				answered()
				return
			}
		}
	}
}

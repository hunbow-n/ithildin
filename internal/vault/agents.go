package vault

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TokenPrefix marks Ithildin agent tokens, so the masker and secret
// scanners recognise them.
const TokenPrefix = "ith_"

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AddAgent creates an agent and returns its token. The token is shown
// once; only its hash is stored.
func (s *Store) AddAgent(name string, scopes []string, ttl time.Duration) (Agent, string, error) {
	if !ValidName(name) {
		return Agent{}, "", fmt.Errorf("invalid agent name %q", name)
	}
	if len(scopes) == 0 {
		scopes = []string{"*"}
	}
	token := TokenPrefix + randomHex(24)
	a := Agent{ID: randomHex(6), Name: name, TokenHash: hashToken(token), Scopes: scopes, Created: time.Now().UTC()}
	if ttl > 0 {
		a.Expires = a.Created.Add(ttl)
	}
	err := s.Update(func(st *State) error {
		st.Agents = append(st.Agents, a)
		return nil
	})
	return a, token, err
}

// AddChild issues a token under the parent agent, named
// "<parent name>/<suffix>": a child cannot pass for another agent in the
// log. Its scopes must be covered by the parent's and it cannot outlive the
// parent; ttl 0 takes the parent's expiry.
func (s *Store) AddChild(parentID, suffix string, scopes []string, ttl time.Duration) (Agent, string, error) {
	if strings.Contains(suffix, "/") || !ValidName(suffix) {
		return Agent{}, "", fmt.Errorf("invalid agent name %q", suffix)
	}
	if len(scopes) == 0 {
		return Agent{}, "", errors.New("a child token needs scopes")
	}
	token := TokenPrefix + randomHex(24)
	var a Agent
	err := s.Update(func(st *State) error {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == parentID })
		now := time.Now().UTC()
		if i < 0 || st.Agents[i].expired(now) {
			return ErrBadToken
		}
		p := st.Agents[i]
		name := p.Name + "/" + suffix
		if !ValidName(name) {
			return fmt.Errorf("agent name %q is longer than 64 characters", name)
		}
		if slices.ContainsFunc(st.Agents, func(a Agent) bool { return a.Name == name }) {
			return fmt.Errorf("agent %q already exists", name)
		}
		for _, sc := range scopes {
			if !p.covers(sc) {
				return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
			}
		}
		a = Agent{ID: randomHex(6), Name: name, Parent: p.ID, TokenHash: hashToken(token), Scopes: scopes, Created: now, Expires: p.Expires}
		if ttl > 0 {
			if a.Expires = now.Add(ttl); !p.Expires.IsZero() && a.Expires.After(p.Expires) {
				return errors.New("the token would outlive its parent")
			}
		}
		st.Agents = append(st.Agents, a)
		return nil
	})
	if err != nil {
		return Agent{}, "", err
	}
	return a, token, nil
}

// RevokeAgent removes an agent by name or ID with all its descendants and
// returns their IDs. With under set, only a descendant of that agent can be
// revoked.
func (s *Store) RevokeAgent(nameOrID, under string) ([]string, error) {
	var gone []string
	err := s.Update(func(st *State) error {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == nameOrID || a.Name == nameOrID })
		if i < 0 || under != "" && !descends(st.Agents, st.Agents[i], under) {
			return fmt.Errorf("no agent %q", nameOrID)
		}
		drop := map[string]bool{st.Agents[i].ID: true}
		// A child is always appended after its parent, so one pass finds every descendant.
		for _, a := range st.Agents {
			if drop[a.Parent] {
				drop[a.ID] = true
			}
		}
		st.Agents = slices.DeleteFunc(st.Agents, func(a Agent) bool { return drop[a.ID] })
		for id := range drop {
			gone = append(gone, id)
		}
		return nil
	})
	return gone, err
}

// descends reports whether a was issued by ancestor, directly or deeper.
func descends(agents []Agent, a Agent, ancestor string) bool {
	for range agents { // bounds the walk
		if a.Parent == "" {
			return false
		}
		if a.Parent == ancestor {
			return true
		}
		i := slices.IndexFunc(agents, func(p Agent) bool { return p.ID == a.Parent })
		if i < 0 {
			return false
		}
		a = agents[i]
	}
	return false
}

// Descends reports whether the agent with this ID is ancestor itself or was
// issued by it, directly or deeper.
func (s *Store) Descends(id, ancestor string) bool {
	if id == ancestor {
		return true
	}
	ok := false
	s.View(func(st *State) {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == id })
		ok = i >= 0 && descends(st.Agents, st.Agents[i], ancestor)
	})
	return ok
}

// ActiveAgent returns the agent with this ID if it still exists and has not expired.
func (s *Store) ActiveAgent(id string) (Agent, bool) {
	var out Agent
	ok := false
	s.View(func(st *State) {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == id })
		if i >= 0 && !st.Agents[i].expired(time.Now()) {
			out, ok = st.Agents[i], true
		}
	})
	return out, ok
}

// Active reports whether the agent with this ID exists and has not expired.
func (s *Store) Active(id string) bool {
	_, ok := s.ActiveAgent(id)
	return ok
}

func (a Agent) expired(now time.Time) bool { return !a.Expires.IsZero() && now.After(a.Expires) }

var ErrBadToken = errors.New("unknown or expired agent token")

// Authenticate returns the agent that owns token.
func (s *Store) Authenticate(token string) (Agent, error) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return Agent{}, ErrBadToken
	}
	h := hashToken(token)
	var found *Agent
	s.View(func(st *State) {
		for i := range st.Agents {
			if subtle.ConstantTimeCompare([]byte(st.Agents[i].TokenHash), []byte(h)) == 1 {
				a := st.Agents[i]
				found = &a
			}
		}
	})
	if found == nil {
		return Agent{}, ErrBadToken
	}
	if found.expired(time.Now()) {
		return Agent{}, ErrBadToken
	}
	return *found, nil
}

// explicitTools are reached only by their exact scope, never by "*" or the
// server's name: they are for agent system backends. Two return tokens,
// which an agent session must not get; agent sessions need none of them.
var explicitTools = map[string]bool{"ithil:issue_agent": true, "ithil:revoke_agent": true, "ithil:agent_approvals": true}

// Allows reports whether the agent may use tool on server.
func (a Agent) Allows(server, tool string) bool {
	exact := server + ":" + tool
	for _, sc := range a.Scopes {
		if sc == exact || !explicitTools[exact] && (sc == "*" || sc == server || sc == server+":*") {
			return true
		}
	}
	return false
}

// covers reports whether scope sc grants nothing beyond the agent's scopes.
func (a Agent) covers(sc string) bool {
	server, tool, one := strings.Cut(sc, ":")
	switch {
	case sc == "" || server == "":
		return false
	case sc == "*":
		return slices.Contains(a.Scopes, "*")
	case !one || tool == "*":
		// The whole server: explicit tools stay out of it, so the parent needs only the server.
		return slices.ContainsFunc(a.Scopes, func(p string) bool { return p == "*" || p == server || p == server+":*" })
	}
	return a.Allows(server, tool)
}

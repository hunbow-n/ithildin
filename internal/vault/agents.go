package vault

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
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

// RevokeAgent removes an agent by name or ID.
func (s *Store) RevokeAgent(nameOrID string) error {
	return s.Update(func(st *State) error {
		for i, a := range st.Agents {
			if a.ID == nameOrID || a.Name == nameOrID {
				st.Agents = append(st.Agents[:i], st.Agents[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no agent %q", nameOrID)
	})
}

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
	if !found.Expires.IsZero() && time.Now().After(found.Expires) {
		return Agent{}, ErrBadToken
	}
	return *found, nil
}

// Allows reports whether the agent may use tool on server.
func (a Agent) Allows(server, tool string) bool {
	for _, sc := range a.Scopes {
		switch {
		case sc == "*", sc == server, sc == server+":*", sc == server+":"+tool:
			return true
		}
	}
	return false
}

package vault

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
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

// ErrNoAgent is returned when an agent ID or name is not found.
var ErrNoAgent = errors.New("agent not found")

// ValidateScope checks the syntax of a single allow or deny scope and
// returns its canonical form (e.g. "-server:*" becomes "-server").
func ValidateScope(sc string) (string, error) {
	if sc == "" {
		return "", errors.New("empty scope")
	}
	if strings.ContainsAny(sc, " \t\r\n") {
		return "", fmt.Errorf("invalid scope %q: contains whitespace", sc)
	}
	if strings.HasPrefix(sc, "-") {
		rest := sc[1:]
		if rest == "" {
			return "", fmt.Errorf("invalid scope %q: empty scope after '-'", sc)
		}
		if strings.HasPrefix(rest, "-") {
			return "", fmt.Errorf("invalid scope %q", sc)
		}
		if rest == "*" || rest == "*:*" {
			return "", fmt.Errorf("invalid scope %q: wildcard deny is not allowed", sc)
		}
		server, tool, hasColon := strings.Cut(rest, ":")
		if server == "" || server == "*" {
			return "", fmt.Errorf("invalid scope %q", sc)
		}
		if hasColon && tool == "" {
			return "", fmt.Errorf("invalid scope %q: empty tool name", sc)
		}
		if hasColon && tool == "*" {
			return "-" + server, nil
		}
		return sc, nil
	}
	if sc == "*" {
		return sc, nil
	}
	server, tool, hasColon := strings.Cut(sc, ":")
	if server == "" || server == "*" {
		return "", fmt.Errorf("invalid scope %q", sc)
	}
	if hasColon && tool == "" {
		return "", fmt.Errorf("invalid scope %q: empty tool name", sc)
	}
	return sc, nil
}

// NormalizeScopes validates every scope and removes duplicates while
// preserving order.
func NormalizeScopes(scopes []string) ([]string, error) {
	out := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		norm, err := ValidateScope(sc)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	return out, nil
}

// ProjectScope is the effective project restriction computed across an agent
// and every ancestor in its chain. When Restricted is false, all projects are
// allowed. When Restricted is true, only keys in Allowed are permitted; an
// empty Allowed map means deny-all (never unrestricted).
type ProjectScope struct {
	Restricted bool
	Allowed    map[string]struct{}
}

// Allows reports whether projectKey is permitted under this scope.
// Empty and "(none)" keys are never allowed when Restricted is true.
func (p ProjectScope) Allows(projectKey string) bool {
	if !p.Restricted {
		return true
	}
	if projectKey == "" || projectKey == "(none)" {
		return false
	}
	_, ok := p.Allowed[projectKey]
	return ok
}

// DenyAll reports whether the scope is restricted with no allowed projects.
func (p ProjectScope) DenyAll() bool {
	return p.Restricted && len(p.Allowed) == 0
}

// Keys returns the sorted list of allowed project keys, or nil when unrestricted
// or empty.
func (p ProjectScope) Keys() []string {
	if !p.Restricted || len(p.Allowed) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.Allowed))
	for k := range p.Allowed {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Equal reports whether two scopes grant the exact same project access.
func (p ProjectScope) Equal(other ProjectScope) bool {
	if p.Restricted != other.Restricted || len(p.Allowed) != len(other.Allowed) {
		return false
	}
	for k := range p.Allowed {
		if _, ok := other.Allowed[k]; !ok {
			return false
		}
	}
	return true
}

func intersectProjects(scope ProjectScope, projects []string) ProjectScope {
	if len(projects) == 0 {
		return scope
	}
	if !scope.Restricted {
		allowed := make(map[string]struct{}, len(projects))
		for _, proj := range projects {
			if proj == "" || proj == "(none)" {
				continue
			}
			allowed[proj] = struct{}{}
		}
		return ProjectScope{Restricted: true, Allowed: allowed}
	}
	next := make(map[string]struct{}, len(scope.Allowed))
	for _, proj := range projects {
		if _, ok := scope.Allowed[proj]; ok {
			next[proj] = struct{}{}
		}
	}
	return ProjectScope{Restricted: true, Allowed: next}
}

// NormalizeProjects validates project root paths and removes duplicates while
// preserving order. An empty list means unrestricted.
func NormalizeProjects(projects []string) ([]string, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(projects))
	for _, p := range projects {
		if strings.TrimSpace(p) == "" {
			return nil, errors.New("empty project path")
		}
		if p == "(none)" {
			return nil, errors.New(`project path "(none)" is not allowed`)
		}
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("project path %q must be absolute", p)
		}
		clean := filepath.Clean(p)
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out, nil
}

// ProjectScope returns the agent's effective project restriction.
func (a Agent) ProjectScope() ProjectScope {
	if a.projectScope.Restricted {
		return a.projectScope
	}
	if len(a.Projects) > 0 {
		return intersectProjects(ProjectScope{}, a.Projects)
	}
	return ProjectScope{}
}

// AllowsProject reports whether the agent may access data belonging to projectKey.
func (a Agent) AllowsProject(projectKey string) bool {
	return a.ProjectScope().Allows(projectKey)
}

// AddAgent creates an agent and returns its token. The token is shown
// once; only its hash is stored.
func (s *Store) AddAgent(name string, scopes []string, ttl time.Duration) (Agent, string, error) {
	return s.AddAgentWithProjects(name, scopes, nil, ttl)
}

// AddAgentWithProjects creates an agent with optional project restrictions and
// returns its token.
func (s *Store) AddAgentWithProjects(name string, scopes, projects []string, ttl time.Duration) (Agent, string, error) {
	if !ValidName(name) {
		return Agent{}, "", fmt.Errorf("invalid agent name %q", name)
	}
	if len(scopes) == 0 {
		scopes = []string{"*"}
	}
	norm, err := NormalizeScopes(scopes)
	if err != nil {
		return Agent{}, "", err
	}
	normProj, err := NormalizeProjects(projects)
	if err != nil {
		return Agent{}, "", err
	}
	token := TokenPrefix + randomHex(24)
	a := Agent{ID: randomHex(6), Name: name, TokenHash: hashToken(token), Scopes: norm, Projects: normProj, Created: time.Now().UTC()}
	if ttl > 0 {
		a.Expires = a.Created.Add(ttl)
	}
	err = s.Update(func(st *State) error {
		st.Agents = append(st.Agents, a)
		return nil
	})
	return a, token, err
}

// AddChild issues a token under the parent agent, named
// "<parent name>/<suffix>": a child cannot pass for another agent in the
// log. Its scopes must be covered by the parent's (and every ancestor's) and
// it cannot outlive the parent; ttl 0 takes the parent's expiry.
func (s *Store) AddChild(parentID, suffix string, scopes []string, ttl time.Duration) (Agent, string, error) {
	return s.AddChildWithProjects(parentID, suffix, scopes, nil, ttl)
}

// AddChildWithProjects issues a child token with optional project narrowing.
// When the parent is project-restricted and projects is empty, the child
// inherits the parent's effective allowed projects.
func (s *Store) AddChildWithProjects(parentID, suffix string, scopes, projects []string, ttl time.Duration) (Agent, string, error) {
	if strings.Contains(suffix, "/") || !ValidName(suffix) {
		return Agent{}, "", fmt.Errorf("invalid agent name %q", suffix)
	}
	if len(scopes) == 0 {
		return Agent{}, "", errors.New("a child token needs scopes")
	}
	norm, err := NormalizeScopes(scopes)
	if err != nil {
		return Agent{}, "", err
	}
	normProj, err := NormalizeProjects(projects)
	if err != nil {
		return Agent{}, "", err
	}
	token := TokenPrefix + randomHex(24)
	var a Agent
	err = s.Update(func(st *State) error {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == parentID })
		now := time.Now().UTC()
		if i < 0 {
			return ErrBadToken
		}
		p, ok := agentWithAncestors(st.Agents, i, now)
		if !ok {
			return ErrBadToken
		}
		name := p.Name + "/" + suffix
		if !ValidName(name) {
			return fmt.Errorf("agent name %q is longer than 64 characters", name)
		}
		if slices.ContainsFunc(st.Agents, func(a Agent) bool { return a.Name == name }) {
			return fmt.Errorf("agent %q already exists", name)
		}
		if err := p.coversSet(norm); err != nil {
			return err
		}
		childProj := normProj
		parentScope := p.ProjectScope()
		if parentScope.Restricted {
			if parentScope.DenyAll() {
				return errors.New("parent agent has no allowed projects")
			}
			if len(childProj) == 0 {
				childProj = parentScope.Keys()
			} else {
				for _, proj := range childProj {
					if !parentScope.Allows(proj) {
						return fmt.Errorf("project %q is not allowed by parent agent", proj)
					}
				}
			}
		}
		a = Agent{ID: randomHex(6), Name: name, Parent: p.ID, TokenHash: hashToken(token), Scopes: norm, Projects: childProj, Created: now, Expires: p.Expires}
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

// SetAgentScopes replaces an agent's scopes by ID or name. For a child token,
// the new scopes must stay covered by its parent and every ancestor.
func (s *Store) SetAgentScopes(nameOrID string, scopes []string) (old []string, updated Agent, err error) {
	if len(scopes) == 0 {
		return nil, Agent{}, errors.New("scopes must not be empty")
	}
	norm, err := NormalizeScopes(scopes)
	if err != nil {
		return nil, Agent{}, err
	}
	err = s.Update(func(st *State) error {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == nameOrID || a.Name == nameOrID })
		if i < 0 {
			return fmt.Errorf("%w: %q", ErrNoAgent, nameOrID)
		}
		if st.Agents[i].Parent != "" {
			pi := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == st.Agents[i].Parent })
			if pi < 0 {
				return errors.New("parent agent no longer exists")
			}
			p, ok := agentWithAncestors(st.Agents, pi, time.Now().UTC())
			if !ok {
				return errors.New("parent agent has expired")
			}
			if err := p.coversSet(norm); err != nil {
				return err
			}
		}
		old = append([]string(nil), st.Agents[i].Scopes...)
		st.Agents[i].Scopes = norm
		updated = st.Agents[i]
		updated.Scopes = append([]string(nil), norm...)
		return nil
	})
	return old, updated, err
}

// SetAgentProjects replaces an agent's allowed projects by ID or name.
// An empty list clears the restriction on a root agent (or on a child whose
// ancestors are all unrestricted). For a child under a restricted ancestor,
// projects cannot be cleared and must stay within the ancestor's allowed set.
func (s *Store) SetAgentProjects(nameOrID string, projects []string) (old []string, updated Agent, err error) {
	norm, err := NormalizeProjects(projects)
	if err != nil {
		return nil, Agent{}, err
	}
	err = s.Update(func(st *State) error {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == nameOrID || a.Name == nameOrID })
		if i < 0 {
			return fmt.Errorf("%w: %q", ErrNoAgent, nameOrID)
		}
		if st.Agents[i].Parent != "" {
			pi := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == st.Agents[i].Parent })
			if pi < 0 {
				return errors.New("parent agent no longer exists")
			}
			p, ok := agentWithAncestors(st.Agents, pi, time.Now().UTC())
			if !ok {
				return errors.New("parent agent has expired")
			}
			parentScope := p.ProjectScope()
			if parentScope.Restricted {
				if len(norm) == 0 {
					return errors.New("cannot remove project restriction on a child of a restricted parent")
				}
				for _, proj := range norm {
					if !parentScope.Allows(proj) {
						return fmt.Errorf("project %q is not allowed by parent agent", proj)
					}
				}
			}
		}
		old = append([]string(nil), st.Agents[i].Projects...)
		st.Agents[i].Projects = norm
		updated = st.Agents[i]
		updated.Projects = append([]string(nil), norm...)
		return nil
	})
	return old, updated, err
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

// agentWithAncestors returns a copy of agents[idx] with its ancestor scope
// chain and effective project scope populated. It returns false if the agent
// or any ancestor is missing or expired, or if a parent cycle exists.
func agentWithAncestors(agents []Agent, idx int, now time.Time) (Agent, bool) {
	cur := agents[idx]
	if cur.expired(now) {
		return Agent{}, false
	}
	cur.Scopes = append([]string(nil), cur.Scopes...)
	cur.Projects = append([]string(nil), cur.Projects...)
	ps := intersectProjects(ProjectScope{}, cur.Projects)
	if cur.Parent == "" {
		cur.projectScope = ps
		return cur, true
	}
	visited := map[string]bool{cur.ID: true}
	parentID := cur.Parent
	for parentID != "" {
		if visited[parentID] {
			return Agent{}, false
		}
		visited[parentID] = true
		pi := slices.IndexFunc(agents, func(p Agent) bool { return p.ID == parentID })
		if pi < 0 || agents[pi].expired(now) {
			return Agent{}, false
		}
		cur.ancestors = append(cur.ancestors, append([]string(nil), agents[pi].Scopes...))
		ps = intersectProjects(ps, agents[pi].Projects)
		parentID = agents[pi].Parent
	}
	cur.projectScope = ps
	return cur, true
}

// ActiveAgent returns the agent with this ID if it (and every ancestor) still
// exists and has not expired.
func (s *Store) ActiveAgent(id string) (Agent, bool) {
	var out Agent
	ok := false
	now := time.Now()
	s.View(func(st *State) {
		i := slices.IndexFunc(st.Agents, func(a Agent) bool { return a.ID == id })
		if i >= 0 {
			out, ok = agentWithAncestors(st.Agents, i, now)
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

// Authenticate returns the agent that owns token, with its ancestor chain
// loaded for effective-scope checks.
func (s *Store) Authenticate(token string) (Agent, error) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return Agent{}, ErrBadToken
	}
	h := hashToken(token)
	var out Agent
	ok := false
	now := time.Now()
	s.View(func(st *State) {
		foundIdx := -1
		for i := range st.Agents {
			if subtle.ConstantTimeCompare([]byte(st.Agents[i].TokenHash), []byte(h)) == 1 {
				foundIdx = i
			}
		}
		if foundIdx >= 0 {
			out, ok = agentWithAncestors(st.Agents, foundIdx, now)
		}
	})
	if !ok {
		return Agent{}, ErrBadToken
	}
	return out, nil
}

// explicitTools are reached only by their exact scope, never by "*" or the
// server's name: they are for agent system backends. Two return tokens,
// which an agent session must not get; agent sessions need none of them.
var explicitTools = map[string]bool{"ithil:issue_agent": true, "ithil:revoke_agent": true, "ithil:agent_approvals": true}

func scopesDeny(scopes []string, server, tool string) bool {
	srv := "-" + server
	srvWild := "-" + server + ":*"
	exact := "-" + server + ":" + tool
	for _, sc := range scopes {
		if sc == srv || sc == srvWild || sc == exact {
			return true
		}
	}
	return false
}

func scopesDenyServer(scopes []string, server string) bool {
	srv := "-" + server
	srvWild := "-" + server + ":*"
	for _, sc := range scopes {
		if sc == srv || sc == srvWild {
			return true
		}
	}
	return false
}

func scopesAllow(scopes []string, server, tool string) bool {
	if scopesDeny(scopes, server, tool) {
		return false
	}
	exact := server + ":" + tool
	for _, sc := range scopes {
		if strings.HasPrefix(sc, "-") {
			continue
		}
		if sc == exact || !explicitTools[exact] && (sc == "*" || sc == server || sc == server+":*") {
			return true
		}
	}
	return false
}

func scopesUseServer(scopes []string, server string) bool {
	if scopesDenyServer(scopes, server) {
		return false
	}
	prefix := server + ":"
	for _, sc := range scopes {
		if strings.HasPrefix(sc, "-") {
			continue
		}
		if sc == "*" || sc == server || sc == server+":*" {
			return true
		}
		if tool, ok := strings.CutPrefix(sc, prefix); ok && !scopesDeny(scopes, server, tool) {
			return true
		}
	}
	return false
}

// Allows reports whether the agent (and every ancestor in its chain) may use
// tool on server. Denies ("-server", "-server:tool") are checked before allows
// and override any allow, including "*" and exact tool scopes.
func (a Agent) Allows(server, tool string) bool {
	if !scopesAllow(a.Scopes, server, tool) {
		return false
	}
	for _, anc := range a.ancestors {
		if !scopesAllow(anc, server, tool) {
			return false
		}
	}
	return true
}

// UsesServer reports whether the agent's effective scopes can reach at least
// one tool on server (ignoring server-level denies and ancestor denies).
func (a Agent) UsesServer(server string) bool {
	if !scopesUseServer(a.Scopes, server) {
		return false
	}
	for _, anc := range a.ancestors {
		if !scopesUseServer(anc, server) {
			return false
		}
	}
	return true
}

// coversSet reports whether childScopes grants nothing beyond the agent's
// effective scopes (including all ancestors).
func (a Agent) coversSet(childScopes []string) error {
	if err := scopesCoverSet(a.Scopes, childScopes); err != nil {
		return err
	}
	for _, anc := range a.ancestors {
		if err := scopesCoverSet(anc, childScopes); err != nil {
			return err
		}
	}
	return nil
}

func scopesCoverSet(parentScopes, childScopes []string) error {
	for _, sc := range childScopes {
		if strings.HasPrefix(sc, "-") {
			continue
		}
		server, tool, one := strings.Cut(sc, ":")
		switch {
		case sc == "" || server == "":
			return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
		case sc == "*":
			if !slices.Contains(parentScopes, "*") {
				return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
			}
			for _, p := range parentScopes {
				rest, isDeny := strings.CutPrefix(p, "-")
				if !isDeny {
					continue
				}
				dSrv, dTool, dOne := strings.Cut(rest, ":")
				if !dOne || dTool == "*" {
					if !scopesDenyServer(childScopes, dSrv) {
						return fmt.Errorf("scope %q is wider than the parent's scopes (parent denies %q)", sc, dSrv)
					}
				} else if !scopesDeny(childScopes, dSrv, dTool) {
					return fmt.Errorf("scope %q is wider than the parent's scopes (parent denies %q)", sc, rest)
				}
			}
		case !one || tool == "*":
			if scopesDenyServer(parentScopes, server) {
				return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
			}
			if !slices.ContainsFunc(parentScopes, func(p string) bool { return p == "*" || p == server || p == server+":*" }) {
				return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
			}
			prefix := "-" + server + ":"
			for _, p := range parentScopes {
				if dTool, ok := strings.CutPrefix(p, prefix); ok && dTool != "*" {
					if !scopesDeny(childScopes, server, dTool) {
						return fmt.Errorf("scope %q is wider than the parent's scopes (parent denies %s:%s)", sc, server, dTool)
					}
				}
			}
		default:
			if !scopesAllow(parentScopes, server, tool) {
				return fmt.Errorf("scope %q is wider than the parent's scopes", sc)
			}
		}
	}
	return nil
}

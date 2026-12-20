// Package builtin holds tool providers that run inside Ithildin.
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func obj(props map[string]*jsonschema.Schema, required ...string) *jsonschema.Schema {
	if props == nil {
		props = map[string]*jsonschema.Schema{}
	}
	return &jsonschema.Schema{Type: "object", Properties: props, Required: required}
}

func str(desc string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Description: desc}
}

func text(v any) *mcp.CallToolResult {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	default:
		b, _ := json.MarshalIndent(x, "", "  ")
		s = string(b)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func readOnly() *mcp.ToolAnnotations { return &mcp.ToolAnnotations{ReadOnlyHint: true} }

// Ithil exposes Ithildin itself: status and configuration drafts.
type Ithil struct {
	Hub    *hub.Hub
	Status func(vault.Agent) any // extra status (tunlock, masking), set by the daemon
	// Instructions returns the shared rules and every agent's global
	// instructions; ProposeInstructions saves a draft of new shared rules.
	Instructions        func(sections []string) any
	ProposeInstructions func(agent, text, note string) error
	// Remember adds one rule to the shared rules and hands them to the
	// agents; the user approves each call.
	Remember func(rule string) (added bool, err error)
	// AgentApprovals lists the calls of the agent and its descendants that
	// wait for approval, masked.
	AgentApprovals func(agent vault.Agent) any
	// Integrations lists agent engines without tokens or config paths.
	Integrations func() any
	// ResolveProjects canonicalizes project paths before issuing child tokens.
	ResolveProjects func([]string) ([]string, error)
}

func (s *Ithil) Name() string { return "ithil" }

// NeedsApproval: remember changes every agent's instructions at once.
func (s *Ithil) NeedsApproval(tool string) bool { return tool == "remember" }

func (s *Ithil) Tools() []*mcp.Tool {
	return []*mcp.Tool{
		{Name: "status", Description: "Ithildin state: connected MCP servers, their tools, effective approval modes (none, writes, all) and explicit write_tools/read_tools overrides, Tunlock exit check, masking. Read-only.",
			InputSchema: obj(nil), Annotations: readOnly()},
		{Name: "integrations", Annotations: readOnly(),
			Description: "Agent engines Ithildin knows (Claude Code, Codex, Qwen Code, OpenCode, …): name, title, installed, " +
				"enabled (the user's switch in Ithildin), mcp (connected to Ithildin), masking (model traffic is masked now), " +
				"can_mask. Only the user turns them on or off, in Ithildin. Read-only.",
			InputSchema: obj(nil)},
		{Name: "list_secrets", Description: "Names of secrets stored in Ithildin (never values). Use them as ref:<name> in propose_server. Read-only.",
			InputSchema: obj(nil), Annotations: readOnly()},
		{Name: "propose_server", Description: "Propose a new MCP server. It is saved as a draft and does nothing until the user confirms it in the Ithildin app. " +
			"For secrets use ref:<secret name> values in env or headers; ask the user to add missing secrets in the app, never ask for the secret itself.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"name":    str("Short name, letters, digits, '-', '_'"),
				"kind":    {Type: "string", Enum: []any{"stdio", "http"}},
				"command": str("stdio: executable, absolute path preferred"),
				"args":    {Type: "array", Items: &jsonschema.Schema{Type: "string"}},
				"env":     {Type: "object", AdditionalProperties: &jsonschema.Schema{Type: "string"}, Description: "Environment; use ref:<secret> for secrets"},
				"url":     str("http: endpoint URL"),
				"headers": {Type: "object", AdditionalProperties: &jsonschema.Schema{Type: "string"}, Description: "HTTP headers; use ref:<secret> for secrets"},
				"note":    str("Why this server is useful"),
			}, "name", "kind")},
		{Name: "get_instructions", Annotations: readOnly(),
			Description: "The user's shared rules kept in Ithildin, and an outline of every agent's own global instructions and rules " +
				"(Claude Code per account, Codex, Qwen Code): sections with id, title, size and where they come from. " +
				"Pass sections=[ids] to read only the sections you need. Use it to follow the shared rules, " +
				"to look up how another agent is told to do something, or to compare before proposing one shared set. Read-only.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"sections": {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "Section ids from the outline; omit for the outline"},
			})},
		{Name: "remember",
			Description: "Save one rule to the user's shared rules (global memory). Ithildin writes them into the global instructions " +
				"of every agent the user turned on: each Claude account, Codex, Qwen Code; so the rule holds after switching accounts or agents. " +
				"Use it when the user asks to remember a preference or rule for future work (how to commit, code style, how to answer), " +
				"in any wording: \"remember\", \"запомни\", \"always\", \"never\". Pass one short self-contained rule in the user's language. " +
				"The user approves the call in the Ithildin app; agents get the rule in new sessions, so also follow it yourself now.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"rule": str("One self-contained rule, e.g. \"Do not add AI co-author lines to commits or pull requests.\""),
			}, "rule")},
		{Name: "issue_agent",
			Description: "Issue an Ithildin token for an agent you run, named <your name>/<name>, with scopes no wider than yours " +
				"and an expiry no later than yours. The result holds the token: pass it to the agent's process environment, " +
				"never print it, write it to a log or show it to a model. Revoking your token revokes the tokens you issued.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"name":         str("Suffix of the agent's name: letters, digits, '-', '_', '.'"),
				"scopes":       {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: `"*", "server" or "server:tool", each covered by your scopes`},
				"projects":     {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "Optional absolute project paths to restrict chat archive and live session access; inherits your projects when omitted and may only narrow them"},
				"chat_sources": {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: `Optional chat source rules ("claude", "-codex", ...) to restrict chat archive and live session access; inherits your rules when omitted and may only narrow them`},
				"ttl_hours":    {Type: "number", Description: "Lifetime in hours; omit to end with your token"},
			}, "name", "scopes")},
		{Name: "revoke_agent",
			Description: "Revoke a token you issued, directly or deeper, with every token it issued. Their calls waiting for approval are denied.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"agent": str("The agent's id or full name"),
			}, "agent")},
		{Name: "agent_approvals", Annotations: readOnly(),
			Description: "Calls made with your token or the tokens you issued that wait for the user's approval in Ithildin: " +
				"token name, server, tool, masked arguments, when the call arrived and when it is denied as a timeout, " +
				"and open_url to show it in Ithildin. Read-only: only the user decides, in Ithildin.",
			InputSchema: obj(nil)},
		{Name: "propose_instructions",
			Description: "Propose new shared rules for all the user's agents: the full text that replaces the current set (Markdown). " +
				"It is saved as a draft and changes nothing until the user applies it in the Ithildin app (Agents, Shared instructions), " +
				"where they see the difference. Read the current set with get_instructions first and keep what the user did not ask to change.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"text": str("The whole new set of shared rules"),
				"note": str("What changed and why, in a sentence or two, for the user"),
			}, "text")},
	}
}

type proposal struct {
	Name    string            `json:"name"`
	Kind    string            `json:"kind"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Note    string            `json:"note"`
}

func (s *Ithil) Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	switch tool {
	case "status":
		out := map[string]any{"servers": s.Hub.Status()}
		if s.Status != nil {
			out["box"] = s.Status(agent)
		}
		return text(out), nil
	case "integrations":
		if s.Integrations == nil {
			return nil, fmt.Errorf("integrations are not available")
		}
		return text(s.Integrations()), nil
	case "list_secrets":
		return text(s.Hub.Store.SecretNames()), nil
	case "get_instructions":
		if s.Instructions == nil {
			return nil, fmt.Errorf("shared instructions are not available")
		}
		var in struct{ Sections []string }
		if len(args) > 0 {
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, err
			}
		}
		return text(s.Instructions(in.Sections)), nil
	case "remember":
		var in struct{ Rule string }
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		if s.Remember == nil {
			return nil, fmt.Errorf("shared instructions are not available")
		}
		added, err := s.Remember(in.Rule)
		if err != nil {
			return nil, err
		}
		if !added {
			return text("This rule is already in the shared rules."), nil
		}
		return text("Saved to the shared rules. Every agent turned on in Ithildin (Agents, Shared instructions) gets it in new sessions."), nil
	case "agent_approvals":
		if s.AgentApprovals == nil {
			return nil, fmt.Errorf("approvals are not available")
		}
		return text(s.AgentApprovals(agent)), nil
	case "issue_agent":
		var in struct {
			Name        string   `json:"name"`
			Scopes      []string `json:"scopes"`
			Projects    []string `json:"projects"`
			ChatSources []string `json:"chat_sources"`
			TTLHours    float64  `json:"ttl_hours"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		if in.TTLHours < 0 {
			return nil, fmt.Errorf("ttl_hours must not be negative")
		}
		projects := in.Projects
		if len(projects) > 0 && s.ResolveProjects != nil {
			var err error
			projects, err = s.ResolveProjects(projects)
			if err != nil {
				return nil, err
			}
		}
		a, tok, err := s.Hub.Store.AddChildWithRestrictions(agent.ID, in.Name, in.Scopes, projects, in.ChatSources, time.Duration(in.TTLHours*float64(time.Hour)))
		if err != nil {
			return nil, err
		}
		out := map[string]any{"id": a.ID, "name": a.Name, "scopes": a.Scopes, "token": tok}
		if len(a.Projects) > 0 {
			out["projects"] = a.Projects
		}
		if len(a.ChatSources) > 0 {
			out["chat_sources"] = a.ChatSources
		}
		if !a.Expires.IsZero() {
			out["expires"] = a.Expires
		}
		return text(out), nil
	case "revoke_agent":
		var in struct {
			Agent string `json:"agent"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		if err := s.Hub.RevokeAgent(in.Agent, agent.ID); err != nil {
			return nil, err
		}
		return text("Revoked with the tokens it issued."), nil
	case "propose_instructions":
		var in struct{ Text, Note string }
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		if s.ProposeInstructions == nil {
			return nil, fmt.Errorf("shared instructions are not available")
		}
		if err := s.ProposeInstructions(agent.Name, in.Text, in.Note); err != nil {
			return nil, err
		}
		return text("Draft saved. Nothing changes until the user applies it in the Ithildin app (Agents, Shared instructions). " +
			"Tell the user to review it there; agents pick the rules up in new sessions."), nil
	case "propose_server":
		var p proposal
		if err := json.Unmarshal(args, &p); err != nil {
			return nil, err
		}
		if !vault.ValidName(p.Name) || strings.Contains(p.Name, "__") {
			return nil, fmt.Errorf("invalid server name %q", p.Name)
		}
		if p.Kind == "stdio" && p.Command == "" || p.Kind == "http" && p.URL == "" {
			return nil, fmt.Errorf("stdio needs command, http needs url")
		}
		srv := vault.Server{Name: p.Name, Kind: p.Kind, Command: p.Command, Args: p.Args, Env: p.Env, URL: p.URL,
			Headers: p.Headers, Draft: true, Note: strings.TrimSpace("Proposed by " + agent.Name + ". " + p.Note)}
		err := s.Hub.Store.Update(func(st *vault.State) error {
			for _, x := range st.Servers {
				if x.Name == p.Name {
					return fmt.Errorf("server %q already exists", p.Name)
				}
			}
			st.Servers = append(st.Servers, srv)
			return nil
		})
		if err != nil {
			return nil, err
		}
		go s.Hub.Sync(context.WithoutCancel(ctx))
		var missing []string
		for _, v := range mergeMaps(p.Env, p.Headers) {
			if name, ok := strings.CutPrefix(v, "ref:"); ok {
				if _, err := s.Hub.Store.Resolve(v); err != nil {
					missing = append(missing, name)
				}
			}
		}
		msg := fmt.Sprintf("Draft %q saved. The user must confirm it in the Ithildin app before it starts.", p.Name)
		if len(missing) > 0 {
			msg += " Missing secrets the user should add in the app: " + strings.Join(missing, ", ") + "."
		}
		return text(msg), nil
	}
	return nil, fmt.Errorf("unknown tool %q", tool)
}

func mergeMaps(a, b map[string]string) []string {
	var out []string
	for _, v := range a {
		out = append(out, v)
	}
	for _, v := range b {
		out = append(out, v)
	}
	return out
}

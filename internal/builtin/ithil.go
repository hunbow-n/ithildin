// Package builtin holds tool providers that run inside Ithildin.
package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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
	Status func() any // extra status (tunlock, masking), set by the daemon
}

func (s *Ithil) Name() string { return "ithil" }

func (s *Ithil) Tools() []*mcp.Tool {
	return []*mcp.Tool{
		{Name: "status", Description: "Ithildin state: connected MCP servers and their tools, Tunlock exit check, masking. Read-only.",
			InputSchema: obj(nil), Annotations: readOnly()},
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
			out["box"] = s.Status()
		}
		return text(out), nil
	case "list_secrets":
		return text(s.Hub.Store.SecretNames()), nil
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

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Chats exposes the chat archive: search across every agent's history,
// read a thread, list projects, and get the command that resumes a thread.
type Chats struct {
	Store  *chats.Store
	Sync   *chats.Syncer
	Redact chats.Redactor // removes secrets from returned text
	Active func(ctx context.Context, agent vault.Agent) []chats.Session
}

func (c *Chats) Name() string { return "chats" }

// findThread looks a thread up. A running session the archive has not
// imported yet gets its own error, so a client can tell it from a wrong key;
// only a token that may list running sessions learns that one runs.
func (c *Chats) findThread(ctx context.Context, st chats.ScopedStore, agent vault.Agent, ref string) (chats.Thread, error) {
	t, err := st.FindThread(ctx, ref)
	if err == nil || c.Active == nil || !agent.Allows("chats", "active") {
		return t, err
	}
	for _, s := range c.Active(ctx, agent) {
		if s.Thread == 0 && (s.Key == ref || s.ID == ref) {
			return t, fmt.Errorf("thread %q is not archived yet: the session is running, and its thread appears after the next sync, usually within seconds", ref)
		}
	}
	return t, err
}

func (c *Chats) Tools() []*mcp.Tool {
	return []*mcp.Tool{
		{Name: "search", Annotations: readOnly(),
			Description: "Search the user's past conversations with every AI agent (Claude Code, Codex, Qwen, OpenCode, DeepSeek Harness, Antigravity), across all projects. " +
				"Use it proactively at the start of a task the user may have done before (\"make the monthly report\"), to find how it was done, " +
				"and whenever the user refers to an earlier discussion. " +
				"Matching ignores word endings (Russian and English). For best recall pass the user's words as query and add 2-5 variants: " +
				"synonyms, the other language, other spellings (e.g. query \"заклёпки на сапоги\", variants [\"клёпки ботинки\", \"rivets boots\", \"люверсы обувь\"]). " +
				"Returns threads with the matching passage; then use get_thread to read around it.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"query":             str("What the user remembers, in their words"),
				"variants":          {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "Alternative phrasings; any may match"},
				"project":           str("Only projects whose name contains this"),
				"source":            {Type: "string", Enum: []any{"claude", "codex", "qwen", "opencode", "dsh", "antigravity"}, Description: "Only this agent"},
				"since":             str("Only after this date, YYYY-MM-DD"),
				"until":             str("Only before this date, YYYY-MM-DD"),
				"limit":             {Type: "integer", Description: "1-30, default 10"},
				"include_subagents": {Type: "boolean"},
			}, "query")},
		{Name: "get_thread", Annotations: readOnly(),
			Description: "Read a conversation from the archive. Use around (a seq from search) to read the part that matched. " +
				"Tool calls and outputs are left out unless include_tools is true.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"thread":        str("Thread id from search or list_threads, or a session key (source:id) from active"),
				"around":        {Type: "integer", Description: "Message seq to center on"},
				"from":          {Type: "integer", Description: "First message seq"},
				"to":            {Type: "integer", Description: "Last message seq"},
				"include_tools": {Type: "boolean"},
				"max_chars":     {Type: "integer", Description: "Total budget, default 20000"},
			}, "thread")},
		{Name: "list_projects", Annotations: readOnly(), Description: "Projects (folders) in the archive with thread counts, most recent first.", InputSchema: obj(nil)},
		{Name: "list_threads", Annotations: readOnly(), Description: "Threads of a project (or all), newest first.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"project": str("Project name or id; empty for all"),
				"source":  {Type: "string", Enum: []any{"claude", "codex", "qwen", "opencode", "dsh", "antigravity"}},
				"limit":   {Type: "integer"},
			})},
		{Name: "resume", Annotations: readOnly(),
			Description: "The shell command that reopens a thread in its own agent (claude --resume, codex resume, qwen --resume, opencode --session, agy --resume), with the right folder. For DeepSeek Harness it opens the app, where the user picks the session by its title; empty when the app is not installed.",
			InputSchema: obj(map[string]*jsonschema.Schema{"thread": str("Thread id")}, "thread")},
		{Name: "status", Annotations: readOnly(), Description: "Archive size, counts per agent and the last sync.", InputSchema: obj(nil)},
		{Name: "active", Annotations: readOnly(),
			Description: "Agent sessions running on this Mac now (Claude Code, Codex, Qwen, DeepSeek Harness), without message text. " +
				"state: working (activity model or tool), waiting (activity user: the agent asks the user; approval: an Ithildin approval is pending), " +
				"paused (the process is open but idle). With activity approval, request shows what waits: server, tool, args (a shortened preview with secrets masked), " +
				"created, expires (the call is denied as a timeout after it) and open_url (a link that opens the request in the Ithildin app, where the user decides; opening it decides nothing). " +
				"waiting_for, when the source tells: permission (with activity user; ask shows tool and args, masked and shortened), question (with activity user), input (when paused: the turn is over). " +
				"state_since is when the current state, activity and waiting_for began. key (source:id) names the session from the start and works as thread in get_thread once archived; thread is the archive id, absent until the session is archived (usually within seconds); guessed means the process could not be checked. host is the app the session runs in (for example IntelliJ IDEA, Terminal, tmux), when known.",
			InputSchema: obj(nil)},
	}
}

func day(s string, end bool) int64 {
	if s == "" {
		return 0
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return 0
	}
	if end {
		t = t.Add(24*time.Hour - time.Millisecond)
	}
	return t.UnixMilli()
}

func (c *Chats) redact(s string) string {
	if c.Redact == nil {
		return s
	}
	return c.Redact(s)
}

func dateOf(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04")
}

func (c *Chats) Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		Query     string   `json:"query"`
		Variants  []string `json:"variants"`
		Project   string   `json:"project"`
		Source    string   `json:"source"`
		Since     string   `json:"since"`
		Until     string   `json:"until"`
		Limit     int      `json:"limit"`
		Subagents bool     `json:"include_subagents"`
		Thread    string   `json:"thread"`
		Around    int      `json:"around"`
		From      int      `json:"from"`
		To        int      `json:"to"`
		Tools     bool     `json:"include_tools"`
		MaxChars  int      `json:"max_chars"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
	}
	scope := agent.ProjectScope()
	sourceScope := agent.SourceScope()
	st := c.Store.ScopedFor(scope, sourceScope)
	switch tool {
	case "search":
		if in.Limit <= 0 || in.Limit > 30 {
			in.Limit = 10
		}
		hits, err := st.Search(ctx, chats.Query{Text: in.Query, Variants: in.Variants, Project: in.Project, Source: in.Source,
			Since: day(in.Since, false), Until: day(in.Until, true), Limit: in.Limit, Subagent: in.Subagents})
		if err != nil {
			return nil, err
		}
		type hit struct {
			Thread  int64  `json:"thread"`
			Title   string `json:"title"`
			Project string `json:"project"`
			Agent   string `json:"agent"`
			Model   string `json:"model,omitempty"`
			When    string `json:"when"`
			Seq     int    `json:"seq"`
			Role    string `json:"role"`
			Passage string `json:"passage"`
			Partial bool   `json:"partial_match,omitempty"`
		}
		out := []hit{}
		for _, h := range hits {
			out = append(out, hit{Thread: h.Thread.ID, Title: h.Thread.Title, Project: h.Thread.Project, Agent: h.Thread.Source,
				Model: h.Thread.Model, When: dateOf(h.Time), Seq: h.Seq, Role: h.Role, Passage: c.redact(h.Snippet), Partial: h.Partial})
		}
		return text(map[string]any{"results": out, "count": len(out)}), nil
	case "get_thread":
		t, err := c.findThread(ctx, st, agent, in.Thread)
		if err != nil {
			return nil, err
		}
		if in.Around > 0 {
			in.From, in.To = max(1, in.Around-6), in.Around+6
		}
		if in.MaxChars <= 0 {
			in.MaxChars = 20000
		}
		msgs, err := c.Store.Messages(ctx, t.ID, chats.MessagesOpts{From: in.From, To: in.To, IncludeTools: in.Tools, MaxBytes: 6000})
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# %s\nagent: %s · model: %s · project: %s · folder: %s · %s → %s · %d messages\nresume: %s\n\n",
			t.Title, t.Source, t.Model, t.Project, t.Cwd, dateOf(t.Created), dateOf(t.Updated), t.Messages, chats.ResumeCommand(t))
		for _, m := range msgs {
			if m.Kind == chats.KindImage {
				fmt.Fprintf(&b, "[%d] %s: [image]\n\n", m.Seq, m.Role)
				continue
			}
			label := m.Role
			if m.Name != "" {
				label += " " + m.Name
			}
			chunk := fmt.Sprintf("[%d] %s (%s): %s\n\n", m.Seq, label, dateOf(m.Time), c.redact(m.Text))
			if b.Len()+len(chunk) > in.MaxChars {
				fmt.Fprintf(&b, "… truncated at message %d; continue with from=%d\n", m.Seq, m.Seq)
				break
			}
			b.WriteString(chunk)
		}
		return text(b.String()), nil
	case "list_projects":
		ps, err := st.Projects(ctx)
		if err != nil {
			return nil, err
		}
		return text(ps), nil
	case "list_threads":
		var pid int64
		if in.Project != "" {
			ps, _ := st.Projects(ctx)
			for _, p := range ps {
				if fmt.Sprint(p.ID) == in.Project || strings.EqualFold(p.Name, in.Project) {
					pid = p.ID
				}
			}
			if pid == 0 {
				return nil, fmt.Errorf("no project %q", in.Project)
			}
		}
		ts, err := st.Threads(ctx, pid, in.Source, in.Limit)
		if err != nil {
			return nil, err
		}
		type row struct {
			ID      int64  `json:"thread"`
			Title   string `json:"title"`
			Agent   string `json:"agent"`
			Project string `json:"project"`
			Updated string `json:"updated"`
			N       int    `json:"messages"`
		}
		out := []row{}
		for _, t := range ts {
			out = append(out, row{t.ID, t.Title, t.Source, t.Project, dateOf(t.Updated), t.Messages})
		}
		return text(out), nil
	case "resume":
		t, err := c.findThread(ctx, st, agent, in.Thread)
		if err != nil {
			return nil, err
		}
		return text(chats.ResumeCommand(t)), nil
	case "active":
		if c.Active == nil {
			return nil, fmt.Errorf("live sessions are not available")
		}
		return text(c.Active(ctx, agent)), nil
	case "status":
		stats, err := st.Stats()
		if err != nil {
			return nil, err
		}
		out := map[string]any{"archive": stats}
		if c.Sync != nil && !scope.Restricted && !sourceScope.Restricted {
			out["last_sync"] = c.Sync.Last()
		}
		return text(out), nil
	}
	return nil, fmt.Errorf("unknown tool %q", tool)
}

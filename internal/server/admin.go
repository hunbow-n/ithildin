package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(v)
}

// redact hides plain (non-ref) values in env and headers.
func redact(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		if strings.HasPrefix(v, "ref:") || v == "" {
			out[k] = v
		} else {
			out[k] = "••••"
		}
	}
	return out
}

type serverView struct {
	vault.Server
	State     string   `json:"state"`
	Error     string   `json:"error,omitempty"`
	Tools     int      `json:"tools"`
	ToolNames []string `json:"tool_names,omitempty"`
}

func (d *Daemon) adminRoutes(mux *http.ServeMux) {
	h := func(pattern string, fn func(http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(d.admin)) != 1 {
				fail(w, http.StatusUnauthorized, fmt.Errorf("admin token required"))
				return
			}
			fn(w, r)
		})
	}
	d.chatRoutes(h)
	changed := func() {
		d.rebuildMasker()
		go d.Hub.Sync(context.Background())
	}

	h("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"box": d.boxStatus(), "servers": d.Hub.Status()})
	})

	// Secrets: metadata and verification fingerprint only; values never leave the daemon.
	h("GET /api/secrets", func(w http.ResponseWriter, r *http.Request) {
		type item struct {
			Name        string    `json:"name"`
			Note        string    `json:"note,omitempty"`
			Updated     time.Time `json:"updated"`
			UsedBy      []string  `json:"used_by,omitempty"`
			Fingerprint string    `json:"fingerprint"`
			Length      int       `json:"length"`
		}
		st := d.Store.Snapshot()
		var out []item
		for n, s := range st.Secrets {
			out = append(out, item{
				Name:        n,
				Note:        s.Note,
				Updated:     s.Updated,
				UsedBy:      secretUsedBy(st.Servers, n),
				Fingerprint: vault.SecretFingerprint(s.Value),
				Length:      utf8.RuneCountInString(s.Value),
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		writeJSON(w, 200, out)
	})
	h("PUT /api/secrets/{name...}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Value string  `json:"value"`
			Note  *string `json:"note"`
		}
		if err := readJSON(r, &in); err != nil || in.Value == "" {
			fail(w, 400, fmt.Errorf("value is required"))
			return
		}
		name := r.PathValue("name")
		if err := d.Store.SetSecretWithNote(name, in.Value, in.Note); err != nil {
			fail(w, 400, err)
			return
		}
		d.secretChanged(name)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("DELETE /api/secrets/{name...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := d.Store.DeleteSecret(name); err != nil {
			fail(w, 404, err)
			return
		}
		d.secretChanged(name)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h("GET /api/servers", func(w http.ResponseWriter, r *http.Request) {
		status := d.Hub.Status()
		live := map[string]serverView{}
		for _, u := range status {
			live[u.Name] = serverView{State: u.State, Error: u.Error, Tools: u.Tools, ToolNames: u.ToolNames}
		}
		var out []serverView
		for _, s := range d.Store.Snapshot().Servers {
			v := live[s.Name]
			s.Env, s.Headers = redact(s.Env), redact(s.Headers)
			s.Approval = s.ApprovalMode()
			v.Server = s
			out = append(out, v)
		}
		for _, u := range status {
			if u.Kind == "builtin" {
				out = append(out, serverView{Server: vault.Server{Name: u.Name, Kind: "builtin", Enabled: true, WriteTools: u.WriteTools}, State: u.State, Tools: u.Tools, ToolNames: u.ToolNames})
			}
		}
		writeJSON(w, 200, out)
	})
	h("POST /api/servers", func(w http.ResponseWriter, r *http.Request) {
		var s vault.Server
		if err := readJSON(r, &s); err != nil {
			fail(w, 400, err)
			return
		}
		if !vault.ValidName(s.Name) || strings.Contains(s.Name, "__") || s.Name == "ithil" || s.Name == "telegram" {
			fail(w, 400, fmt.Errorf("invalid or reserved server name %q", s.Name))
			return
		}
		err := d.Store.Update(func(st *vault.State) error {
			for i, x := range st.Servers {
				if x.Name == s.Name {
					// Keep plain values the app shows as redacted.
					for k, v := range s.Env {
						if v == "••••" {
							s.Env[k] = x.Env[k]
						}
					}
					for k, v := range s.Headers {
						if v == "••••" {
							s.Headers[k] = x.Headers[k]
						}
					}
					st.Servers[i] = s
					return nil
				}
			}
			st.Servers = append(st.Servers, s)
			return nil
		})
		if err != nil {
			fail(w, 400, err)
			return
		}
		changed()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("DELETE /api/servers/{name}", func(w http.ResponseWriter, r *http.Request) {
		err := d.Store.Update(func(st *vault.State) error {
			for i, x := range st.Servers {
				if x.Name == r.PathValue("name") {
					st.Servers = append(st.Servers[:i], st.Servers[i+1:]...)
					return nil
				}
			}
			return fmt.Errorf("no server %q", r.PathValue("name"))
		})
		if err != nil {
			fail(w, 404, err)
			return
		}
		changed()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	// Approval mode of one server: "none" (default) never asks, "writes" asks
	// before tools that change state, "all" before every call.
	h("POST /api/servers/{name}/approval", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Mode string `json:"mode"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		if !vault.ValidApproval(in.Mode) {
			fail(w, 400, fmt.Errorf("approval mode must be writes, all or none, got %q", in.Mode))
			return
		}
		name := r.PathValue("name")
		err := d.Store.Update(func(st *vault.State) error {
			for i := range st.Servers {
				if st.Servers[i].Name == name {
					st.Servers[i].Approval = in.Mode
					if in.Mode == vault.DefaultApproval {
						st.Servers[i].Approval = ""
					}
					return nil
				}
			}
			return fmt.Errorf("no server %q", name)
		})
		if err != nil {
			fail(w, 404, err)
			return
		}
		changed()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("POST /api/servers/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
		name, action := r.PathValue("name"), r.PathValue("action")
		if action == "reconnect" {
			d.Hub.Reconnect(name)
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		err := d.Store.Update(func(st *vault.State) error {
			for i := range st.Servers {
				if st.Servers[i].Name != name {
					continue
				}
				switch action {
				case "confirm":
					st.Servers[i].Draft, st.Servers[i].Enabled = false, true
				case "enable":
					if st.Servers[i].Draft {
						return fmt.Errorf("confirm the draft first")
					}
					st.Servers[i].Enabled = true
				case "disable":
					st.Servers[i].Enabled = false
				default:
					return fmt.Errorf("unknown action %q", action)
				}
				return nil
			}
			return fmt.Errorf("no server %q", name)
		})
		if err != nil {
			fail(w, 400, err)
			return
		}
		changed()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h("GET /api/agents", func(w http.ResponseWriter, r *http.Request) {
		agents := d.Store.Snapshot().Agents
		for i := range agents {
			agents[i].TokenHash = ""
		}
		if agents == nil {
			agents = []vault.Agent{}
		}
		writeJSON(w, 200, agents)
	})
	h("POST /api/agents", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name        string   `json:"name"`
			Scopes      []string `json:"scopes"`
			Projects    []string `json:"projects"`
			ChatSources []string `json:"chat_sources"`
			TTLHours    float64  `json:"ttl_hours"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		projects, err := d.resolveProjects(in.Projects)
		if err != nil {
			fail(w, 400, err)
			return
		}
		a, tok, err := d.Store.AddAgentWithRestrictions(in.Name, in.Scopes, projects, in.ChatSources, time.Duration(in.TTLHours*float64(time.Hour)))
		if err != nil {
			fail(w, 400, err)
			return
		}
		a.TokenHash = ""
		writeJSON(w, 200, map[string]any{"agent": a, "token": tok})
	})
	h("PUT /api/agents/{id}/scopes", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Scopes []string `json:"scopes"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		oldScopes, updated, err := d.Store.SetAgentScopes(r.PathValue("id"), in.Scopes)
		if err != nil {
			code := 400
			if errors.Is(err, vault.ErrNoAgent) {
				code = 404
			}
			fail(w, code, err)
			return
		}
		d.syncIntegrationScopes(updated.Name, updated.Scopes)
		d.Hub.EnforceScopes()
		d.notifyScopesChanged()
		d.Audit.Add(hub.Event{
			Kind:    "system",
			Agent:   updated.Name,
			Tool:    "agent.scopes",
			Outcome: "ok",
			Actor:   "admin",
			Before:  oldScopes,
			After:   updated.Scopes,
		})
		updated.TokenHash = ""
		writeJSON(w, 200, updated)
	})
	h("PUT /api/agents/{id}/projects", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Projects []string `json:"projects"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		projects, err := d.resolveProjects(in.Projects)
		if err != nil {
			fail(w, 400, err)
			return
		}
		oldProjects, updated, err := d.Store.SetAgentProjects(r.PathValue("id"), projects)
		if err != nil {
			code := 400
			if errors.Is(err, vault.ErrNoAgent) {
				code = 404
			}
			fail(w, code, err)
			return
		}
		d.syncIntegrationProjects(updated.Name, updated.Projects)
		d.Hub.EnforceScopes()
		d.notifyScopesChanged()
		d.Audit.Add(hub.Event{
			Kind:    "system",
			Agent:   updated.Name,
			Tool:    "agent.projects",
			Outcome: "ok",
			Actor:   "admin",
			Before:  oldProjects,
			After:   updated.Projects,
		})
		updated.TokenHash = ""
		writeJSON(w, 200, updated)
	})
	h("PUT /api/agents/{id}/chat-sources", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ChatSources []string `json:"chat_sources"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		oldSources, updated, err := d.Store.SetAgentChatSources(r.PathValue("id"), in.ChatSources)
		if err != nil {
			code := 400
			if errors.Is(err, vault.ErrNoAgent) {
				code = 404
			}
			fail(w, code, err)
			return
		}
		d.syncIntegrationChatSources(updated.Name, updated.ChatSources)
		d.Hub.EnforceScopes()
		d.notifyScopesChanged()
		d.Audit.Add(hub.Event{
			Kind:    "system",
			Agent:   updated.Name,
			Tool:    "agent.chat_sources",
			Outcome: "ok",
			Actor:   "admin",
			Before:  oldSources,
			After:   updated.ChatSources,
		})
		updated.TokenHash = ""
		writeJSON(w, 200, updated)
	})
	h("DELETE /api/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := d.Hub.RevokeAgent(r.PathValue("id"), ""); err != nil {
			fail(w, 404, err)
			return
		}
		d.notifyScopesChanged()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h("GET /api/approvals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, d.Hub.Approvals.List())
	})
	// Long poll: returns when the queue changes or after 25 s.
	h("GET /api/approvals/wait", func(w http.ResponseWriter, r *http.Request) {
		ch, cancel := d.Hub.Approvals.Subscribe()
		defer cancel()
		select {
		case <-ch:
		case <-time.After(25 * time.Second):
		case <-r.Context().Done():
			return
		}
		writeJSON(w, 200, d.Hub.Approvals.List())
	})
	h("POST /api/approvals/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Allow bool `json:"allow"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		if in.Allow && d.Hub.Approvals.NeedsAnswer(r.PathValue("id")) {
			fail(w, 400, hub.ErrNeedsAnswer)
			return
		}
		if !d.Hub.Approvals.Decide(r.PathValue("id"), in.Allow) {
			fail(w, 404, fmt.Errorf("no pending call %q: already decided or expired", r.PathValue("id")))
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	// Answers a question in the queue: one reply per question, in order.
	h("POST /api/approvals/{id}/answer", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Answers []hub.Reply `json:"answers"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		switch err := d.Hub.Approvals.Answer(r.PathValue("id"), in.Answers); {
		case errors.Is(err, hub.ErrNotPending):
			fail(w, 404, fmt.Errorf("no pending question %q: already answered or expired", r.PathValue("id")))
		case err != nil:
			fail(w, 400, err)
		default:
			writeJSON(w, 200, map[string]bool{"ok": true})
		}
	})

	h("GET /api/activity", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n <= 0 {
			n = 100
		}
		writeJSON(w, 200, d.Audit.Recent(n))
	})

	h("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, d.Store.Snapshot().Settings)
	})
	h("PUT /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var s vault.Settings
		if err := readJSON(r, &s); err != nil {
			fail(w, 400, err)
			return
		}
		if s.Fallback != "" && s.Fallback != "block" && s.Fallback != "direct" {
			fail(w, 400, fmt.Errorf("fallback must be block or direct"))
			return
		}
		switch s.TunlockGate {
		case "", "wait", "block", "off", "when-protected":
			s.TunlockGate = tunlock.NormPolicy(s.TunlockGate)
		default:
			fail(w, 400, fmt.Errorf("tunlock_gate must be wait, block or off"))
			return
		}
		err := d.Store.Update(func(st *vault.State) error {
			if s.Listen == "" {
				s.Listen = st.Settings.Listen
			}
			if s.Upstream == "" {
				s.Upstream = st.Settings.Upstream
			}
			if s.Integrations == nil {
				s.Integrations = st.Settings.Integrations
			}
			if s.IntegrationScopes == nil {
				s.IntegrationScopes = st.Settings.IntegrationScopes
			}
			if s.IntegrationProjects == nil {
				s.IntegrationProjects = st.Settings.IntegrationProjects
			}
			if s.IntegrationChatSources == nil {
				s.IntegrationChatSources = st.Settings.IntegrationChatSources
			}
			if s.Instructions == nil {
				s.Instructions = st.Settings.Instructions
			}
			if s.InstructionsMCP == nil {
				s.InstructionsMCP = st.Settings.InstructionsMCP
			}
			if s.ClaudeStatusLine == nil {
				s.ClaudeStatusLine = st.Settings.ClaudeStatusLine
			}
			// set only through /api/telegram, which checks it: a client
			// sending back old settings must not restore a previous owner
			s.Telegram = st.Settings.Telegram
			st.Settings = s
			return nil
		})
		if err != nil {
			fail(w, 400, err)
			return
		}
		d.Tunlock.Policy = s.TunlockGate
		d.Proxy.Upstream = s.Upstream
		d.rebuildMasker()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	// Telegram control chat: approvals with buttons, agents' questions.
	h("GET /api/telegram", func(w http.ResponseWriter, r *http.Request) {
		t := d.Store.Snapshot().Settings.Telegram
		if t == nil {
			t = &vault.TelegramSettings{}
		}
		writeJSON(w, 200, t)
	})
	h("PUT /api/telegram", func(w http.ResponseWriter, r *http.Request) {
		var in vault.TelegramSettings
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		if (in.ChatID == 0) != (in.OwnerID == 0) {
			fail(w, 400, fmt.Errorf("chat_id and owner_id go together; both 0 turns the control chat off"))
			return
		}
		if in.OwnerID < 0 {
			fail(w, 400, fmt.Errorf("owner_id must be a positive Telegram user ID"))
			return
		}
		err := d.Store.Update(func(st *vault.State) error {
			st.Settings.Telegram = nil
			if in.ChatID != 0 {
				st.Settings.Telegram = &in
			}
			return nil
		})
		if err != nil {
			fail(w, 400, err)
			return
		}
		if d.Control != nil {
			d.Control.NotifySettingsChanged()
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h("POST /api/telegram/detect", func(w http.ResponseWriter, r *http.Request) {
		if d.Control == nil {
			fail(w, 503, fmt.Errorf("telegram control is not available"))
			return
		}
		res, err := d.Control.Detect(r.Context())
		if err != nil {
			fail(w, 400, err)
			return
		}
		writeJSON(w, 200, res)
	})

	// Agent integrations.
	h("GET /api/integrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, d.Integrations())
	})
	h("POST /api/integrations/{name}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		it, err := d.SetIntegration(r.PathValue("name"), in.Enabled)
		if err != nil {
			writeJSON(w, 409, map[string]any{"error": err.Error(), "integration": it})
			return
		}
		writeJSON(w, 200, it)
	})

	d.registerClaudeProfiles(h)
	d.registerInstructions(h)

	// Chat archive.
	chatsOn := func(w http.ResponseWriter) bool {
		if d.Chats == nil {
			fail(w, 404, fmt.Errorf("chat archive is off"))
			return false
		}
		return true
	}
	h("GET /api/chats/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, d.chatStatus())
	})
	h("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		writeJSON(w, 200, d.sessions(r.Context()))
	})
	h("GET /api/events", d.adminEvents)
	h("POST /api/chats/sync", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		writeJSON(w, 200, d.Sync.Run(r.Context()))
	})
	h("GET /api/chats/projects", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		ps, err := d.Chats.ProjectsOf(r.Context(), r.URL.Query().Get("source"))
		if err != nil {
			fail(w, 500, err)
			return
		}
		if ps == nil {
			ps = []chats.Project{}
		}
		writeJSON(w, 200, ps)
	})
	h("GET /api/chats/threads", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		pid, _ := strconv.ParseInt(r.URL.Query().Get("project"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		ts, err := d.Chats.Threads(r.Context(), pid, r.URL.Query().Get("source"), limit)
		if err != nil {
			fail(w, 500, err)
			return
		}
		type view struct {
			chats.Thread
			Resume string `json:"resume"`
		}
		out := []view{}
		for _, t := range ts {
			out = append(out, view{t, chats.ResumeCommand(t)})
		}
		writeJSON(w, 200, out)
	})
	h("GET /api/chats/threads/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		t, err := d.Chats.FindThread(r.Context(), r.PathValue("id"))
		if err != nil {
			fail(w, 404, err)
			return
		}
		q := r.URL.Query()
		from, _ := strconv.Atoi(q.Get("from"))
		to, _ := strconv.Atoi(q.Get("to"))
		msgs, err := d.Chats.Messages(r.Context(), t.ID, chats.MessagesOpts{From: from, To: to,
			IncludeTools: q.Get("tools") == "1", IncludeMeta: q.Get("meta") == "1", MaxBytes: 20000})
		if err != nil {
			fail(w, 500, err)
			return
		}
		for i := range msgs {
			if msgs[i].Kind != chats.KindImage {
				msgs[i].Text = d.redactSecrets(msgs[i].Text)
			}
			if msgs[i].Kind == chats.KindImage && strings.HasPrefix(msgs[i].Text, "data:") && len(msgs[i].Text) > 2<<20 {
				msgs[i].Text = "[image]"
			}
		}
		if msgs == nil {
			msgs = []chats.Message{}
		}
		writeJSON(w, 200, map[string]any{"thread": t, "resume": chats.ResumeCommand(t), "messages": msgs})
	})
	h("GET /api/chats/search", func(w http.ResponseWriter, r *http.Request) {
		if !chatsOn(w) {
			return
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		t0 := time.Now()
		hits, err := d.Chats.Search(r.Context(), chats.Query{Text: q.Get("q"), Source: q.Get("source"), Project: q.Get("project"), Limit: limit})
		if err != nil {
			fail(w, 400, err)
			return
		}
		for i := range hits {
			hits[i].Snippet = d.redactSecrets(hits[i].Snippet)
		}
		if hits == nil {
			hits = []chats.Hit{}
		}
		writeJSON(w, 200, map[string]any{"hits": hits, "ms": float64(time.Since(t0).Microseconds()) / 1000})
	})

	// Masking playground for the app and `ithil mask`.
	h("POST /api/mask", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Text string }
		if err := readJSON(r, &in); err != nil {
			fail(w, 400, err)
			return
		}
		t0 := time.Now()
		m := d.masker.Load()
		out, st := m.Mask(in.Text)
		ms := float64(time.Since(t0).Microseconds()) / 1000
		writeJSON(w, 200, map[string]any{"masked": out, "found": st.Found, "ms": ms, "restored": m.Unmask(out)})
	})
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func secretUsedBy(servers []vault.Server, name string) []string {
	ref := "ref:" + name
	var used []string
	for _, sv := range servers {
		for _, v := range append(mapValues(sv.Env), append(mapValues(sv.Headers), sv.Args...)...) {
			if v == ref {
				used = append(used, sv.Name)
				break
			}
		}
	}
	return used
}

// secretChanged refreshes the masker, resets the Telegram control bot when its
// token changed, and reconnects enabled MCP servers referencing the secret so
// they pick up the updated value (or drop a deleted one) without a manual restart.
func (d *Daemon) secretChanged(name string) {
	if name == "telegram/bot" && d.Control != nil {
		d.Control.ResetBot()
	}
	d.rebuildMasker()
	st := d.Store.Snapshot()
	ref := "ref:" + name
	reconnected := false
	for _, sv := range st.Servers {
		if !sv.Enabled || sv.Draft {
			continue
		}
		for _, v := range append(mapValues(sv.Env), append(mapValues(sv.Headers), sv.Args...)...) {
			if v == ref {
				d.Hub.Reconnect(sv.Name)
				reconnected = true
				break
			}
		}
	}
	if !reconnected {
		go d.Hub.Sync(context.Background())
	}
}

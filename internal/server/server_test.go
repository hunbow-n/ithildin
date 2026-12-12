package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeUpstream is an HTTP MCP server with one read and one write tool. It
// requires the header the vault injects.
func fakeUpstream(t *testing.T) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	type in struct {
		Q string `json:"q"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "search", Description: "find", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, r *mcp.CallToolRequest, a in) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found " + a.Q}}}, nil, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "send_message", Description: "send"},
		func(ctx context.Context, r *mcp.CallToolRequest, a in) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sent " + a.Q}}}, nil, nil
		})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "upstream-secret-123" {
			http.Error(w, "no key", 401)
			return
		}
		h.ServeHTTP(w, r)
	}))
}

type env struct {
	d     *Daemon
	srv   *httptest.Server
	admin string
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	d, err := New(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	d.Tunlock.Policy = "off"
	up := fakeUpstream(t)
	t.Cleanup(up.Close)
	if err := d.Store.SetSecret("fake/key", "upstream-secret-123", ""); err != nil {
		t.Fatal(err)
	}
	_ = d.Store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{Name: "fake", Kind: "http", URL: up.URL, Enabled: true,
			Headers: map[string]string{"X-Api-Key": "ref:fake/key"}})
		return nil
	})
	d.Hub.Sync(context.Background())
	t.Cleanup(d.Hub.Close)
	srv := httptest.NewServer(d.Handler())
	t.Cleanup(srv.Close)
	return &env{d: d, srv: srv, admin: d.admin}
}

func (e *env) api(t *testing.T, method, path string, body any, out any) int {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

type tokenRT struct{ tok string }

func (t tokenRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) client(t *testing.T, token string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp", HTTPClient: &http.Client{Transport: tokenRT{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	var names []string
	for tool, err := range s.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	return names
}

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestAgentSeesScopedToolsAndCallsThem(t *testing.T) {
	e := setup(t)
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude", "scopes": []string{"*"}}, &created)
	s := e.client(t, created.Token)
	names := strings.Join(toolNames(t, s), ",")
	for _, want := range []string{"fake__search", "fake__send_message", "ithil__status", "telegram__get_updates"} {
		if !strings.Contains(names, want) {
			t.Fatalf("missing %s in %s", want, names)
		}
	}
	r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__search", Arguments: map[string]any{"q": "x"}})
	if err != nil || resultText(r) != "found x" {
		t.Fatalf("search: %v %q", err, resultText(r))
	}

	// Scoped agent sees only what it is allowed.
	var limited struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "ro", "scopes": []string{"fake:search"}}, &limited)
	names = strings.Join(toolNames(t, e.client(t, limited.Token)), ",")
	if names != "fake__search" {
		t.Fatalf("scoped agent sees %s", names)
	}
}

func TestServersDoNotAskByDefault(t *testing.T) {
	e := setup(t)
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	r, err := e.client(t, created.Token).CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
	if err != nil || resultText(r) != "sent hi" {
		t.Fatalf("write tool did not run without approval: %v %q", err, resultText(r))
	}
	var list []struct {
		Approval string `json:"approval"`
	}
	e.api(t, "GET", "/api/servers", nil, &list)
	if len(list) == 0 || list[0].Approval != "none" {
		t.Fatalf("default mode not reported: %+v", list)
	}
}

func TestWriteToolWaitsForApproval(t *testing.T) {
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token)

	for _, allow := range []bool{true, false} {
		done := make(chan *mcp.CallToolResult, 1)
		go func() {
			r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
			if err != nil {
				t.Error(err)
			}
			done <- r
		}()
		var pending []struct {
			ID   string `json:"id"`
			Tool string `json:"tool"`
			Args string `json:"args"`
		}
		deadline := time.Now().Add(5 * time.Second)
		for len(pending) == 0 && time.Now().Before(deadline) {
			e.api(t, "GET", "/api/approvals", nil, &pending)
			time.Sleep(20 * time.Millisecond)
		}
		if len(pending) != 1 || pending[0].Tool != "send_message" || !strings.Contains(pending[0].Args, "hi") {
			t.Fatalf("pending %+v", pending)
		}
		select {
		case <-done:
			t.Fatal("write tool ran before approval")
		default:
		}
		e.api(t, "POST", "/api/approvals/"+pending[0].ID, map[string]bool{"allow": allow}, nil)
		r := <-done
		if allow && resultText(r) != "sent hi" {
			t.Fatalf("approved call: %q", resultText(r))
		}
		if !allow && (!r.IsError || !strings.Contains(resultText(r), "denied")) {
			t.Fatalf("denied call: %q", resultText(r))
		}
	}
}

func TestApprovalModeNoneAppliesToOpenSession(t *testing.T) {
	e := setup(t)
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token) // session built before the change
	e.d.Hub.Approvals.Timeout = 200 * time.Millisecond

	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "sometimes"}, nil); code != 400 {
		t.Fatalf("bad mode accepted: %d", code)
	}
	if code := e.api(t, "POST", "/api/servers/nope/approval", map[string]string{"mode": "none"}, nil); code != 404 {
		t.Fatalf("unknown server: %d", code)
	}
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "none"}, nil); code != 200 {
		t.Fatalf("set none: %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	var text string
	for time.Now().Before(deadline) {
		r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
		if err != nil {
			t.Fatal(err)
		}
		if text = resultText(r); text == "sent hi" {
			break
		}
	}
	if text != "sent hi" {
		t.Fatalf("write tool still waits for approval: %q", text)
	}
	var list []struct {
		Name     string `json:"name"`
		Approval string `json:"approval"`
	}
	e.api(t, "GET", "/api/servers", nil, &list)
	if len(list) == 0 || list[0].Name != "fake" || list[0].Approval != "none" {
		t.Fatalf("servers: %+v", list)
	}

	// Back to asking before changes: writes wait again.
	e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
		if text = resultText(r); text != "sent hi" {
			break
		}
	}
	if !strings.Contains(text, "timeout") {
		t.Fatalf("writes mode did not ask: %q", text)
	}
}

func TestBadTokenRejected(t *testing.T) {
	e := setup(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer ith_nope")
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 401 {
		t.Fatalf("code %d", resp.StatusCode)
	}
	if code := e.api(t, "GET", "/api/status", nil, nil); code != 200 {
		t.Fatalf("admin status %d", code)
	}
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/secrets", nil)
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != 401 {
		t.Fatalf("admin without token: %d", resp.StatusCode)
	}
}

func TestSecretsNeverReturned(t *testing.T) {
	e := setup(t)
	var raw json.RawMessage
	e.api(t, "GET", "/api/secrets", nil, &raw)
	e2 := fmt.Sprint(string(raw))
	var servers json.RawMessage
	e.api(t, "GET", "/api/servers", nil, &servers)
	if strings.Contains(e2+string(servers), "upstream-secret-123") {
		t.Fatal("secret value returned by the admin API")
	}
	if !strings.Contains(e2, `"used_by":["fake"]`) {
		t.Fatalf("used_by missing: %s", e2)
	}
}

func TestProposeServerIsDraft(t *testing.T) {
	e := setup(t)
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token)
	r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__propose_server", Arguments: map[string]any{
		"name": "newsrv", "kind": "http", "url": "http://127.0.0.1:1/mcp", "headers": map[string]string{"Authorization": "ref:missing/token"}}})
	if err != nil || r.IsError {
		t.Fatalf("%v %q", err, resultText(r))
	}
	if !strings.Contains(resultText(r), "missing/token") {
		t.Fatalf("missing secret not reported: %q", resultText(r))
	}
	var servers []struct {
		Name    string `json:"name"`
		Draft   bool   `json:"draft"`
		Enabled bool   `json:"enabled"`
	}
	e.api(t, "GET", "/api/servers", nil, &servers)
	for _, sv := range servers {
		if sv.Name == "newsrv" && (!sv.Draft || sv.Enabled) {
			t.Fatalf("proposal is live: %+v", sv)
		}
	}
}

func TestServerNameWithSlashCanBeTurnedOffAndRemoved(t *testing.T) {
	e := setup(t)
	const name = "aiant/momentbook"
	if status := e.api(t, "POST", "/api/servers", map[string]any{"name": name, "kind": "http", "url": "http://127.0.0.1:1/mcp", "enabled": true}, nil); status != 200 {
		t.Fatalf("add: HTTP %d", status)
	}
	path := "/api/servers/" + url.PathEscape(name)
	if status := e.api(t, "POST", path+"/disable", nil, nil); status != 200 {
		t.Fatalf("disable: HTTP %d", status)
	}
	if status := e.api(t, "DELETE", path, nil, nil); status != 200 {
		t.Fatalf("delete: HTTP %d", status)
	}
	var servers []struct {
		Name string `json:"name"`
	}
	e.api(t, "GET", "/api/servers", nil, &servers)
	for _, s := range servers {
		if s.Name == name {
			t.Fatal("server still listed")
		}
	}
}

// A server stuck in "connecting" (an OAuth sign-in nobody finished) must not
// delay initialize or tool calls, nor the tool list of an agent that cannot use it.
func TestStuckServerDoesNotDelayRequests(t *testing.T) {
	e := setup(t)
	_ = e.d.Store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{Name: "stuck", Kind: "stdio", Command: "/bin/sh", Args: []string{"-c", "exec sleep 300"}, Enabled: true})
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // kills the stuck process
	go e.d.Hub.Sync(ctx)
	connecting := func() bool {
		for _, u := range e.d.Hub.Status() {
			if u.Name == "stuck" && u.State == "connecting" {
				return true
			}
		}
		return false
	}
	for i := 0; !connecting(); i++ {
		if i == 100 {
			t.Fatal("stuck server never started connecting")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var all, scoped struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude", "scopes": []string{"*"}}, &all)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "ro", "scopes": []string{"fake:search"}}, &scoped)

	start := time.Now()
	s := e.client(t, all.Token) // initialize
	r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__search", Arguments: map[string]any{"q": "x"}})
	if err != nil || resultText(r) != "found x" {
		t.Fatalf("search: %v %q", err, resultText(r))
	}
	if names := strings.Join(toolNames(t, e.client(t, scoped.Token)), ","); names != "fake__search" {
		t.Fatalf("scoped agent sees %s", names)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("requests took %s with a server stuck in connecting", d)
	}
}

func TestAwaitsKeepsBody(t *testing.T) {
	for _, c := range []struct {
		method, body string
		wait         bool
		tool         string
	}{
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, true, ""},
		{"POST", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fake__search"}}`, true, "fake__search"},
		{"POST", `{"jsonrpc":"2.0","id":3,"method":"initialize","params":{}}`, false, ""},
		{"POST", `not json`, false, ""},
		{"GET", ``, false, ""},
	} {
		r := httptest.NewRequest(c.method, "/mcp", strings.NewReader(c.body))
		wait, tool := awaits(r)
		if wait != c.wait || tool != c.tool {
			t.Errorf("%s %s: got %v %q, want %v %q", c.method, c.body, wait, tool, c.wait, c.tool)
		}
		if c.method == "POST" {
			if rest, _ := io.ReadAll(r.Body); string(rest) != c.body {
				t.Errorf("body after awaits: %q", rest)
			}
		}
	}
}

func TestClientDecidesApprovals(t *testing.T) {
	e := setup(t)
	e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil)
	type agentResp struct {
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
		Token string `json:"token"`
	}
	var worker, office, claude agentResp
	e.api(t, "POST", "/api/agents", map[string]any{"name": "worker"}, &worker)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "office"}, &office)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &claude)
	ws, cs := e.client(t, worker.Token), e.client(t, office.Token)
	hasDecide := func() bool { return slices.Contains(toolNames(t, cs), "approvals__decide") }

	if hasDecide() {
		t.Fatal("approvals tools visible without the right")
	}
	if code := e.api(t, "POST", "/api/agents/"+claude.Agent.ID+"/approver", map[string]bool{"on": true}, nil); code != 400 {
		t.Fatalf("integration token got the right: %d", code)
	}
	if code := e.api(t, "POST", "/api/agents/nope/approver", map[string]bool{"on": true}, nil); code != 404 {
		t.Fatalf("unknown agent: %d", code)
	}
	if code := e.api(t, "POST", "/api/agents/"+office.Agent.ID+"/approver", map[string]bool{"on": true}, nil); code != 200 {
		t.Fatalf("grant: %d", code)
	}
	if !hasDecide() || !slices.Contains(toolNames(t, cs), "approvals__list") {
		t.Fatal("approvals tools missing after the grant")
	}

	call := func(s *mcp.ClientSession) chan string {
		done := make(chan string, 1)
		go func() {
			r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
			if err != nil {
				t.Error(err)
				done <- ""
				return
			}
			done <- resultText(r)
		}()
		return done
	}
	type pending struct {
		ID, Agent, Server, Tool, Args string
		Expires                       time.Time
	}
	waitOne := func(agent string) pending {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "approvals__list"})
			if err != nil {
				t.Fatal(err)
			}
			var list []pending
			_ = json.Unmarshal([]byte(resultText(r)), &list)
			for _, p := range list {
				if p.Agent == agent {
					return p
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("no pending call from %s", agent)
		return pending{}
	}
	decide := func(id string, allow bool) *mcp.CallToolResult {
		r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "approvals__decide", Arguments: map[string]any{"id": id, "allow": allow}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// Another agent's request: the client allows it, the agent gets the result.
	done := call(ws)
	p := waitOne("worker")
	if p.Server != "fake" || p.Tool != "send_message" || !strings.Contains(p.Args, "hi") || p.Expires.IsZero() {
		t.Fatalf("pending %+v", p)
	}
	if r := decide(p.ID, true); r.IsError {
		t.Fatalf("decide: %s", resultText(r))
	}
	if got := <-done; got != "sent hi" {
		t.Fatalf("allowed call: %q", got)
	}
	if code := e.api(t, "POST", "/api/approvals/"+p.ID, map[string]bool{"allow": false}, nil); code != 404 {
		t.Fatalf("second decision accepted: %d", code)
	}

	// The client's own request: refused for it, the app still decides.
	done = call(cs)
	p = waitOne("office")
	if r := decide(p.ID, true); !r.IsError || !strings.Contains(resultText(r), "itself") {
		t.Fatalf("own request: %q", resultText(r))
	}
	e.api(t, "POST", "/api/approvals/"+p.ID, map[string]bool{"allow": false}, nil)
	if got := <-done; !strings.Contains(got, "denied") {
		t.Fatalf("app denial: %q", got)
	}

	by := map[string]string{}
	for _, ev := range e.d.Hub.Audit.Recent(0) {
		if ev.Kind == "approval" {
			by[ev.Agent] = ev.Outcome + " " + ev.DecidedBy
		}
	}
	if by["worker"] != "ok agent:office" || by["office"] != "denied app" {
		t.Fatalf("audit: %v", by)
	}

	// Revoking the right takes effect on the next request.
	e.api(t, "POST", "/api/agents/"+office.Agent.ID+"/approver", map[string]bool{"on": false}, nil)
	if hasDecide() {
		t.Fatal("approvals tools still visible after revoking")
	}
}

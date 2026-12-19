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

	"github.com/hunbow-n/ithildin/internal/builtin"
	"github.com/hunbow-n/ithildin/internal/hub"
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
		// The app finds how a request it was linked to ended by its id.
		var events []struct{ Kind, Outcome, Approval string }
		e.api(t, "GET", "/api/activity?n=10", nil, &events)
		want := map[bool]string{true: "ok", false: "denied"}[allow]
		if !slices.ContainsFunc(events, func(ev struct{ Kind, Outcome, Approval string }) bool {
			return ev.Kind == "approval" && ev.Approval == pending[0].ID && ev.Outcome == want
		}) {
			t.Errorf("no %s approval event for %s in %+v", want, pending[0].ID, events)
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
	var list []struct {
		Name        string   `json:"name"`
		Note        string   `json:"note"`
		UsedBy      []string `json:"used_by"`
		Fingerprint string   `json:"fingerprint"`
		Length      int      `json:"length"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "fake/key" {
		t.Fatalf("unexpected secrets list: %+v", list)
	}
	wantFP := vault.SecretFingerprint("upstream-secret-123")
	if list[0].Fingerprint != wantFP || list[0].Length != len("upstream-secret-123") {
		t.Fatalf("got fingerprint=%q length=%d, want %q and %d", list[0].Fingerprint, list[0].Length, wantFP, len("upstream-secret-123"))
	}

	// Update via URL-encoded name with slash: fingerprint/length change, note is updated,
	// and the server using ref:fake/key reconnects and fails with the wrong key.
	path := "/api/secrets/" + url.PathEscape("fake/key")
	if code := e.api(t, "PUT", path, map[string]any{"value": "wrong-key-😀", "note": "debug"}, nil); code != 200 {
		t.Fatalf("PUT %s: HTTP %d", path, code)
	}
	list = nil
	e.api(t, "GET", "/api/secrets", nil, &list)
	if len(list) != 1 || list[0].Fingerprint != vault.SecretFingerprint("wrong-key-😀") || list[0].Length != 11 || list[0].Note != "debug" {
		t.Fatalf("after update: %+v", list)
	}
	waitServerState := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			for _, u := range e.d.Hub.Status() {
				if u.Name == "fake" && u.State == want {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("fake server did not reach state %q: %+v", want, e.d.Hub.Status())
	}
	waitServerState("error")

	// Omitting note preserves existing note; restoring valid secret reconnects server back to ready.
	if code := e.api(t, "PUT", path, map[string]any{"value": "upstream-secret-123"}, nil); code != 200 {
		t.Fatalf("PUT restore: HTTP %d", code)
	}
	list = nil
	e.api(t, "GET", "/api/secrets", nil, &list)
	if list[0].Note != "debug" || list[0].Fingerprint != wantFP {
		t.Fatalf("note should be preserved and fingerprint restored: %+v", list)
	}
	waitServerState("ready")

	// Explicit empty note clears it.
	if code := e.api(t, "PUT", path, map[string]any{"value": "upstream-secret-123", "note": ""}, nil); code != 200 {
		t.Fatalf("PUT clear note: HTTP %d", code)
	}
	list = nil
	e.api(t, "GET", "/api/secrets", nil, &list)
	if list[0].Note != "" {
		t.Fatalf("note should be cleared: %+v", list)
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

func TestIssuedAgentIsTracedAndRevoked(t *testing.T) {
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	var shared, office struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude", "scopes": []string{"*"}}, &shared)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "office", "scopes": []string{"fake", "ithil:issue_agent", "ithil:revoke_agent"}}, &office)
	if names := toolNames(t, e.client(t, shared.Token)); slices.Contains(names, "ithil__issue_agent") || slices.Contains(names, "ithil__revoke_agent") {
		t.Fatalf("a * token sees the token tools: %v", names)
	}
	sys := e.client(t, office.Token)
	issue := func(scopes ...string) (*mcp.CallToolResult, error) {
		return sys.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__issue_agent", Arguments: map[string]any{"name": "e1", "scopes": scopes}})
	}
	if r, err := issue("*"); err != nil || !r.IsError {
		t.Fatalf("issued wider scopes: %v %q", err, resultText(r))
	}
	r, err := issue("fake")
	if err != nil || r.IsError {
		t.Fatalf("issue: %v %q", err, resultText(r))
	}
	var child struct{ ID, Name, Token string }
	if err := json.Unmarshal([]byte(resultText(r)), &child); err != nil || child.Name != "office/e1" || child.Token == "" {
		t.Fatalf("issued %q: %v", resultText(r), err)
	}

	emp := e.client(t, child.Token)
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		r, err := emp.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
		if err != nil {
			t.Error(err)
		}
		done <- r
	}()
	var pending []struct{ ID, Agent string }
	for deadline := time.Now().Add(5 * time.Second); len(pending) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.api(t, "GET", "/api/approvals", nil, &pending)
	}
	if len(pending) != 1 || pending[0].Agent != "office/e1" {
		t.Fatalf("pending %+v", pending)
	}
	r, err = sys.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__revoke_agent", Arguments: map[string]any{"agent": "office/e1"}})
	if err != nil || r.IsError {
		t.Fatalf("revoke: %v %q", err, resultText(r))
	}
	if r := <-done; !r.IsError || !strings.Contains(resultText(r), "revoked") {
		t.Fatalf("pending call after revocation: %q", resultText(r))
	}
	if e.api(t, "GET", "/api/approvals", nil, &pending); len(pending) != 0 {
		t.Fatalf("still pending: %+v", pending)
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+child.Token)
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 401 {
		t.Fatalf("revoked token: %d", resp.StatusCode)
	}
}

func TestDroppedCallLeavesApprovalQueue(t *testing.T) {
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	// A plain POST like curl's, without initialize: the SDK serves it with a
	// protocol version whose tool context ignores the request's end.
	ctx, cancel := context.WithCancel(context.Background())
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fake__send_message","arguments":{"q":"hi"}}}`
	req, _ := http.NewRequestWithContext(ctx, "POST", e.srv.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+created.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	pending := func() int {
		var p []struct{ ID string }
		e.api(t, "GET", "/api/approvals", nil, &p)
		return len(p)
	}
	for deadline := time.Now().Add(5 * time.Second); pending() == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the call never reached the approval queue")
		}
	}
	cancel()
	for deadline := time.Now().Add(5 * time.Second); pending() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the dropped call still waits for approval")
		}
	}
}

func TestAgentSystemSeesItsAgentsApprovals(t *testing.T) {
	e := setup(t)
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	var shared, office struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude", "scopes": []string{"*"}}, &shared)
	e.api(t, "POST", "/api/agents", map[string]any{"name": "office", "scopes": []string{"fake", "ithil:issue_agent", "ithil:agent_approvals"}}, &office)
	other := e.client(t, shared.Token)
	if slices.Contains(toolNames(t, other), "ithil__agent_approvals") {
		t.Fatal("a * token sees ithil__agent_approvals")
	}
	sys := e.client(t, office.Token)
	r, err := sys.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__issue_agent", Arguments: map[string]any{"name": "e1", "scopes": []string{"fake"}}})
	if err != nil || r.IsError {
		t.Fatalf("issue: %v %q", err, resultText(r))
	}
	var child struct{ Token string }
	_ = json.Unmarshal([]byte(resultText(r)), &child)

	send := func(s *mcp.ClientSession) {
		go func() {
			_, _ = s.CallTool(context.Background(), &mcp.CallToolParams{Name: "fake__send_message", Arguments: map[string]any{"q": "hi"}})
		}()
	}
	send(e.client(t, child.Token))
	send(other)
	var pending []struct{ ID string }
	for deadline := time.Now().Add(5 * time.Second); len(pending) < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.api(t, "GET", "/api/approvals", nil, &pending)
	}
	if len(pending) != 2 {
		t.Fatalf("pending %+v", pending)
	}
	r, err = sys.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__agent_approvals"})
	if err != nil || r.IsError {
		t.Fatalf("agent_approvals: %v %q", err, resultText(r))
	}
	var seen []struct{ Agent, Server, Tool, Args string }
	if err := json.Unmarshal([]byte(resultText(r)), &seen); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Agent != "office/e1" || seen[0].Tool != "send_message" || !strings.Contains(seen[0].Args, "hi") {
		t.Fatalf("seen %+v", seen)
	}
	for _, p := range pending {
		e.api(t, "POST", "/api/approvals/"+p.ID, map[string]bool{"allow": false}, nil)
	}
}

func TestActivityRestoresAfterDaemonRestart(t *testing.T) {
	e := setup(t)
	dir := e.d.Dir
	e.d.Audit.Add(hub.Event{Kind: "tool", Agent: "claude", Server: "fake", Tool: "first", Outcome: "ok"})
	e.d.Audit.Add(hub.Event{Kind: "tool", Agent: "claude", Server: "fake", Tool: "second", Outcome: "ok"})
	if err := e.d.Audit.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := New(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d2.Hub.Close()
		_ = d2.Audit.Close()
	})
	d2.Tunlock.Policy = "off"
	srv2 := httptest.NewServer(d2.Handler())
	t.Cleanup(srv2.Close)
	e2 := &env{d: d2, srv: srv2, admin: d2.admin}

	var events []struct{ Kind, Tool, Outcome string }
	if code := e2.api(t, "GET", "/api/activity?n=10", nil, &events); code != 200 {
		t.Fatalf("GET /api/activity: %d", code)
	}
	if len(events) < 2 || events[0].Tool != "second" || events[1].Tool != "first" {
		t.Fatalf("restored activity = %+v, want [second, first] newest first", events)
	}
}

func TestPendingApprovalInterruptedAcrossRestartCannotReplay(t *testing.T) {
	e := setup(t)
	dir := e.d.Dir
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token)

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		r, _ := s.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "fake__send_message",
			Arguments: map[string]any{"q": "do-not-replay"},
		})
		done <- r
	}()

	var pending []struct{ ID, Tool string }
	for deadline := time.Now().Add(5 * time.Second); len(pending) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.api(t, "GET", "/api/approvals", nil, &pending)
	}
	if len(pending) != 1 || pending[0].Tool != "send_message" {
		t.Fatalf("pending = %+v", pending)
	}
	approvalID := pending[0].ID

	// Simulate daemon shutdown/restart while the approval is waiting.
	e.d.Hub.Approvals.InterruptAll()
	r := <-done
	if r == nil || !r.IsError {
		t.Fatalf("interrupted call must return error, got %+v", r)
	}
	if err := e.d.Audit.Close(); err != nil {
		t.Fatal(err)
	}

	// Start a fresh daemon instance on the same directory.
	d2, err := New(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d2.Hub.Close()
		_ = d2.Audit.Close()
	})
	d2.Tunlock.Policy = "off"
	srv2 := httptest.NewServer(d2.Handler())
	t.Cleanup(srv2.Close)
	e2 := &env{d: d2, srv: srv2, admin: d2.admin}

	var afterPending []struct{ ID string }
	if code := e2.api(t, "GET", "/api/approvals", nil, &afterPending); code != 200 || len(afterPending) != 0 {
		t.Fatalf("after restart pending = (%d) %+v, want empty", code, afterPending)
	}
	if code := e2.api(t, "POST", "/api/approvals/"+approvalID, map[string]bool{"allow": true}, nil); code != 404 {
		t.Fatalf("POST old approval after restart = %d, want 404", code)
	}

	var events []struct{ Kind, Outcome, Error, Approval string }
	if code := e2.api(t, "GET", "/api/activity?n=20", nil, &events); code != 200 {
		t.Fatalf("GET /api/activity: %d", code)
	}
	found := false
	for _, ev := range events {
		if ev.Kind == "approval" && ev.Approval == approvalID {
			if ev.Outcome != "interrupted" || ev.Error == "" {
				t.Fatalf("restored approval event = %+v, want interrupted with error detail", ev)
			}
			found = true
		}
		if ev.Kind == "tool" && ev.Outcome == "ok" {
			t.Fatalf("old approval replayed tool execution: %+v", events)
		}
	}
	if !found {
		t.Fatalf("interrupted approval %s not found in activity: %+v", approvalID, events)
	}
}

func TestIthilStatusAndInstructionsShowEffectiveApprovalMode(t *testing.T) {
	e := setup(t)
	var created struct {
		Token string `json:"token"`
	}
	e.api(t, "POST", "/api/agents", map[string]any{"name": "claude"}, &created)
	s := e.client(t, created.Token)

	// Default mode is none: instructions and ithil__status both report fake=none.
	instr := s.InitializeResult().Instructions
	if strings.Contains(instr, "Tools that change something wait for the user's approval") {
		t.Fatalf("instructions still promise unconditional approval: %q", instr)
	}
	if !strings.Contains(instr, "fake=none") || !strings.Contains(instr, "ithil__remember") {
		t.Fatalf("initial instructions missing effective policy: %q", instr)
	}

	readStatus := func(cs *mcp.ClientSession) map[string]struct {
		Approval   string   `json:"approval"`
		WriteTools []string `json:"write_tools"`
		ReadTools  []string `json:"read_tools"`
	} {
		t.Helper()
		r, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ithil__status"})
		if err != nil || r.IsError {
			t.Fatalf("ithil__status: %v %q", err, resultText(r))
		}
		var body struct {
			Servers []struct {
				Name       string   `json:"name"`
				Approval   string   `json:"approval"`
				WriteTools []string `json:"write_tools"`
				ReadTools  []string `json:"read_tools"`
			} `json:"servers"`
		}
		if err := json.Unmarshal([]byte(resultText(r)), &body); err != nil {
			t.Fatalf("decode ithil__status: %v\n%s", err, resultText(r))
		}
		out := map[string]struct {
			Approval   string   `json:"approval"`
			WriteTools []string `json:"write_tools"`
			ReadTools  []string `json:"read_tools"`
		}{}
		for _, srv := range body.Servers {
			out[srv.Name] = struct {
				Approval   string   `json:"approval"`
				WriteTools []string `json:"write_tools"`
				ReadTools  []string `json:"read_tools"`
			}{Approval: srv.Approval, WriteTools: srv.WriteTools, ReadTools: srv.ReadTools}
		}
		return out
	}

	st := readStatus(s)
	if st["fake"].Approval != "none" {
		t.Fatalf("initial ithil__status fake approval = %q, want none", st["fake"].Approval)
	}
	if !slices.Equal(st["ithil"].WriteTools, []string{"remember"}) {
		t.Fatalf("ithil built-in write_tools = %v, want [remember]", st["ithil"].WriteTools)
	}

	// Switch fake to writes: existing open session sees live effective mode via ithil__status,
	// and a new session sees fake=writes in its instructions.
	if code := e.api(t, "POST", "/api/servers/fake/approval", map[string]string{"mode": "writes"}, nil); code != 200 {
		t.Fatalf("set writes: %d", code)
	}
	e.d.Hub.Sync(context.Background())

	st = readStatus(s)
	if st["fake"].Approval != "writes" {
		t.Fatalf("live ithil__status fake approval = %q, want writes", st["fake"].Approval)
	}
	s2 := e.client(t, created.Token)
	if !strings.Contains(s2.InitializeResult().Instructions, "fake=writes") {
		t.Fatalf("new session instructions missing fake=writes: %q", s2.InitializeResult().Instructions)
	}
}

func TestTelegramControlAPIAndSettingsPreservation(t *testing.T) {
	e := setup(t)

	// Initially off.
	var got vault.TelegramSettings
	if code := e.api(t, "GET", "/api/telegram", nil, &got); code != 200 {
		t.Fatalf("GET /api/telegram: %d", code)
	}
	if got != (vault.TelegramSettings{}) {
		t.Fatalf("initial telegram settings = %+v, want zero", got)
	}

	// Validation: chat_id and owner_id must go together, and owner_id must be positive.
	for _, bad := range []vault.TelegramSettings{
		{ChatID: -500, OwnerID: 0, Approvals: true},
		{ChatID: 0, OwnerID: 77, Approvals: true},
		{ChatID: -500, OwnerID: -77, Approvals: true},
	} {
		if code := e.api(t, "PUT", "/api/telegram", bad, nil); code != 400 {
			t.Fatalf("PUT /api/telegram %+v: got %d, want 400", bad, code)
		}
	}

	// Configure control chat.
	want := vault.TelegramSettings{ChatID: -500, OwnerID: 77, Approvals: true}
	if code := e.api(t, "PUT", "/api/telegram", want, nil); code != 200 {
		t.Fatalf("PUT /api/telegram valid: %d", code)
	}
	if code := e.api(t, "GET", "/api/telegram", nil, &got); code != 200 || got != want {
		t.Fatalf("GET /api/telegram after setup = %d %+v, want %+v", code, got, want)
	}

	// PUT /api/settings (e.g. from the app) must not erase or overwrite Settings.Telegram.
	var st vault.Settings
	if code := e.api(t, "GET", "/api/settings", nil, &st); code != 200 {
		t.Fatalf("GET /api/settings: %d", code)
	}
	st.Telegram = nil
	if code := e.api(t, "PUT", "/api/settings", st, nil); code != 200 {
		t.Fatalf("PUT /api/settings (nil telegram): %d", code)
	}
	if code := e.api(t, "GET", "/api/telegram", nil, &got); code != 200 || got != want {
		t.Fatalf("PUT /api/settings erased telegram: %+v, want %+v", got, want)
	}

	// Sending a stale telegram block in PUT /api/settings must also be ignored.
	st.Telegram = &vault.TelegramSettings{ChatID: -999, OwnerID: 1, Approvals: false}
	if code := e.api(t, "PUT", "/api/settings", st, nil); code != 200 {
		t.Fatalf("PUT /api/settings (stale telegram): %d", code)
	}
	if code := e.api(t, "GET", "/api/telegram", nil, &got); code != 200 || got != want {
		t.Fatalf("PUT /api/settings overwrote telegram: %+v, want %+v", got, want)
	}

	// Turn off.
	if code := e.api(t, "PUT", "/api/telegram", vault.TelegramSettings{}, nil); code != 200 {
		t.Fatalf("PUT /api/telegram off: %d", code)
	}
	if code := e.api(t, "GET", "/api/telegram", nil, &got); code != 200 || got != (vault.TelegramSettings{}) {
		t.Fatalf("GET /api/telegram after off = %d %+v, want zero", code, got)
	}
}

func TestTelegramDetectAPI(t *testing.T) {
	e := setup(t)

	// Missing telegram/bot secret returns 400 with a clear error.
	var errResp map[string]string
	if code := e.api(t, "POST", "/api/telegram/detect", nil, &errResp); code != 400 {
		t.Fatalf("POST /api/telegram/detect without secret: got %d, want 400", code)
	}
	if !strings.Contains(errResp["error"], "telegram/bot") {
		t.Fatalf("unexpected error: %q", errResp["error"])
	}

	tgAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		switch method {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":42,"is_bot":true,"first_name":"OpsBot","username":"ops_bot"}}`)
		case "getUpdates":
			fmt.Fprint(w, `{"ok":true,"result":[{"update_id":1,"message":{"message_id":7,"date":1700000100,"text":"/start","chat":{"id":-100500,"type":"supergroup","title":"Alerts"},"from":{"id":77,"is_bot":false,"first_name":"Ruslan","username":"trueruslan"}}}]}`)
		default:
			http.Error(w, "unknown method", 404)
		}
	}))
	defer tgAPI.Close()
	e.d.Control.T.BaseURL = tgAPI.URL

	if code := e.api(t, "PUT", "/api/secrets/telegram/bot", map[string]string{"value": "123:test-token", "note": "bot"}, nil); code != 200 {
		t.Fatalf("PUT /api/secrets/telegram/bot: %d", code)
	}

	var res builtin.DetectResult
	if code := e.api(t, "POST", "/api/telegram/detect", nil, &res); code != 200 {
		t.Fatalf("POST /api/telegram/detect: %d", code)
	}
	if res.Bot.Username != "ops_bot" || len(res.Candidates) != 1 {
		t.Fatalf("detect result = %+v", res)
	}
	if res.Candidates[0].ChatID != -100500 || res.Candidates[0].OwnerID != 77 || res.Candidates[0].ChatTitle != "Alerts" {
		t.Fatalf("candidate = %+v", res.Candidates[0])
	}
}

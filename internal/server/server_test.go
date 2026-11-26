package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func TestWriteToolWaitsForApproval(t *testing.T) {
	e := setup(t)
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

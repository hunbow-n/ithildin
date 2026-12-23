package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// sessionServer is a stateful Streamable HTTP MCP server whose SDK handler can
// be replaced, as if the server restarted and forgot its sessions.
type sessionServer struct {
	handler atomic.Pointer[mcp.StreamableHTTPHandler]
	effects atomic.Int32 // create_item executions
	calls   atomic.Int32 // tools/call POSTs that reached the server
}

// newSessionServer starts the server; hook sees every request first
// (call reports a tools/call POST) and returns true if it answered it.
func newSessionServer(t *testing.T, hook func(w http.ResponseWriter, r *http.Request, call bool) bool) (*sessionServer, string) {
	t.Helper()
	s := &sessionServer{}
	s.restart()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := false
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if call = bytes.Contains(body, []byte(`"method":"tools/call"`)); call {
				s.calls.Add(1)
			}
		}
		if hook != nil && hook(w, r, call) {
			return
		}
		s.handler.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return s, ts.URL
}

func (s *sessionServer) restart() {
	srv := mcp.NewServer(&mcp.Implementation{Name: "stateful", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "create_item"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		s.effects.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "created"}}}, nil, nil
	})
	s.handler.Store(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
}

func newSessionHub(t *testing.T, url string) (*Hub, *Audit, vault.Agent) {
	t.Helper()
	h, audit, agent := newSafetyHub(t, vault.Server{Name: "svc", Kind: "http", URL: url, Enabled: true})
	if st := upstreamState(h, "svc"); st != "ready" {
		t.Fatalf("upstream state = %q, want ready", st)
	}
	return h, audit, agent
}

func upstreamState(h *Hub, name string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if u := h.ups[name]; u != nil {
		return u.State
	}
	return ""
}

func upstreamSession(h *Hub, name string) *mcp.ClientSession {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ups[name].session
}

func checkLastToolOutcome(t *testing.T, audit *Audit, want string) {
	t.Helper()
	events := audit.Recent(10)
	if len(events) == 0 || events[0].Kind != "tool" || events[0].Outcome != want {
		t.Fatalf("latest audit event = %+v, want tool/%s", events, want)
	}
}

func TestStaleHTTPSessionReconnectsAndSendsWriteOnce(t *testing.T) {
	s, url := newSessionServer(t, nil)
	h, audit, agent := newSessionHub(t, url)
	old := upstreamSession(h, "svc")

	s.restart() // the old Mcp-Session-Id now gets 404 from the SDK handler

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	if res.IsError || resultText(res) != "created" {
		t.Fatalf("call after session loss: isError=%v text=%q", res.IsError, resultText(res))
	}
	if got := s.effects.Load(); got != 1 {
		t.Fatalf("effects = %d, want 1", got)
	}
	if got := s.calls.Load(); got != 2 {
		t.Fatalf("tools/call POSTs = %d, want 2 (rejected + resent)", got)
	}
	if upstreamSession(h, "svc") == old {
		t.Fatal("upstream kept the dead session")
	}
	checkLastToolOutcome(t, audit, "ok")
}

func TestStaleHTTPSessionAgainIsNotSentAndNotLooped(t *testing.T) {
	s, url := newSessionServer(t, func(w http.ResponseWriter, r *http.Request, call bool) bool {
		if call {
			http.NotFound(w, r) // every session is "gone" for tools/call
			return true
		}
		return false
	})
	h, audit, agent := newSessionHub(t, url)

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	txt := resultText(res)
	if !res.IsError || !strings.Contains(txt, "was not sent") || strings.Contains(txt, "outcome unknown") {
		t.Fatalf("result: isError=%v text=%q, want a not-sent error", res.IsError, txt)
	}
	if got := s.effects.Load(); got != 0 {
		t.Fatalf("effects = %d, want 0", got)
	}
	if got := s.calls.Load(); got != 2 {
		t.Fatalf("tools/call POSTs = %d, want 2 (one resend, no loop)", got)
	}
	checkLastToolOutcome(t, audit, "error")
}

func TestStaleHTTPSessionReconnectFailureIsNotSent(t *testing.T) {
	var down atomic.Bool
	s, url := newSessionServer(t, func(w http.ResponseWriter, r *http.Request, call bool) bool {
		if call {
			down.Store(true)
			http.NotFound(w, r)
			return true
		}
		if down.Load() {
			http.Error(w, "down", http.StatusBadRequest)
			return true
		}
		return false
	})
	h, audit, agent := newSessionHub(t, url)

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	txt := resultText(res)
	if !res.IsError || !strings.Contains(txt, "reconnecting failed") || strings.Contains(txt, "outcome unknown") {
		t.Fatalf("result: isError=%v text=%q, want a not-sent error", res.IsError, txt)
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("tools/call POSTs = %d, want 1", got)
	}
	checkLastToolOutcome(t, audit, "error")
}

func TestJSONRPCNotFoundKeepsSession(t *testing.T) {
	s, url := newSessionServer(t, func(w http.ResponseWriter, r *http.Request, call bool) bool {
		if !call {
			return false
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32601,"message":"no such method"}}`))
		return true
	})
	h, audit, agent := newSessionHub(t, url)
	old := upstreamSession(h, "svc")

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	txt := resultText(res)
	if !res.IsError || strings.Contains(txt, "outcome unknown") || strings.Contains(txt, "was not sent") {
		t.Fatalf("result: isError=%v text=%q, want a confirmed JSON-RPC error", res.IsError, txt)
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("tools/call POSTs = %d, want 1", got)
	}
	if upstreamSession(h, "svc") != old {
		t.Fatal("JSON-RPC 404 replaced the session")
	}
	checkLastToolOutcome(t, audit, "error")
}

func TestSessionLostOnSSEResumeIsNotResent(t *testing.T) {
	s, url := newSessionServer(t, func(w http.ResponseWriter, r *http.Request, call bool) bool {
		switch {
		case call:
			// The server takes the call, then drops the stream before answering.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "id: 1\nretry: 10\n\n")
			return true
		case r.Method == http.MethodGet && r.Header.Get("Last-Event-ID") != "":
			http.NotFound(w, r) // the resume finds the session gone
			return true
		}
		return false
	})
	h, audit, agent := newSessionHub(t, url)

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	if txt := resultText(res); !res.IsError || !strings.Contains(txt, "outcome unknown") {
		t.Fatalf("result: isError=%v text=%q, want outcome unknown", res.IsError, txt)
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("tools/call POSTs = %d, want 1 (a delivered write must not be resent)", got)
	}
	checkLastToolOutcome(t, audit, "unknown")
}

func TestCloseDuringBackgroundReconnectClosesLateSession(t *testing.T) {
	var (
		srv      atomic.Pointer[sessionServer]
		inits    atomic.Int32
		lateID   atomic.Value // string
		deleted  sync.Map     // Mcp-Session-Id of every DELETE
		arrived  = make(chan struct{})
		release  = make(chan struct{})
		initBody = []byte(`"method":"initialize"`)
	)
	s, url := newSessionServer(t, func(w http.ResponseWriter, r *http.Request, call bool) bool {
		switch {
		case call:
			http.NotFound(w, r) // every session is "gone": the second 404 starts reconnectAsync
			return true
		case r.Method == http.MethodDelete:
			deleted.Store(r.Header.Get("Mcp-Session-Id"), true)
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			// The third initialize is reconnectAsync's: hold it until Close.
			if bytes.Contains(body, initBody) && inits.Add(1) == 3 {
				close(arrived)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
				srv.Load().handler.Load().ServeHTTP(w, r)
				lateID.Store(w.Header().Get("Mcp-Session-Id"))
				return true
			}
		}
		return false
	})
	srv.Store(s)
	h, _, agent := newSessionHub(t, url)

	res := callViaMCP(t, context.Background(), h, agent, ToolName("svc", "create_item"), map[string]any{})
	if !res.IsError || !strings.Contains(resultText(res), "was not sent") {
		t.Fatalf("result: isError=%v text=%q, want a not-sent error", res.IsError, resultText(res))
	}
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("background reconnect did not start")
	}
	h.Close()
	close(release)

	closed := func() bool {
		id, _ := lateID.Load().(string)
		_, ok := deleted.Load(id)
		return id != "" && ok
	}
	waitWhile(context.Background(), time.Now().Add(5*time.Second), func() bool { return !closed() })
	if !closed() {
		t.Fatal("the session connected after Close was left open")
	}
	if st := upstreamState(h, "svc"); st != "" {
		t.Fatalf("upstream state after Close = %q, want none", st)
	}
}

func TestSyncAfterCloseConnectsNothing(t *testing.T) {
	_, url := newSessionServer(t, nil)
	h, _, _ := newSessionHub(t, url)
	h.Close()
	h.Sync(context.Background())
	if st := upstreamState(h, "svc"); st != "" {
		t.Fatalf("upstream state after Close and Sync = %q, want none", st)
	}
}

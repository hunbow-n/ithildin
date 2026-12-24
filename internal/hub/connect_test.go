package hub

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func appendEffect(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}

// With ITHIL_TEST_STDIO_SERVER set, the test binary is a stdio MCP server
// used by hub tests without making real external calls.
func TestMain(m *testing.M) {
	mode := os.Getenv("ITHIL_TEST_STDIO_SERVER")
	if mode == "" {
		os.Exit(m.Run())
	}
	effectFile := os.Getenv("ITHIL_TEST_EFFECT_FILE")
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-stdio", Version: "1"}, nil)
	switch mode {
	case "1":
		mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
			Text string `json:"text"`
		}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
		})
	case "slow":
		mcp.AddTool(srv, &mcp.Tool{Name: "wait"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
			return &mcp.CallToolResult{}, nil, nil
		})
	case "safety":
		type arg struct {
			Payload string `json:"payload,omitempty"`
		}
		mcp.AddTool(srv, &mcp.Tool{Name: "create_item"}, func(_ context.Context, _ *mcp.CallToolRequest, in arg) (*mcp.CallToolResult, any, error) {
			appendEffect(effectFile, "create_item")
			if os.Getenv("ITHIL_TEST_DROP") == "1" {
				os.Exit(1)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "created"}}}, nil, nil
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "mystery_op", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, _ *mcp.CallToolRequest, in arg) (*mcp.CallToolResult, any, error) {
			appendEffect(effectFile, "mystery_op")
			if os.Getenv("ITHIL_TEST_DROP") == "1" {
				os.Exit(1)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil, nil
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "list_items"}, func(_ context.Context, _ *mcp.CallToolRequest, in arg) (*mcp.CallToolResult, any, error) {
			b, _ := os.ReadFile(effectFile)
			appendEffect(effectFile, "list_items")
			if os.Getenv("ITHIL_TEST_DROP_ONCE") == "1" && len(b) == 0 {
				os.Exit(1)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "items-ok"}}}, nil, nil
		})
		mcp.AddTool(srv, &mcp.Tool{Name: "rpc_fail"}, func(_ context.Context, _ *mcp.CallToolRequest, in arg) (*mcp.CallToolResult, any, error) {
			appendEffect(effectFile, "rpc_fail")
			return nil, nil, &jsonrpc.Error{Code: -32602, Message: "invalid params at https://example.test/v1?api_key=TOPSECRET"}
		})
	}
	if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestStdioServerConnectsAndAnswers(t *testing.T) {
	hb := newTestHub(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, stop, tools, err := hb.connect(ctx, vault.Server{Name: "echo", Kind: "stdio", Command: os.Args[0],
		Env: map[string]string{"ITHIL_TEST_STDIO_SERVER": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	defer sess.Close()
	if len(tools) != 1 || tools[0].Name != "echo" {
		t.Fatalf("tools = %v", tools)
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 || res.Content[0].(*mcp.TextContent).Text != "hi" {
		t.Fatalf("result = %+v", res)
	}
}

// An HTTP server that goes silent at any step after it accepted the
// connection, and on the DELETE that closes the session, must not hold
// connect past its deadline. The session left closing in the background
// must still give up on that DELETE within go-sdk's 5s timeout.
func TestConnectReturnsWhenServerGoesSilent(t *testing.T) {
	for _, step := range []string{"notifications/initialized", "tools/list"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel() // each subtest waits out the 5s DELETE timeout
			srv := mcp.NewServer(&mcp.Implementation{Name: "silent", Version: "1"}, nil)
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
			block := make(chan struct{})
			deleteDropped := make(chan struct{}, 1)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(b))
				if r.Method == http.MethodDelete {
					select {
					case <-r.Context().Done():
						select {
						case deleteDropped <- struct{}{}:
						default:
						}
						return
					case <-block:
					}
				} else if bytes.Contains(b, []byte(`"`+step+`"`)) {
					<-block
				}
				h.ServeHTTP(w, r)
			}))
			defer up.Close()
			defer close(block)

			hb := newTestHub(t)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, _, err := hb.connect(ctx, vault.Server{Name: "silent", Kind: "http", URL: up.URL})
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("a silent server connected")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("connect hung past its deadline")
			}
			select {
			case <-deleteDropped:
			case <-time.After(8 * time.Second):
				t.Fatal("the background Close kept its DELETE past go-sdk's 5s timeout")
			}
		})
	}
}

// An HTTP MCP server that answers POST (initialize, notifications/initialized,
// tools/list, tools/call) but holds GET without flushing response headers must
// still connect cleanly and reach "ready".
func TestHTTPServerConnectsWhenGETHoldsHeaders(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "hold-get", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Text string `json:"text"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)

	block := make(chan struct{})
	var getSeen atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getSeen.Store(true)
			<-block
			return
		}
		h.ServeHTTP(w, r)
	}))
	// Cleanup runs LIFO: hub closes first (sending DELETE while up is live),
	// then block unblocks any hanging GET, then up closes.
	t.Cleanup(up.Close)
	t.Cleanup(func() { close(block) })

	hb := newTestHub(t)
	if err := hb.Store.Update(func(st *vault.State) error {
		st.Servers = append(st.Servers, vault.Server{
			Name:    "hold-get",
			Kind:    "http",
			URL:     up.URL,
			Enabled: true,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hb.Sync(ctx)

	var got *Upstream
	for _, u := range hb.Status() {
		if u.Name == "hold-get" {
			u := u
			got = &u
			break
		}
	}
	if got == nil {
		t.Fatal("server hold-get missing from status")
	}
	if got.State != "ready" {
		t.Fatalf("state = %q (error: %q), want ready", got.State, got.Error)
	}
	if got.Tools != 1 || len(got.ToolNames) != 1 || got.ToolNames[0] != "echo" {
		t.Fatalf("tools = %d %v, want [echo]", got.Tools, got.ToolNames)
	}
	if getSeen.Load() {
		t.Fatal("unexpected standalone SSE GET request was sent")
	}

	hb.mu.RLock()
	sess := hb.ups["hold-get"].session
	hb.mu.RUnlock()
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError || len(res.Content) != 1 || res.Content[0].(*mcp.TextContent).Text != "hi" {
		t.Fatalf("result = %+v", res)
	}
}

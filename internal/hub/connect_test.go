package hub

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// With ITHIL_TEST_STDIO_SERVER set, the test binary is a stdio MCP server
// with one "echo" tool.
func TestMain(m *testing.M) {
	if os.Getenv("ITHIL_TEST_STDIO_SERVER") == "" {
		os.Exit(m.Run())
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "echo", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Text string `json:"text"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
	})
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
// connect past its deadline.
func TestConnectReturnsWhenServerGoesSilent(t *testing.T) {
	for _, step := range []string{"notifications/initialized", "GET", "tools/list"} {
		t.Run(step, func(t *testing.T) {
			srv := mcp.NewServer(&mcp.Implementation{Name: "silent", Version: "1"}, nil)
			h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
			block := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(b))
				if r.Method == step || r.Method == http.MethodDelete || bytes.Contains(b, []byte(`"`+step+`"`)) {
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
		})
	}
}

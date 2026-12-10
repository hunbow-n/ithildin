package hub

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// An HTTP server that answers initialize but then goes silent, also on the
// DELETE that closes the session, must not hold connect past its deadline.
func TestConnectReturnsWhenServerGoesSilent(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "silent", Version: "1"}, nil)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	block := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		if bytes.Contains(b, []byte(`"tools/list"`)) || r.Method == http.MethodDelete {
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
			t.Fatal("a server that never listed its tools connected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connect hung past its deadline")
	}
}

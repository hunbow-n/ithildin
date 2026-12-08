package main

import (
	"slices"
	"testing"
)

func TestOAuthServerMatchesRegisteredRedirect(t *testing.T) {
	srv, err := oauthServer("asana", "https://mcp.asana.com/v2/mcp", "http://localhost:8765/callback", "asana/oauth-client")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-y", "mcp-remote", "https://mcp.asana.com/v2/mcp", "8765",
		"--host", "localhost", "--callback-path", "/callback",
		"--static-oauth-client-info", "ref:asana/oauth-client"}
	if srv.Kind != "stdio" || !srv.Enabled || !slices.Equal(srv.Args, want) {
		t.Fatalf("%+v", srv)
	}
	for _, bad := range []string{"localhost:8765/callback", "https://localhost:8765/callback", "http://localhost/callback", "http://localhost:8765/callback?x=1"} {
		if _, err := oauthServer("asana", "https://x", bad, "r"); err == nil {
			t.Errorf("accepted redirect %q", bad)
		}
	}
}

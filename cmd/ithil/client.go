package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/server"
	"github.com/hunbow-n/ithildin/internal/vault"
)

type client struct {
	base, token string
	http        *http.Client
}

func listenAddr() string {
	if b, err := os.ReadFile(server.InfoPath(vault.Dir())); err == nil {
		var info server.Info
		if json.Unmarshal(b, &info) == nil && info.Listen != "" {
			return info.Listen
		}
	}
	return "127.0.0.1:47390"
}

func newClient() (*client, error) {
	tok, err := os.ReadFile(server.AdminTokenPath(vault.Dir()))
	if err != nil {
		return nil, errors.New("the daemon has not run yet: start it with `ithil serve` or `ithil install`")
	}
	return &client{base: "http://" + listenAddr(), token: strings.TrimSpace(string(tok)), http: &http.Client{Timeout: 60 * time.Second}}, nil
}

func (c *client) do(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fmt.Errorf("the daemon at %s did not answer %s %s in %s", c.base, method, path, c.http.Timeout)
		}
		return fmt.Errorf("daemon not reachable at %s: start it with `ithil serve` or `ithil install`", c.base)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return errors.New(e.Error)
		}
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func mustClient() *client {
	c, err := newClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ithil:", err)
		os.Exit(1)
	}
	return c
}

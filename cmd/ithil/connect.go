package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/tailscale/hujson"
)

func lookPath(cmd string) (string, error) {
	if filepath.IsAbs(cmd) {
		return cmd, nil
	}
	return exec.LookPath(cmd)
}

func mcpURL() string { return "http://" + listenAddr() + "/mcp" }

// replaceAgent revokes an agent with the same name, then creates it again.
func replaceAgent(c *client, name string, scopes []string, ttl time.Duration) (agentResp, error) {
	_ = c.do("DELETE", "/api/agents/"+name, nil, nil)
	return addAgent(c, name, scopes, nil, nil, ttl)
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, args[0], err, strings.TrimSpace(out.String()))
	}
	return nil
}

type integration struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Installed   bool   `json:"installed"`
	Enabled     bool   `json:"enabled"`
	MCP         bool   `json:"mcp"`
	Masking     bool   `json:"masking"`
	CanMask     bool   `json:"can_mask"`
	MaskingNote string `json:"masking_note"`
	Archive     bool   `json:"archive"`
	Error       string `json:"error"`
}

func mark(b bool) string {
	if b {
		return "yes"
	}
	return "—"
}

// cmdConnect turns an agent on: MCP, masking where possible, archive.
func cmdConnect(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ithil connect claude|codex|qwen|opencode|dsh|antigravity|cursor   (ithil agents to see all)")
	}
	var it integration
	err := mustClient().do("POST", "/api/integrations/"+args[0], map[string]bool{"enabled": true}, &it)
	if err != nil {
		return err
	}
	fmt.Printf("%s is on: MCP %s, masking %s, archive %s.\n", it.Title, mark(it.MCP), mark(it.Masking), mark(it.Archive))
	if !it.CanMask && it.MaskingNote != "" {
		fmt.Println("Note:", it.MaskingNote)
	}
	fmt.Println("Start a new session of the agent to pick it up.")
	return nil
}

func cmdDisconnect(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ithil disconnect claude|codex|qwen|opencode|dsh|antigravity|cursor")
	}
	var it integration
	if err := mustClient().do("POST", "/api/integrations/"+args[0], map[string]bool{"enabled": false}, &it); err != nil {
		return err
	}
	fmt.Printf("%s is off: Ithildin entries removed from its config.\n", it.Title)
	return nil
}

func cmdAgents() error {
	var list []integration
	if err := mustClient().do("GET", "/api/integrations", nil, &list); err != nil {
		return err
	}
	w := table()
	fmt.Fprintln(w, "AGENT\tINSTALLED\tON\tMCP\tMASKING\tARCHIVE\tNOTE")
	for _, it := range list {
		note := it.Error
		if note == "" && !it.CanMask {
			note = it.MaskingNote
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", it.Name, mark(it.Installed), mark(it.Enabled), mark(it.MCP), mark(it.Masking), mark(it.Archive), note)
	}
	return w.Flush()
}

// cmdRun starts an agent with ANTHROPIC_BASE_URL pointing at the masking
// proxy, using a short-lived proxy-only token revoked on exit.
func cmdRun(args []string) error {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New("usage: ithil run [--] COMMAND [ARGS...]")
	}
	if base := filepath.Base(args[0]); base != "claude" {
		fmt.Fprintf(os.Stderr, "ithil: warning: only the Anthropic Messages API is masked; %s may use another API and then its model traffic is not masked.\n", base)
	}
	c := mustClient()
	name := fmt.Sprintf("run-%s-%d", filepath.Base(args[0]), os.Getpid())
	r, err := addAgent(c, name, []string{"proxy"}, nil, nil, 24*time.Hour)
	if err != nil {
		return err
	}
	defer func() { _ = c.do("DELETE", "/api/agents/"+r.Agent.ID, nil, nil) }()
	path, err := lookPath(args[0])
	if err != nil {
		return err
	}
	cmd := exec.Command(path, args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "ANTHROPIC_BASE_URL=http://"+listenAddr()+"/anthropic/"+r.Token)
	signal.Ignore(syscall.SIGINT, syscall.SIGQUIT)
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		_ = c.do("DELETE", "/api/agents/"+r.Agent.ID, nil, nil)
		os.Exit(ee.ExitCode())
	}
	return err
}

// --- import from Claude Code -----------------------------------------------------

var bearerArg = regexp.MustCompile(`(?i)^authorization:\s*bearer\s+\S+`)

// importServer is one MCP server in an agent's config, in Claude Code's shape.
type importServer struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	OAuth   struct {
		ClientID     string `json:"clientId"`
		CallbackPort int    `json:"callbackPort"`
	} `json:"oauth"`
	Disabled bool `json:"-"`
}

func cmdImport(args []string) error {
	apply := slices.Contains(args, "--apply")
	home, _ := os.UserHomeDir()
	var servers map[string]importServer
	var from string
	var err error
	switch {
	case len(args) > 0 && args[0] == "claude":
		from = "Claude Code"
		servers, err = claudeServers(home)
	case len(args) > 0 && args[0] == "opencode":
		from = "OpenCode"
		servers, err = opencodeServers(home)
	case len(args) > 0 && args[0] == "dsh":
		from = "DeepSeek Harness"
		servers, err = dshServers(home)
	case len(args) > 0 && args[0] == "antigravity":
		from = "Antigravity"
		servers, err = antigravityServers(home)
	default:
		return errors.New("usage: ithil import claude|opencode|dsh|antigravity [--apply]")
	}
	if err != nil {
		return err
	}
	c := mustClient()
	names := make([]string, 0, len(servers))
	for n := range servers {
		names = append(names, n)
	}
	sort.Strings(names)
	type secret struct{ name, value string }
	for _, n := range names {
		s := servers[n]
		if n == "ithildin" || !vault.ValidName(n) {
			continue
		}
		var secrets []secret
		srv := serverJSON{Name: n, Enabled: !s.Disabled, Note: "Imported from " + from}
		switch {
		case s.Command != "":
			srv.Kind = "stdio"
			srv.Command = s.Command
			if p, err := lookPath(s.Command); err == nil {
				srv.Command = p
			}
			for _, a := range s.Args {
				if bearerArg.MatchString(a) {
					name := n + "/authorization"
					secrets = append(secrets, secret{name, a})
					a = "ref:" + name
				}
				srv.Args = append(srv.Args, a)
			}
			if len(s.Env) > 0 {
				srv.Env = map[string]string{}
				for k, v := range s.Env {
					name := n + "/" + strings.ToLower(k)
					secrets = append(secrets, secret{name, v})
					srv.Env[k] = "ref:" + name
				}
			}
		case s.URL != "":
			srv.Kind = "http"
			srv.URL = s.URL
			if len(s.Headers) > 0 {
				srv.Headers = map[string]string{}
				for k, v := range s.Headers {
					name := n + "/" + strings.ToLower(k)
					secrets = append(secrets, secret{name, v})
					srv.Headers[k] = "ref:" + name
				}
			} else if s.OAuth.ClientID != "" && s.OAuth.CallbackPort > 0 {
				// A pre-registered OAuth client (servers without dynamic
				// registration). Claude Code keeps its secret in the
				// Keychain, so only the client id comes over; Claude Code
				// redirects to http://localhost:PORT/callback.
				ref := n + "/oauth-client"
				redirect := fmt.Sprintf("http://localhost:%d/callback", s.OAuth.CallbackPort)
				o, err := oauthServer(n, s.URL, redirect, ref)
				if err != nil {
					return err
				}
				info, _ := json.Marshal(oauthClientInfo{ClientID: s.OAuth.ClientID})
				secrets = append(secrets, secret{ref, string(info)})
				o.Enabled = false
				o.Note = "Imported from " + from + " with OAuth client " + s.OAuth.ClientID + ". If the app has a client secret, save " +
					`{"client_id":"…","client_secret":"…"} with ithil secret set ` + ref + ", then enable."
				srv = o
			} else if needsOAuth(s.URL) {
				// OAuth servers sign in through mcp-remote, which opens a
				// browser once. Imported disabled so nothing pops up.
				srv.Kind, srv.URL = "stdio", ""
				srv.Command = "npx"
				if p, err := lookPath("npx"); err == nil {
					srv.Command = p
				}
				srv.Args = []string{"-y", "mcp-remote", s.URL}
				srv.Enabled = false
				srv.Note = "Imported from " + from + ". Uses OAuth: enable it to sign in once in the browser through mcp-remote."
			}
		default:
			continue
		}
		state := "enabled"
		switch {
		case s.Disabled:
			state = "disabled"
		case !srv.Enabled:
			state = "disabled (OAuth)"
		}
		var secretNames []string
		for _, s := range secrets {
			secretNames = append(secretNames, s.name)
		}
		fmt.Printf("%-22s %-6s %-17s secrets: %s\n", n, srv.Kind, state, strings.Join(secretNames, ", "))
		if !apply {
			continue
		}
		for _, s := range secrets {
			if err := c.do("PUT", "/api/secrets/"+s.name, map[string]string{"value": s.value, "note": "Imported from " + from + " (" + n + ")"}, nil); err != nil {
				return err
			}
		}
		if err := c.do("POST", "/api/servers", srv, nil); err != nil {
			return fmt.Errorf("%s: %v", n, err)
		}
	}
	if !apply {
		fmt.Printf("\nDry run. Run `ithil import %s --apply` to copy these servers and keys into Ithildin.\n", args[0])
		fmt.Printf("%s's own config is not changed.\n", from)
	} else {
		fmt.Printf("\nImported. %s's config was not changed; connect it with `ithil connect %s`.\n", from, args[0])
	}
	return nil
}

func claudeServers(home string) (map[string]importServer, error) {
	raw, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return nil, err
	}
	var cfg struct {
		MCPServers map[string]importServer `json:"mcpServers"`
	}
	return cfg.MCPServers, json.Unmarshal(raw, &cfg)
}

// dshServers reads the MCP servers of every DeepSeek Harness patch layer.
// Values dsh computes at runtime (!!js, ${credential:...}) cannot be copied,
// so those servers are left out with a note.
func dshServers(home string) (map[string]importServer, error) {
	found, err := agents.DSHServers(home)
	if err != nil {
		return nil, err
	}
	out := map[string]importServer{}
	for n, s := range found {
		if s.Unresolved {
			fmt.Printf("%-22s skipped: uses !!js or ${credential:...}; add it with ithil server add-stdio/add-http\n", n)
			continue
		}
		out[n] = importServer{Command: s.Command, Args: s.Args, Env: s.Env, URL: s.URL, Headers: s.Headers, Disabled: s.Disabled}
	}
	return out, nil
}

// opencodeServers reads ~/.config/opencode/opencode.json and .jsonc: 2.x
// keeps servers in mcp.servers, 1.x in mcp.<name>.
func opencodeServers(home string) (map[string]importServer, error) {
	type ocServer struct {
		Type        string            `json:"type"`
		Command     []string          `json:"command"`
		Environment map[string]string `json:"environment"`
		URL         string            `json:"url"`
		Headers     map[string]string `json:"headers"`
		Enabled     *bool             `json:"enabled"`
	}
	out := map[string]importServer{}
	found := false
	for _, name := range []string{"opencode.jsonc", "opencode.json"} { // OpenCode merges both
		raw, err := os.ReadFile(filepath.Join(home, ".config", "opencode", name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = true
		if raw, err = hujson.Standardize(raw); err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		var cfg struct {
			MCP map[string]json.RawMessage `json:"mcp"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("%s: %v", name, err)
		}
		entries := map[string]json.RawMessage{}
		for n, v := range cfg.MCP {
			if n == "servers" {
				_ = json.Unmarshal(v, &entries)
			} else if _, ok := entries[n]; !ok {
				entries[n] = v
			}
		}
		for n, v := range entries {
			var s ocServer
			if json.Unmarshal(v, &s) != nil || (s.Type != "local" && s.Type != "remote") {
				continue
			}
			is := importServer{Env: s.Environment, URL: s.URL, Headers: s.Headers, Disabled: s.Enabled != nil && !*s.Enabled}
			if s.Type == "local" && len(s.Command) > 0 {
				is.Command, is.Args = s.Command[0], s.Command[1:]
			}
			out[n] = is
		}
	}
	if !found {
		return nil, errors.New("no OpenCode config in ~/.config/opencode")
	}
	return out, nil
}

// antigravityServers reads Antigravity's global MCP config
// (~/.gemini/config/mcp_config.json) and the legacy path
// (~/.gemini/antigravity/mcp_config.json), with the newer path winning.
func antigravityServers(home string) (map[string]importServer, error) {
	type agyServer struct {
		Command   string            `json:"command"`
		Args      []string          `json:"args"`
		Env       map[string]string `json:"env"`
		ServerURL string            `json:"serverUrl"`
		URL       string            `json:"url"`
		Headers   map[string]string `json:"headers"`
		Disabled  bool              `json:"disabled"`
	}
	out := map[string]importServer{}
	found := false
	paths := []string{
		filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"),
		filepath.Join(home, ".gemini", "config", "mcp_config.json"),
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = true
		var cfg struct {
			MCPServers map[string]agyServer `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("%s: %v", p, err)
		}
		for n, s := range cfg.MCPServers {
			u := s.ServerURL
			if u == "" {
				u = s.URL
			}
			out[n] = importServer{
				Command:  s.Command,
				Args:     s.Args,
				Env:      s.Env,
				URL:      u,
				Headers:  s.Headers,
				Disabled: s.Disabled,
			}
		}
	}
	if !found {
		return nil, errors.New("no Antigravity config in ~/.gemini/config/mcp_config.json or ~/.gemini/antigravity/mcp_config.json")
	}
	return out, nil
}

// needsOAuth probes an MCP URL without credentials: 401 means OAuth.
func needsOAuth(url string) bool {
	if strings.HasPrefix(url, "http://127.0.0.1") || strings.HasPrefix(url, "http://localhost") {
		return false
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"ithildin-probe","version":"0"}}}`
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 401 || resp.StatusCode == 403
}

// --- launchd ---------------------------------------------------------------

const label = "dev.ithildin.daemon"

func plistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

// checkLaunchdHome refuses to touch the launchd job from a separate
// ITHIL_HOME: the label and plist are shared, so a demo daemon would
// replace the user's real one.
func checkLaunchdHome() error {
	if d := vault.Dir(); filepath.Clean(d) != filepath.Clean(vault.DefaultDir()) {
		return fmt.Errorf("ITHIL_HOME=%s is not the standard vault; the login item serves only %s. Run this daemon with `ithil serve` instead", d, vault.DefaultDir())
	}
	return nil
}

func cmdInstall() error {
	if err := checkLaunchdHome(); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	self, _ = filepath.EvalSymlinks(self)
	binDir := filepath.Join(vault.Dir(), "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(binDir, "ithil")
	if self != dst {
		data, err := os.ReadFile(self)
		if err != nil {
			return err
		}
		tmp := dst + ".new"
		if err := os.WriteFile(tmp, data, 0o755); err != nil {
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
	}
	logDir := filepath.Join(vault.Dir(), "logs")
	_ = os.MkdirAll(logDir, 0o700)
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>serve</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Interactive</string>
  <key>StandardErrorPath</key><string>%s</string>
  <key>StandardOutPath</key><string>%s</string>
</dict>
</plist>
`, label, dst, filepath.Join(logDir, "daemon.log"), filepath.Join(logDir, "daemon.log"))
	_ = os.MkdirAll(filepath.Dir(plistPath()), 0o755)
	if err := os.WriteFile(plistPath(), []byte(plist), 0o644); err != nil {
		return err
	}
	uid := fmt.Sprint(os.Getuid())
	_ = exec.Command("launchctl", "bootout", "gui/"+uid+"/"+label).Run()
	// bootout returns before the job is gone; bootstrap then fails with
	// "Input/output error" for a moment. Retry briefly.
	for i := 0; i < 20; i++ {
		if err = run("launchctl", "bootstrap", "gui/"+uid, plistPath()); err == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil {
		return err
	}
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			link := filepath.Join(d, "ithil")
			if cur, err := os.Readlink(link); err == nil && cur == dst {
				break
			}
			if _, err := os.Lstat(link); os.IsNotExist(err) {
				if os.Symlink(dst, link) == nil {
					fmt.Println("Linked", link)
				}
			}
			break
		}
	}
	fmt.Printf("Installed %s and started it at login (%s).\n", dst, label)
	return nil
}

func cmdUninstall() error {
	if err := checkLaunchdHome(); err != nil {
		return err
	}
	uid := fmt.Sprint(os.Getuid())
	_ = exec.Command("launchctl", "bootout", "gui/"+uid+"/"+label).Run()
	_ = os.Remove(plistPath())
	fmt.Println("Stopped the daemon and removed the login item. The vault stays in", vault.Dir())
	return nil
}

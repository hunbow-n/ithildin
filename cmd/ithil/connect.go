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
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/hunbow-n/ithildin/internal/vault"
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
	return addAgent(c, name, scopes, ttl)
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

func cmdConnect(args []string) error {
	scopes, ttl, rest, err := parseScopesTTL(args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New("usage: ithil connect claude|codex|cursor|qwen [--scopes a,b] [--ttl 2160h]")
	}
	target := rest[0]
	c := mustClient()
	r, err := replaceAgent(c, target, scopes, ttl)
	if err != nil {
		return err
	}
	url := mcpURL()
	switch target {
	case "claude":
		_ = run("claude", "mcp", "remove", "ithildin", "-s", "user")
		if err := run("claude", "mcp", "add", "--transport", "http", "--scope", "user", "ithildin", url,
			"--header", "Authorization: Bearer "+r.Token); err != nil {
			return err
		}
	case "qwen":
		_ = run("qwen", "mcp", "remove", "ithildin", "--scope", "user")
		if err := run("qwen", "mcp", "add", "--scope", "user", "--transport", "http", "ithildin", url,
			"-H", "Authorization: Bearer "+r.Token); err != nil {
			return err
		}
	case "codex":
		if err := connectCodex(url, r.Token); err != nil {
			return err
		}
	case "cursor":
		if err := connectCursor(url, r.Token); err != nil {
			return err
		}
	default:
		fmt.Printf("Add this MCP server to %s:\n  URL: %s\n  Header: Authorization: Bearer %s\n", target, url, r.Token)
		return nil
	}
	fmt.Printf("Connected %s to Ithildin (%s), scopes %s, expires %s.\n", target, url, strings.Join(r.Agent.Scopes, ","), r.Agent.Expires.Local().Format("2006-01-02"))
	fmt.Println("Start a new agent session to load the tools.")
	if target == "claude" {
		fmt.Println("Masked model traffic: start it as `ithil run claude`.")
	} else {
		fmt.Printf("Model traffic of %s is not masked: Ithildin masks only the Anthropic Messages API for now.\n", target)
	}
	return nil
}

var codexSection = regexp.MustCompile(`(?ms)^\[mcp_servers\.ithildin\]\n.*?(?:\n\[|\z)`)

// connectCodex writes [mcp_servers.ithildin] into ~/.codex/config.toml.
func connectCodex(url, token string) error {
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".codex", "config.toml")
	old, _ := os.ReadFile(p)
	s := string(old)
	section := fmt.Sprintf("[mcp_servers.ithildin]\nurl = %q\nhttp_headers = { Authorization = %q }\n", url, "Bearer "+token)
	if loc := codexSection.FindStringIndex(s); loc != nil {
		end := loc[1]
		if end < len(s) && s[end-1] == '[' {
			end--
		}
		s = s[:loc[0]] + section + "\n" + s[end:]
	} else {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		s += "\n" + section
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if len(old) > 0 {
		_ = os.WriteFile(p+".ithildin.bak", old, 0o600)
	}
	return os.WriteFile(p, []byte(s), 0o600)
}

func connectCursor(url, token string) error {
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".cursor", "mcp.json")
	cfg := map[string]any{}
	if b, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return fmt.Errorf("%s is not valid JSON: %v", p, err)
		}
		_ = os.WriteFile(p+".ithildin.bak", b, 0o600)
	}
	servers, _ := cfg["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["ithildin"] = map[string]any{"url": url, "headers": map[string]string{"Authorization": "Bearer " + token}}
	cfg["mcpServers"] = servers
	b, _ := json.MarshalIndent(cfg, "", "  ")
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	return os.WriteFile(p, b, 0o600)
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
	r, err := addAgent(c, name, []string{"proxy"}, 24*time.Hour)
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

func cmdImport(args []string) error {
	apply := false
	for _, a := range args {
		if a == "--apply" {
			apply = true
		}
	}
	if len(args) == 0 || args[0] != "claude" {
		return errors.New("usage: ithil import claude [--apply]")
	}
	home, _ := os.UserHomeDir()
	raw, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return err
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	c := mustClient()
	names := make([]string, 0, len(cfg.MCPServers))
	for n := range cfg.MCPServers {
		names = append(names, n)
	}
	sort.Strings(names)
	type secret struct{ name, value string }
	for _, n := range names {
		s := cfg.MCPServers[n]
		if n == "ithildin" || !vault.ValidName(n) {
			continue
		}
		var secrets []secret
		srv := serverJSON{Name: n, Enabled: true, Note: "Imported from Claude Code"}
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
				srv.Note = "Imported from Claude Code. Uses OAuth: enable it to sign in once in the browser through mcp-remote."
			}
		default:
			continue
		}
		state := "enabled"
		if !srv.Enabled {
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
			if err := c.do("PUT", "/api/secrets/"+s.name, map[string]string{"value": s.value, "note": "Imported from Claude Code (" + n + ")"}, nil); err != nil {
				return err
			}
		}
		if err := c.do("POST", "/api/servers", srv, nil); err != nil {
			return fmt.Errorf("%s: %v", n, err)
		}
	}
	if !apply {
		fmt.Println("\nDry run. Run `ithil import claude --apply` to copy these servers and keys into Ithildin.")
		fmt.Println("Claude Code's own config is not changed.")
	} else {
		fmt.Println("\nImported. Claude Code's config was not changed; connect it with `ithil connect claude`.")
	}
	return nil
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

func cmdInstall() error {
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
	uid := fmt.Sprint(os.Getuid())
	_ = exec.Command("launchctl", "bootout", "gui/"+uid+"/"+label).Run()
	_ = os.Remove(plistPath())
	fmt.Println("Stopped the daemon and removed the login item. The vault stays in", vault.Dir())
	return nil
}

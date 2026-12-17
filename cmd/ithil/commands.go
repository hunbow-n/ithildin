package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"
)

func table() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0) }

// flagValues pulls repeated "--name value" flags out of args.
func flagValues(args []string, name string) ([]string, []string) {
	var vals, rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == name && i+1 < len(args) {
			vals = append(vals, args[i+1])
			i++
			continue
		}
		if v, ok := strings.CutPrefix(args[i], name+"="); ok {
			vals = append(vals, v)
			continue
		}
		rest = append(rest, args[i])
	}
	return vals, rest
}

func flagValue(args []string, name, def string) (string, []string) {
	v, rest := flagValues(args, name)
	if len(v) == 0 {
		return def, rest
	}
	return v[len(v)-1], rest
}

func kv(list []string) (map[string]string, error) {
	if len(list) == 0 {
		return nil, nil
	}
	m := map[string]string{}
	for _, s := range list {
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			k, v, ok = strings.Cut(s, ":")
		}
		if !ok || k == "" {
			return nil, fmt.Errorf("expected KEY=VALUE, got %q", s)
		}
		m[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return m, nil
}

func readSecretValue(name string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := io.ReadAll(os.Stdin)
		return strings.TrimRight(string(b), "\r\n"), err
	}
	fmt.Fprintf(os.Stderr, "Value for %s (hidden): ", name)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return strings.TrimSpace(string(b)), err
}

// --- status ----------------------------------------------------------------

func cmdStatus() error {
	var st struct {
		Box     map[string]any `json:"box"`
		Servers []struct {
			Name, Kind, State, Error string
			Approval                 string   `json:"approval,omitempty"`
			WriteTools               []string `json:"write_tools,omitempty"`
			ReadTools                []string `json:"read_tools,omitempty"`
			Tools                    int
		} `json:"servers"`
	}
	if err := mustClient().do("GET", "/api/status", nil, &st); err != nil {
		return err
	}
	b := st.Box
	fmt.Printf("Ithildin %v  listening on %v\n", b["version"], b["listen"])
	if tl, ok := b["tunlock"].(map[string]any); ok && tl["installed"] == true {
		verdict := "not verified"
		if tl["mode"] == "protected" && tl["phase"] == "open" && tl["egress_ok"] == true {
			verdict = fmt.Sprintf("protected, exit %v %v", tl["egress_ip"], tl["egress_country"])
		} else if tl["mode"] != "protected" {
			verdict = fmt.Sprint(tl["mode"])
		}
		fmt.Printf("Tunlock   %s (gate: %v)\n", verdict, b["tunlock_gate"])
	} else {
		fmt.Println("Tunlock   not installed")
	}
	if g, _ := b["gate_error"].(string); g != "" {
		if b["tunlock_gate"] == "block" {
			fmt.Printf("          REFUSED: %s\n", g)
		} else {
			fmt.Printf("          WAITING: %s\n", g)
		}
	}
	m, _ := b["mask"].(map[string]any)
	fmt.Printf("Masking   enabled=%v  known values=%v  demask secrets=%v\n", m["enabled"], b["mask_entries"], m["demask_secrets"])
	if au, ok := b["audit"].(map[string]any); ok {
		if aerr, _ := au["last_error"].(string); aerr != "" {
			fmt.Printf("Audit     ERROR: %s\n", aerr)
		}
	}
	fmt.Printf("Vault     %v secrets, %v agents, %v pending approvals\n\n", b["secrets"], b["agents"], b["pending"])
	w := table()
	fmt.Fprintln(w, "SERVER\tKIND\tSTATE\tAPPROVAL\tTOOLS\tNOTE")
	for _, s := range st.Servers {
		note := s.Error
		if len(note) > 70 {
			note = note[:70] + "…"
		}
		approval := formatApproval(s.Kind, s.Approval, s.WriteTools, s.ReadTools)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n", s.Name, s.Kind, s.State, approval, s.Tools, note)
	}
	return w.Flush()
}

func formatApproval(kind, mode string, writeTools, readTools []string) string {
	if kind == "builtin" || mode == "" {
		return "-"
	}
	readSet := map[string]bool{}
	for _, t := range readTools {
		readSet[t] = true
	}
	ask := 0
	for _, t := range writeTools {
		if !readSet[t] {
			ask++
		}
	}
	skip := len(readSet)
	if ask == 0 && skip == 0 {
		return mode
	}
	var ex []string
	if ask > 0 {
		ex = append(ex, fmt.Sprintf("+%d ask", ask))
	}
	if skip > 0 {
		ex = append(ex, fmt.Sprintf("-%d skip", skip))
	}
	return fmt.Sprintf("%s (%s)", mode, strings.Join(ex, ", "))
}

// --- secrets ---------------------------------------------------------------

func cmdSecret(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ithil secret set|ls|rm")
	}
	c := mustClient()
	switch args[0] {
	case "set":
		note, rest := flagValue(args[1:], "--note", "")
		if len(rest) != 1 {
			return errors.New("usage: ithil secret set NAME [--note N]  (value from stdin or prompt)")
		}
		v, err := readSecretValue(rest[0])
		if err != nil {
			return err
		}
		if v == "" {
			return errors.New("empty value")
		}
		if err := c.do("PUT", "/api/secrets/"+rest[0], map[string]string{"value": v, "note": note}, nil); err != nil {
			return err
		}
		fmt.Printf("Saved %s. Use it as ref:%s\n", rest[0], rest[0])
		return nil
	case "ls":
		var list []struct {
			Name, Note string
			Updated    time.Time
			UsedBy     []string `json:"used_by"`
		}
		if err := c.do("GET", "/api/secrets", nil, &list); err != nil {
			return err
		}
		w := table()
		fmt.Fprintln(w, "NAME\tUSED BY\tUPDATED\tNOTE")
		for _, s := range list {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.Name, strings.Join(s.UsedBy, ","), s.Updated.Local().Format("2006-01-02 15:04"), s.Note)
		}
		return w.Flush()
	case "rm":
		if len(args) != 2 {
			return errors.New("usage: ithil secret rm NAME")
		}
		return c.do("DELETE", "/api/secrets/"+args[1], nil, nil)
	}
	return fmt.Errorf("unknown secret command %q", args[0])
}

// --- servers ---------------------------------------------------------------

type serverJSON struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	Command    string            `json:"command,omitempty"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Enabled    bool              `json:"enabled"`
	Draft      bool              `json:"draft,omitempty"`
	Approval   string            `json:"approval,omitempty"`
	WriteTools []string          `json:"write_tools,omitempty"`
	ReadTools  []string          `json:"read_tools,omitempty"`
	Note       string            `json:"note,omitempty"`
	State      string            `json:"state,omitempty"`
	Error      string            `json:"error,omitempty"`
	Tools      int               `json:"tools,omitempty"`
}

type oauthClientInfo struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
}

// oauthServer runs an OAuth-only HTTP server through mcp-remote with a
// pre-registered client, for servers without dynamic client registration
// (Asana v2). The redirect must match one registered in the OAuth app
// exactly; clientRef names a vault secret holding oauthClientInfo JSON.
func oauthServer(name, serverURL, redirect, clientRef string) (serverJSON, error) {
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme != "http" || u.Port() == "" || u.RawQuery != "" || u.Fragment != "" {
		return serverJSON{}, fmt.Errorf("--oauth-redirect must look like http://localhost:PORT/callback, got %q", redirect)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	npx := "npx"
	if p, err := lookPath(npx); err == nil {
		npx = p
	}
	return serverJSON{
		Name: name, Kind: "stdio", Command: npx, Enabled: true,
		Args: []string{"-y", "mcp-remote", serverURL, u.Port(),
			"--host", u.Hostname(), "--callback-path", path,
			"--static-oauth-client-info", "ref:" + clientRef},
		Note: "OAuth through mcp-remote; redirect " + redirect,
	}, nil
}

func cmdServer(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ithil server ls|add-stdio|add-http|approval|confirm|enable|disable|reconnect|rm")
	}
	c := mustClient()
	switch args[0] {
	case "ls":
		var list []serverJSON
		if err := c.do("GET", "/api/servers", nil, &list); err != nil {
			return err
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		w := table()
		fmt.Fprintln(w, "NAME\tKIND\tSTATE\tAPPROVAL\tTOOLS\tTARGET")
		for _, s := range list {
			target := s.URL
			if s.Kind == "stdio" {
				target = strings.TrimSpace(s.Command + " " + strings.Join(s.Args, " "))
			}
			if len(target) > 60 {
				target = target[:60] + "…"
			}
			state := s.State
			if s.Error != "" {
				state += ": " + s.Error
				if len(state) > 50 {
					state = state[:50] + "…"
				}
			}
			approval := formatApproval(s.Kind, s.Approval, s.WriteTools, s.ReadTools)
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n", s.Name, s.Kind, state, approval, s.Tools, target)
		}
		return w.Flush()
	case "add-stdio":
		envs, rest := flagValues(args[1:], "--env")
		sep := -1
		for i, a := range rest {
			if a == "--" {
				sep = i
				break
			}
		}
		if sep != 1 || sep+1 >= len(rest) {
			return errors.New("usage: ithil server add-stdio NAME [--env K=ref:secret]... -- COMMAND [ARGS...]")
		}
		env, err := kv(envs)
		if err != nil {
			return err
		}
		cmd := rest[sep+1]
		if p, err := lookPath(cmd); err == nil {
			cmd = p
		}
		return c.do("POST", "/api/servers", serverJSON{Name: rest[0], Kind: "stdio", Command: cmd, Args: rest[sep+2:], Env: env, Enabled: true}, nil)
	case "add-http":
		const usage = "usage: ithil server add-http NAME URL [--header K=ref:secret]... | [--oauth-client-id ID --oauth-redirect URL]  (client secret from stdin or prompt; empty for a public client)"
		hdrs, rest := flagValues(args[1:], "--header")
		clientID, rest := flagValue(rest, "--oauth-client-id", "")
		redirect, rest := flagValue(rest, "--oauth-redirect", "")
		if len(rest) != 2 || (clientID == "") != (redirect == "") || (clientID != "" && len(hdrs) > 0) {
			return errors.New(usage)
		}
		if clientID != "" {
			ref := rest[0] + "/oauth-client"
			secret, err := readSecretValue(ref + " client secret")
			if err != nil {
				return err
			}
			srv, err := oauthServer(rest[0], rest[1], redirect, ref)
			if err != nil {
				return err
			}
			info, _ := json.Marshal(oauthClientInfo{ClientID: clientID, ClientSecret: secret})
			if err := c.do("PUT", "/api/secrets/"+ref, map[string]string{"value": string(info), "note": "OAuth client for " + rest[0]}, nil); err != nil {
				return err
			}
			if err := c.do("POST", "/api/servers", srv, nil); err != nil {
				return err
			}
			fmt.Printf("Added %s. Sign in once in the browser that opens; the redirect URL %s must be registered in the OAuth app.\n", rest[0], redirect)
			return nil
		}
		h, err := kv(hdrs)
		if err != nil {
			return err
		}
		return c.do("POST", "/api/servers", serverJSON{Name: rest[0], Kind: "http", URL: rest[1], Headers: h, Enabled: true}, nil)
	case "rm":
		if len(args) != 2 {
			return errors.New("usage: ithil server rm NAME")
		}
		return c.do("DELETE", "/api/servers/"+url.PathEscape(args[1]), nil, nil)
	case "approval":
		if len(args) != 3 {
			return errors.New("usage: ithil server approval NAME none|writes|all (default none; writes is heuristic: tool name and untrusted upstream hints)")
		}
		return c.do("POST", "/api/servers/"+url.PathEscape(args[1])+"/approval", map[string]string{"mode": args[2]}, nil)
	case "confirm", "enable", "disable", "reconnect":
		if len(args) != 2 {
			return fmt.Errorf("usage: ithil server %s NAME", args[0])
		}
		return c.do("POST", "/api/servers/"+url.PathEscape(args[1])+"/"+args[0], nil, nil)
	}
	return fmt.Errorf("unknown server command %q", args[0])
}

// --- agents ----------------------------------------------------------------

type agentResp struct {
	Agent struct {
		ID, Name string
		Scopes   []string
		Expires  time.Time
	} `json:"agent"`
	Token string `json:"token"`
}

func addAgent(c *client, name string, scopes []string, ttl time.Duration) (agentResp, error) {
	var r agentResp
	err := c.do("POST", "/api/agents", map[string]any{"name": name, "scopes": scopes, "ttl_hours": ttl.Hours()}, &r)
	return r, err
}

// addAgentToFile writes the new token to path with mode 0600 instead of
// printing it, so an agent that runs the command never has it in its chat.
func addAgentToFile(c *client, name string, scopes []string, ttl time.Duration, path string, force bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var f *os.File
	var err error
	if force {
		// Renamed over path below: an old file's mode or a symlink there does not carry over.
		f, err = os.CreateTemp(dir, ".ithil-token-*")
	} else {
		// Claim path before the token exists, so an existing file stops the command.
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists; pass --force to replace it", path)
	}
	if err != nil {
		return err
	}
	saved := false
	defer func() {
		if !saved {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	r, err := addAgent(c, name, scopes, ttl)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(r.Token); err == nil {
		err = f.Close()
	}
	if err == nil && force {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		// A live token nobody holds is only a risk: take it back.
		_ = c.do("DELETE", "/api/agents/"+url.PathEscape(r.Agent.ID), nil, nil)
		return err
	}
	saved = true
	fmt.Fprintf(os.Stderr, "Agent %s created. The token is saved to %s (mode 600).\n", r.Agent.Name, path)
	fmt.Fprintf(os.Stderr, "MCP endpoint: http://%s/mcp  (Authorization: Bearer <token>)\n", listenAddr())
	return nil
}

func parseScopesTTL(args []string) ([]string, time.Duration, []string, error) {
	sc, rest := flagValue(args, "--scopes", "*")
	ttlS, rest := flagValue(rest, "--ttl", "2160h")
	ttl, err := time.ParseDuration(ttlS)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("bad --ttl: %v", err)
	}
	var scopes []string
	for _, s := range strings.Split(sc, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	return scopes, ttl, rest, nil
}

func cmdAgent(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ithil agent ls|add|revoke")
	}
	c := mustClient()
	switch args[0] {
	case "ls":
		var list []struct {
			ID, Name         string
			Scopes           []string
			Created, Expires time.Time
		}
		if err := c.do("GET", "/api/agents", nil, &list); err != nil {
			return err
		}
		w := table()
		fmt.Fprintln(w, "NAME\tID\tSCOPES\tEXPIRES")
		for _, a := range list {
			exp := "never"
			if !a.Expires.IsZero() {
				exp = a.Expires.Local().Format("2006-01-02 15:04")
				if time.Now().After(a.Expires) {
					exp += " (expired)"
				}
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", a.Name, a.ID, strings.Join(a.Scopes, ","), exp)
		}
		return w.Flush()
	case "add":
		scopes, ttl, rest, err := parseScopesTTL(args[1:])
		if err != nil {
			return err
		}
		saves, rest := flagValues(rest, "--save")
		force := slices.Contains(rest, "--force")
		rest = slices.DeleteFunc(rest, func(a string) bool { return a == "--force" })
		// An empty --save= must not fall back to printing the token.
		if len(rest) != 1 || (force && len(saves) == 0) || slices.Contains(saves, "") {
			return errors.New("usage: ithil agent add NAME [--scopes a,b] [--ttl 720h] [--save PATH [--force]]")
		}
		if len(saves) > 0 {
			return addAgentToFile(c, rest[0], scopes, ttl, saves[len(saves)-1], force)
		}
		r, err := addAgent(c, rest[0], scopes, ttl)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Agent %s created. The token is shown once:\n", r.Agent.Name)
		fmt.Println(r.Token)
		fmt.Fprintf(os.Stderr, "MCP endpoint: http://%s/mcp  (Authorization: Bearer <token>)\n", listenAddr())
		return nil
	case "revoke":
		if len(args) != 2 {
			return errors.New("usage: ithil agent revoke NAME|ID")
		}
		return c.do("DELETE", "/api/agents/"+args[1], nil, nil)
	}
	return fmt.Errorf("unknown agent command %q", args[0])
}

// --- approvals, activity, mask -------------------------------------------------

func cmdApprovals(args []string) error {
	c := mustClient()
	if len(args) == 2 && (args[0] == "allow" || args[0] == "deny") {
		return c.do("POST", "/api/approvals/"+args[1], map[string]bool{"allow": args[0] == "allow"}, nil)
	}
	var list []struct {
		ID, Agent, Server, Tool, Args string
		Created                       time.Time
	}
	if err := c.do("GET", "/api/approvals", nil, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("No calls waiting.")
		return nil
	}
	for _, p := range list {
		fmt.Printf("%s  %s → %s.%s  (%s ago)\n  %s\n", p.ID, p.Agent, p.Server, p.Tool, time.Since(p.Created).Round(time.Second), p.Args)
	}
	fmt.Println("\nithil approvals allow|deny ID")
	return nil
}

func cmdActivity(args []string) error {
	n, _ := flagValue(args, "-n", "50")
	var list []struct {
		Time                                      time.Time
		Kind, Agent, Server, Tool, Outcome, Error string
		Ms                                        float64        `json:"ms"`
		Masked                                    map[string]int `json:"masked"`
		Model                                     string
	}
	if err := mustClient().do("GET", "/api/activity?n="+n, nil, &list); err != nil {
		return err
	}
	w := table()
	fmt.Fprintln(w, "TIME\tKIND\tAGENT\tTARGET\tOUTCOME\tMS\tDETAIL")
	for i := len(list) - 1; i >= 0; i-- {
		e := list[i]
		target := e.Tool
		if e.Server != "" {
			target = e.Server + "." + e.Tool
		}
		detail := e.Error
		if len(e.Masked) > 0 {
			b, _ := json.Marshal(e.Masked)
			detail = "masked " + string(b) + " " + detail
		}
		if e.Model != "" {
			detail = e.Model + " " + detail
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%.1f\t%s\n", e.Time.Local().Format("15:04:05"), e.Kind, e.Agent, target, e.Outcome, e.Ms, detail)
	}
	return w.Flush()
}

func cmdMask() error {
	in, err := io.ReadAll(bufio.NewReader(os.Stdin))
	if err != nil {
		return err
	}
	var r struct {
		Masked   string         `json:"masked"`
		Found    map[string]int `json:"found"`
		Ms       float64        `json:"ms"`
		Restored string         `json:"restored"`
	}
	if err := mustClient().do("POST", "/api/mask", map[string]string{"text": string(in)}, &r); err != nil {
		return err
	}
	fmt.Println(r.Masked)
	fmt.Fprintf(os.Stderr, "found %v in %.2f ms; round trip ok: %v\n", r.Found, r.Ms, r.Restored == string(in))
	return nil
}

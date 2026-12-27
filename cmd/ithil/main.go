// Command ithil is the Ithildin CLI and daemon.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/server"
	"github.com/hunbow-n/ithildin/internal/vault"
)

const usage = `ithil — keys, MCP and masking for AI agents

Daemon
  ithil serve                         run the daemon in the foreground
  ithil install | uninstall           start the daemon at login (launchd)
  ithil status                        daemon, Tunlock, servers

Secrets (values are read from stdin or a hidden prompt, never from argv)
  ithil secret set NAME [--note N]
  ithil secret ls | rm NAME

MCP servers
  ithil server ls
  ithil server add-stdio NAME [--env K=ref:secret]... -- COMMAND [ARGS...]
  ithil server add-http NAME URL [--header K=ref:secret]...
  ithil server confirm|enable|disable|reconnect|rm NAME
  ithil server approval NAME none|writes|all   when to ask (default none; writes is heuristic: name and untrusted upstream hints)
  ithil import claude|opencode|dsh|antigravity [--apply]  move MCP servers and their keys from an agent

Agents
  ithil agent ls
  ithil agent add NAME [--scopes a,b] [--project PATH]... [--chat-source SRC]... [--ttl 720h]   prints the token once
  ithil agent add NAME --save PATH [--force]   saves it to a 600 file instead
  ithil agent scopes NAME|ID SCOPE...          replace token scopes (prefix '-' denies)
  ithil agent projects NAME|ID PATH... | --clear   restrict archive/sessions to project(s) or clear
  ithil agent chat-sources NAME|ID SRC... | --clear  restrict visible chat sources (prefix '-' denies) or clear
  ithil agent deny|allow NAME|ID server[:tool] deny or un-deny a server or tool
  ithil agent revoke NAME|ID
  ithil agents                        which agents work through Ithildin
  ithil connect claude|codex|qwen|opencode|dsh|antigravity|cursor      MCP, masking and archive for that agent
  ithil disconnect claude|codex|qwen|opencode|dsh|antigravity|cursor
  ithil claude add NAME EMAIL CONFIG | list | use NAME [--reinstall] [-- ARGS...]
  ithil claude reinstall | restore [NAME]
  ithil claude copy-config FROM TO    copy rules and memory (FROM: an account or legacy)
  ithil run [--] COMMAND [ARGS...]    run an agent with masked model traffic

Chat archive (Claude Code, Codex, Qwen, OpenCode, DeepSeek Harness, Antigravity)
  ithil chats search QUERY | show ID | projects | sync | status

Telegram control chat (bot token in secret telegram/bot)
  ithil telegram setup CHAT_ID OWNER_ID [--no-approvals]   approvals with buttons, agents' questions
  ithil telegram status | off

Other
  ithil approvals [allow|deny ID]
  ithil activity [-n 50]
  ithil mask                          mask stdin, print the result and timing
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve()
	case "session-hold": // internal: the anchor of a protected session, run by tunlock run --hold
		if len(args) < 3 || args[1] != "--" {
			err = errors.New("usage: ithil session-hold NAME -- CLAUDE_COMMAND")
		} else {
			err = agents.HoldClaudeSession(args[0], args[2:])
		}
	case "status":
		err = cmdStatus()
	case "secret":
		err = cmdSecret(args)
	case "server":
		err = cmdServer(args)
	case "import":
		err = cmdImport(args)
	case "agent":
		err = cmdAgent(args)
	case "connect":
		err = cmdConnect(args)
	case "disconnect":
		err = cmdDisconnect(args)
	case "agents":
		err = cmdAgents()
	case "claude":
		err = cmdClaude(args)
	case "run":
		err = cmdRun(args)
	case "approvals":
		err = cmdApprovals(args)
	case "telegram":
		err = cmdTelegram(args)
	case "activity":
		err = cmdActivity(args)
	case "mask":
		err = cmdMask()
	case "chats":
		err = cmdChats(args)
	case "install":
		err = cmdInstall()
	case "uninstall":
		err = cmdUninstall()
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "version", "--version":
		if hub.Build != "" {
			fmt.Println("ithil " + hub.Version + " (" + hub.Build + ")")
		} else {
			fmt.Println("ithil " + hub.Version)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ithil:", err)
		os.Exit(1)
	}
}

func serve() error {
	d, err := server.New(vault.Dir(), vault.DefaultKeyStore())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "ithildin: serving on %s (vault %s)\n", d.Store.Snapshot().Settings.Listen, d.Store.Path())
	return d.Run(ctx)
}

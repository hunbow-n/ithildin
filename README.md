# Ithildin

**One local box for your AI agents: every key and MCP server in one vault, one endpoint for any agent, and personal data masked before it reaches the model.**

macOS 13+ · menu bar app + `ithil` CLI · [Русский](README.ru.md)

Named after the moon-letters on the Doors of Durin: writing only the right eyes can read.

## What it does

- **Keys vault.** API keys and tokens live in one file encrypted with XChaCha20-Poly1305; the data key is in the macOS Keychain. Servers reference keys as `ref:<name>`; agents never see them.
- **One MCP endpoint.** Ithildin connects to your MCP servers (stdio and HTTP) and serves all their tools at `http://127.0.0.1:47390/mcp` as `<server>__<tool>`. Each agent gets its own scoped, expiring token.
- **Approvals.** By default (`none`) tool calls run without asking (except built-in `ithil__remember`). Per server you can choose `writes` (a heuristic using tool names and upstream tool annotations — upstream annotations are untrusted hints, not proof a tool is safe, and name matching can miss mutating tools) or `all` (asks before every call), plus explicit `write_tools`/`read_tools` overrides; gated calls wait for *Allow* in the menu bar. A link `ithildin://approval/<id>` opens a waiting request in the Ithildin window; it only shows the request, the decision stays yours. Agents can propose new servers; they stay drafts until you confirm.
- **Masking proxy.** `ithil run claude` routes Claude Code's model traffic through Ithildin. Names, phones, emails, passports, INN, SNILS, cards and keys become placeholders such as `{{PERSON_1}}`; answers and tool calls get the real values back on your Mac. Rule-based, about 1.5 ms per 100 KB uncached, sub-millisecond for re-sent history.
- **Per-agent switch.** Turn an agent on (Claude Code, Codex, Qwen, OpenCode, DeepSeek Harness, Antigravity, Cursor) and it gets everything: every MCP server and key, masking of its model traffic where the agent allows it, and the chat archive. Ithildin checks the setup every minute and repairs it; turning the agent off restores its config. Agents are told to look up how you did a task before (`chats__search`) when they start one. Antigravity recommends keeping up to 50 enabled tools; if your vault exposes more, narrow its agent token scopes.
- **Shared instructions.** Under *Agents → Shared instructions* you keep one set of rules (style, git, checks) and pick the agents that get it: Claude Code (every account), Codex and Qwen Code. Ithildin adds it as its own part: `rules/ithildin.md` for Claude, a block between `<!-- ithildin:begin -->` and `<!-- ithildin:end -->` markers in `~/.codex/AGENTS.md` (or `AGENTS.override.md` when you use one) and in `~/.qwen/QWEN.md` (or the name set in `context.fileName`). Your own rules stay; turning an agent off removes only Ithildin's part. The same card lists each agent's global instructions, rules and skills, shows when several agents read one file through a symlink, and can start the set from an agent's file. Every agent is switched on by default, but nothing is written while the set is empty; new Claude accounts get the set too. A config folder you delete (`~/.codex`, `~/.qwen`) is never created again; turn an agent's switch off before you remove it or Ithildin, so no block is left behind. The **Every agent connected to Ithildin** switch also hands the rules to any other agent on the MCP endpoint, in the instructions it gets at the start of a session (a set over 2,800 characters is not sent whole: the agent is told to read it). Claude Code reads these instructions; Qwen Code ignores them, so it gets the rules only from its own file. Any agent can read the set with `ithil__get_instructions`, together with an outline of every agent's own instructions cut at headings (equal text read by several agents is listed once); it then fetches only the sections it needs, so you can ask it to compare Claude's and Codex's rules and draft one shared set without spending tokens on whole files; `ithil__propose_instructions` saves its proposal as a draft that changes nothing until you see the difference and press *Apply* in the card. The last 10 versions are kept under *Earlier versions*.
- **Global memory.** Ask any agent to remember a rule ("remember: never add AI co-author lines to commits") and it calls `ithil__remember`. Once you approve the call in the app, the rule lands under *Remembered* in the shared instructions and reaches every Claude account, Codex and Qwen Code that is switched on. It survives account and agent switches. A rule already there is not added twice.
- **Chat archive.** Every Claude Code, Codex, Qwen, OpenCode, DeepSeek Harness and Antigravity conversation is imported into one encrypted archive, grouped by project, and kept even after the agent deletes it. Search it from the app, the CLI or any agent over MCP (`chats__search`): Russian and English word forms match, a half-remembered query still finds the thread, and each result comes with the command that resumes it (DeepSeek Harness opens its app, where you pick the session by title; without the app the thread stays an archived copy).
- **What agents do now.** The Overview lists running Claude Code, Codex, Qwen and DeepSeek Harness sessions with the number open, grouped into waiting for you, working, waiting for a task and idle for a long time (3 hours or more, collapsed). Each row shows agent, Claude profile, the app it runs in (IntelliJ IDEA, Terminal, tmux), project, title, current tool and time of the last action; an idle session shows how long it has been idle. A session whose tool call waits for your approval is marked and leads to it; each row opens its thread in the archive. Agents get the same list over MCP (`chats__active`); a waiting request comes with `open_url`, a link a client can open to show it in Ithildin. The list also tells what an agent waits for (permission for a tool, with the tool and masked arguments, an answer to a question, or the next task) and since when. Instead of polling, a client can subscribe to session changes, approvals included, at `GET /events` with its agent token ([format](docs/CHATS.md#events)).
- **Tunlock aware.** If [Tunlock](https://github.com/hunbow-n/tunlock) is in protected mode but its exit is not verified, Ithildin holds agent requests until it is (up to 3 minutes), so agents see a pause, not an error; without Tunlock, model requests wait out a lost network the same way. Settings can switch this to refusing at once or ignoring Tunlock. It only reads Tunlock's status.

## Install

Download [Ithildin.dmg](https://ithildin.ru/download/Ithildin.dmg), drag Ithildin to Applications and open it. On first launch the app installs and starts its daemon (launchd); it then starts at login. The app is signed with the project’s own certificate, not an Apple Developer ID, so macOS asks once to allow it in System Settings → Privacy & Security. Permissions you give the app stay when you install the next release over it. Ithildin checks for updates once a day and offers a new version; it installs only when you agree. To check now, use **Check for Updates…** in the menu bar panel or in Settings → Updates, which also shows the version. Updates work only from the Applications folder. Releases older than this feature have no button: install the DMG over them once. How releases are built: [docs/RELEASES.md](docs/RELEASES.md).

## Quick start from source

```bash
bash build-app.sh                       # builds build/Ithildin.app and build/ithil
cp -R build/Ithildin.app /Applications/
/Applications/Ithildin.app/Contents/Resources/ithil install   # daemon at login
ithil import claude --apply             # copy Claude Code's MCP servers and keys
ithil connect claude                    # give Claude Code one endpoint
ithil run claude                        # Claude Code with masked model traffic
```

Then open Ithildin from the menu bar.

## CLI

```
ithil status | secret set|ls|rm | server ls|add-stdio|add-http|confirm|enable|disable|reconnect|rm
ithil agent ls|add|scopes|deny|allow|revoke | connect claude|codex|cursor|qwen|opencode|dsh|antigravity | run -- CMD
ithil import claude|opencode|dsh|antigravity [--apply] | approvals [allow|deny ID] | activity | mask
ithil chats search QUERY | show ID | projects | sync | status
ithil telegram setup CHAT_ID OWNER_ID [--no-approvals] | status | off
```

Secret values are read from stdin or a hidden prompt, never from argv.

## Telegram control chat

Approve calls and answer your agents from Telegram while you are away from the Mac.

1. Create a bot with [@BotFather](https://t.me/BotFather) and add it to a group with you (or write to it directly).
2. In the app, open **Settings → Telegram control chat**, save the bot token (`telegram/bot`), send `/start` to the bot, click **Detect chat** to pick your chat and user ID, choose whether approvals go to Telegram, and click **Save** (or **Turn off** to disable it).
3. Or from the CLI: store the token with `ithil secret set telegram/bot` and run `ithil telegram setup CHAT_ID OWNER_ID` (a group ID is negative; `--no-approvals` keeps approvals in the app only; `ithil telegram status` and `ithil telegram off` show and turn it off).

Then:
- a call that waits for approval appears in the chat with **Allow** and **Deny** buttons; the first decision wins, in the chat, the app or the CLI, and the message shows the outcome;
- `telegram__ask` asks you a question with optional answer buttons; you press one or reply with any text, and the agent gets the answer. A plain message answers the only open question. `ask` waits up to `wait_seconds` (default 50), then returns `pending` with a `question_id` for `telegram__wait_answer`, so clients with short tool timeouts keep waiting;
- `telegram__notify` sends a report to the chat; other messages you send to the bot wait for `telegram__get_updates`, with the sender's `from_id` and, for a reply, the bot message it answers (`reply_to_message_id`). Documents, photos, voice notes and audio up to 20 MB that you send in the control chat are saved to Ithildin's data folder (`telegram/files/`, directory mode 0700, file mode 0600, kept for 7 days) and returned in `files`.

Only your user ID in that chat can decide or answer; other people's buttons are ignored and their messages are data for `get_updates`. While the chat is on, Ithildin reads the bot's updates itself, so do not run another program that calls `getUpdates` with the same bot. Calls still expire after 5 minutes without a decision. Unanswered questions and unread messages live in memory and are lost when Ithildin restarts; a question lives 24 hours.

## Connect your own client

A client of your own (a dashboard of live sessions, a script) needs the daemon's address and its own token. Do not read `~/.claude.json`: that file belongs to Claude Code, can weigh megabytes, and its token is Claude Code's.

1. **Address.** The daemon writes `listen` and `pid` to `daemon.json` in `~/Library/Application Support/Ithildin/` (or `$ITHIL_HOME`) when it starts. The endpoint is `http://<listen>/mcp`. The file stays after the daemon stops, so `pid` may point to a process that has exited.
2. **Token.** Issue one with only the scopes the client needs and save it to a file:

   ```bash
   ithil agent add office --scopes chats --save ~/.config/office/ithildin.token
   ```

   Scopes are `*`, `server`, `server:tool`, or denies `-server` and `-server:tool`; without `--scopes` the token gets `*`. Denies override any allow, including `*` and exact tool scopes, and parent denies apply to all child tokens (even ones issued earlier). `--save` writes the token with mode 600, creates a missing parent folder with mode 700, and prints nothing to stdout, so an agent that runs the command never sees the token in its chat. An existing file is replaced only with `--force`. Send the token as `Authorization: Bearer <token>`.

   To disable a server or one tool for an existing agent without losing access to other (or future) servers:

   ```bash
   ithil agent deny claude gitlab                  # block the whole server
   ithil agent deny claude gitlab:create_issue     # block one tool
   ithil agent allow claude gitlab                 # remove the deny
   ithil agent scopes claude '*' -gitlab           # replace scopes directly
   ithil agent add helper --scopes chats --project /path/to/repo  # restrict archive & sessions to one project
   ithil agent projects helper /path/to/repo       # update allowed projects (--clear removes restriction)
   ithil agent chat-sources claude -codex          # hide Codex chats/sessions from Claude (--clear removes restriction)
   ithil agent chat-sources helper claude qwen     # allow only selected chat sources
   ```

   Calls to denied tools are blocked immediately (and pending approvals for them are cancelled); in Claude Code, the removed server disappears from the tool list in a new session. Project and chat-source restrictions apply across archive search/reading, `chats__active`, `chats__status`/`ithil__status`, and `GET /events` (changing either closes open SSE streams for a clean reconnect, and child tokens inherit and can only narrow them). An "agent" here is a token: all sessions of Claude Code share the `claude` token (and when using per-account profiles via `ithil claude`, each profile has its own `ccp-<profile>` token). Re-running `ithil connect` or toggling an integration off and on preserves its denies, project restrictions, and chat-source restrictions. Note that this limits what the model sees and can call, not a security boundary: an agent with shell access can still invoke `ithil` with `admin.token` (see #62).
3. **Startup wait.** For up to 15 seconds after the daemon starts, `tools/list`, and calls to a server that is still connecting, wait for the servers the token's scopes reach. Built-in servers (`chats`, `ithil`) never wait, so a token scoped to `chats` answers at once.
4. **Tokens for your agents.** A client that runs agents of its own gives each one its own token, so the activity log, approval requests and `chats__active` tell them apart. Add `ithil:issue_agent` and `ithil:revoke_agent` to the client's scopes: `*` and `ithil` do not include them, because they return tokens and an agent session must not get those. `ithil__issue_agent` issues a token named `<client>/<name>` with scopes no wider than the client's and an expiry no later than its own. `ithil__revoke_agent` revokes a token the client issued. Revoking a token, by tool, `ithil agent revoke` or in the app, also revokes every token it issued and denies their calls waiting for approval. With `ithil:agent_approvals`, `ithil__agent_approvals` lists the calls of the client's tokens that wait for approval (masked, read-only; `GET /events` sends it as `approvals` events), so the client can show which of its agents waits; only you decide, in Ithildin or your Telegram control chat. With `ithil:integrations`, `ithil__integrations` lists the agent engines (name, title, installed, enabled, connected over MCP, masking, can mask; no tokens or paths), so the client can offer only the engines you turned on; switching them stays in the app. Pass the token in the agent's environment or a file only you can read, never in its arguments. For `claude -p`, use `--mcp-config` with a server named `ithildin` and the header `Authorization: Bearer ${ITHIL_AGENT_TOKEN}`. A `claude --bg` session runs in Claude's own daemon and does not see your environment: put the token in the `--mcp-config` file itself, or let Ithildin start the session (below).

5. **Sessions started by Ithildin.** Instead of starting agents itself, a client can ask Ithildin to: `sessions__start`, `sessions__resume`, `sessions__stop` and `sessions__send` (explicit scopes `sessions:start`, `sessions:resume`, `sessions:stop`, `sessions:send`; `*` and `sessions` do not include them). The first engine is Claude Code (`claude --bg`). Each session runs under its own child token, which Ithildin keeps encrypted and passes to the session again on every resume; the client gets the session's agent id, never the token. `chats__active` and session events show that agent. A client reaches only the sessions it or its agents started; `for_agent` acts for one of its agents with that agent's rights. A repeated start with the same `op` returns the first result instead of a second session; if Ithildin stopped before it saw a start or resume finish, the session is `unknown`: nothing retries it, and the next resume waits for your approval. A session runs through the Claude profile in use and its Tunlock route; with `protected`, it never starts directly, and Tunlock holds it while it runs: Tunlock refuses to turn off or switch its configuration until you end such sessions in Tunlock, which kills them before the rules go. This needs Tunlock 0.26.0 or later with `tunlock run --hold`, including its background service (**Update service** in the Tunlock menu after updating the app); with an older one, a protected session is refused (`no_hold`). `sessions__send` types an owner's task into a session that waits for its next one; a session that works or waits for an answer or a permission gets nothing. A repeat with the same `key` types nothing again, and after an unknown outcome the next send waits for your approval. When such a session asks to run a command or edit a file, the request waits in the Ithildin approval queue on that session's card; without your decision in 5 minutes, or if Ithildin cannot be reached, the call is denied. Sessions need Claude Code 2.1.295 or later: with an older version, or one Ithildin cannot read, a start or resume is refused and nothing runs; update Claude Code. Questions the session asks with `AskUserQuestion` wait in the same queue: the app shows them with their options, and your choice or your own text goes back to the session without keys; the Telegram control chat can only deny them for now. Without an answer in 5 minutes the question is denied.

   Every action is decided by rules on what it grants, checked deny → ask → allow; no decision before the approval timeout denies:

   | Action | By the client | For one of its agents (`for_agent`) |
   | --- | --- | --- |
   | Stop, resume with the same parameters | allow | allow |
   | New session, level ≤ 3, folders inside the roots | ask | ask |
   | Level 4 | ask | deny |
   | Level above the agent's own session | — | deny |
   | Folder outside the roots | deny | deny |

   Level is what the session may do: 1, no tools that run commands (`restricted`, with only `chats` and `ithil` in the session's scopes); 3, a shell as you (Claude modes `manual`, `acceptEdits`, `auto`, `plan`, `dontAsk`); 4, no checks (`bypassPermissions`). Below 4, Ithildin also turns off `bypassPermissions` for the session. The roots are the projects of the token that starts the session: a token without projects cannot start sessions until you set them. Limits per top-level token with every token it issued: 5 new sessions an hour and 10 running; requests waiting for approval count too. Details: [docs/OFFICE.md](docs/OFFICE.md).

`ithil server ls` and `ithil status` show each server's effective approval mode (`none`, `writes`, `all`, with tool overrides when set); built-in servers have none and show `-`. Agents see effective approval modes in MCP instructions and `ithil__status`.

**Security boundary.** A client can show that a call is waiting for approval (`chats__active`) but cannot decide it: you approve or deny in Ithildin or in your Telegram control chat. Approvals protect against agents that have only MCP. A process that runs as you with shell access can read the token file or `admin.token` and decide a request with `ithil approvals allow`; closing that gap is researched in #65. Keep the client's token where no local HTTP address or unauthenticated page serves it.

## Security model

| Threat | What Ithildin does |
| --- | --- |
| Keys in plaintext MCP configs | Imported into the encrypted vault; configs hold an agent token instead |
| Agent leaks a key to the model | Vault values and key formats are masked in model requests |
| Prompt injection sends data or messages | Servers that can send or change data can be set to `writes` (heuristic) or `all` (every call waits for approval); secrets are not restored into tool calls by default |
| Personal data sent to a foreign model | Masked before it leaves the Mac, restored in the answer |
| Tunnel drops | With Tunlock protected but unverified, outbound calls wait until the exit is verified |
| Stolen agent token | Scoped, expiring, revocable; works only on loopback |

Not covered: a compromised Mac user account, MCP servers that misuse the keys you give them, and meaning-level secrets (a salary, a job search) that are not personal-data formats.

## Development

```bash
go test ./...          # masker, vault, hub, proxy, daemon, Telegram, Tunlock gate
bash build-app.sh
build/Ithildin.app/Contents/MacOS/Ithildin --snapshot /tmp/shots   # render every screen to PNG
```

See [docs/PLAN.md](docs/PLAN.md) for decisions and status, [docs/CHATS.md](docs/CHATS.md) for the chat archive design and measurements.

### Claude Code profiles

The green **Active** dot marks the account Ithildin saved at the last successful switch. The blue row selection shows which account the **Switch** button will use.

In **Settings → Switch Claude account**, add a profile name and Claude sign-in email. Tunlock is optional: **No Tunlock** (preselected when Tunlock is not installed) runs Claude on the Mac's normal network, and `ithil claude add NAME EMAIL` without a config does the same from the terminal. Otherwise choose a Tunlock configuration file, save a copy of the current configuration, or enter your own. The manual editor can start from your current SSH cascade. Select it and click **Switch profile**. The same actions are available from the terminal:

```sh
ithil claude add work developer@example.com /path/to/work.conf
ithil claude list
ithil claude use work
```

Close running Claude Code sessions before switching. If Tunlock supports neither profile command, Ithildin reports the incompatibility before starting the switch. Ithildin syncs the archive, moves aside the selected profile's cache, and has Tunlock apply the profile's configuration and turn protection on; you only confirm with your Mac password. If that configuration is already active and protected, there is no prompt. An older Tunlock instead opens the configuration in its settings for **Apply and turn on**. Ithildin uses `tunlock run` to verify the exit before launching Claude Code or installing it via Homebrew if missing.

Profiles have separate Claude Code directories and share the Ithildin archive. For a first sign-in, type `/login` and open the URL from the terminal manually. Claude Code manages each profile’s login. Ithildin archives default local data and removes the default Keychain login when a profile is activated. To reopen the active profile, run `ithil claude launch`. Switching installs a launcher for the plain `claude` command in new zsh, Bash, and fish sessions. For another shell use `ithil claude launch`. After a switch, `claude --resume ID` continues a chat started under another account: when the active account lacks it, Ithildin copies the transcript into the same project. The original stays where it was, and existing files are never overwritten.

The **Switch Claude account** sheet offers a choice between switching only and switching with a confirmed reinstall. A separate action restores sessions. Reinstall syncs the archive,
keeps a native JSONL backup, moves old local data into Ithildin's private
recovery directory, and reinstalls the CLI with Homebrew. It recognizes
Homebrew casks, npm installs, and the native CLI. Restore can target either
`~/.claude/projects` or the selected profile, without overwriting existing sessions.

Each profile keeps its own global rules (`CLAUDE.md`, `rules/`), memory, skills, agents, commands, output styles and chats; a new account starts empty. **Export…** in the same sheet copies them from another account or from Claude Code as it was before accounts, with a checkbox for each part (everything but chats is checked by default). Nothing is copied unless you ask, existing files are never overwritten (a project memory index `MEMORY.md` both accounts have gets the missing lines appended, so copied notes are loaded), and sign-in, settings and prompt history stay with their account. From the terminal: `ithil claude copy-config FROM TO [--only PARTS | --all]` (`FROM` is an account or `legacy`; `PARTS` is a comma list of `instructions,rules,memory,skills,agents,commands,output-styles,chats`; without flags everything but chats).

The **Status line with limits and context** checkbox in the same sheet (on by default) shows a line under the Claude CLI prompt: model, effort, whether Claude is working or waiting for you, what is left of the 5-hour and weekly limits with the time until they reset, tokens and context use, for example `Opus 5.5 | effort: medium | waiting for you | 5h left: 77% (4h20m) | week left: 80% (3d9h) | in: 64.2k | out: 632 | ctx: 6%`. Ithildin adds it to every account's `settings.json` on each switch and start; a status line you set up yourself and your own hooks are kept. The scripts live in `~/Library/Application Support/Ithildin/claude-statusline` and need `jq`.

## License

[MIT](LICENSE). Report vulnerabilities privately as [SECURITY.md](SECURITY.md) describes.

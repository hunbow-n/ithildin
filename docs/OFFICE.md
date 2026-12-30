# Engine for agent systems

Goal: Ithildin is the engine that agent systems build on, not one of those
systems. An agent system (an "office" of agents, an orchestrator with
workers, a script) gets identities, approvals and sessions from Ithildin and
keeps its own domain: who its agents are, their tasks, roles and workflow.
The first client is the agent office `hunbow-n/aiant-agetns-office`. Decided
in #73 for the epic #72 and narrowed in #72 to the engine; measurements are
in #73, taken on the earlier `agents_office`.

## Boundary

A feature belongs in Ithildin when it needs at least one of:

- the vault: issuing, holding or revoking identities and keys;
- the approval queue and the rules that decide or ask;
- knowledge of the machine: agent engines, Claude profiles, Tunlock, live
  sessions and their archive;

and it is useful to any agent system unchanged. Domain words (employee,
department, role, head, review, vacancy) never appear in Ithildin's API,
storage or log.

| Ithildin (engine) | Agent system (for example, an office) |
| --- | --- |
| Agent identities: delegated tokens, narrowing, revocation | Its agents and roles; which identity is which agent or run |
| Caller identity passed to the system's own MCP server | The system's own tools and their role checks |
| Sessions: start, resume, stop, send input, on each engine | Task queue, routing, retries, results |
| Approval rules on what an action grants (deny / ask / allow), limits on sessions | Workflow: delegation, review rounds, escalation |
| Engine permission prompts through the approval queue | Messages between its agents, their memory and limits |
| Activity log and events with the acting identity | Its UI, history, telemetry, schedule |

A system that must work while its UI is closed runs its logic in a headless
backend. One way is to register it in Ithildin as an agent system server
(below): Ithildin keeps it running with the daemon. A change to the system's
workflow needs a release of the system, never an Ithildin release.

Rejected: the office domain in the daemon (#73's first answer). Every
workflow change would ship as an Ithildin release with a DMG, and a product
for every user would carry one personal application's logic. Its two
reasons are met otherwise: autonomy by the system server, role checks by
caller identity.

## Security boundary

Rules and tokens stop only what cannot reach the daemon in another way. What
protects against which agent:

| Agent can | Example | Token and rules |
| --- | --- | --- |
| Only MCP | ACP agent whose every command asks; Kimi web | Real boundary |
| Shell without network to loopback | Codex `workspace-write` with network off; Kimi under `sandbox-exec` | Real boundary: the shell cannot reach `127.0.0.1` (Codex) or read Ithildin files (Kimi) |
| Shell with network as the user | Claude Code in any mode, Codex with network or full access | Protection from mistakes and runaway growth only. It can read `admin.token`, any agent's token (process environment is readable by the same user) and call the admin API (#65) |

So agent tokens are identity for the log, routing and limits, not secrecy.
Rights checks still apply to everyone, because for the first two rows they
are the only barrier. README and README.ru describe the same boundary.

## Identity

### Delegated tokens

An agent token may issue child tokens. A child:

- is named `<parent name>/<suffix>` (for example `office/e7`), so no system
  can show its agents in the log as `claude` or another integration;
  child names are unique; the suffix is ASCII (`ValidName`), display names
  stay with the system;
- has scopes covered by the parent's, an expiry no later than the parent's,
  and project restrictions that inherit from the parent when omitted and can
  only narrow (never widen or clear a restricted parent's projects). If a
  parent's projects are later narrowed so the intersection with a child is
  empty, the child becomes deny-all (never unrestricted), its pending
  approvals are denied, and its `GET /events` stream closes immediately.
  This is an invariant of issuing, not a rule that can be relaxed;
- records its parent. Revoking a token revokes its descendants and denies
  their pending approvals, so a call approved after revocation never runs.

The tools that issue and revoke tokens, `ithil__issue_agent` and
`ithil__revoke_agent` (own descendants only), return tokens to the caller,
so a model must not hold them: they need the explicit scopes
`ithil:issue_agent` and `ithil:revoke_agent`, which `*` and `ithil` do not
reach. Grant them to an agent system's backend, not to an agent session. The
owner keeps issuing top-level tokens through the app and `ithil agent add`.

`ithil__agent_approvals` (explicit scope `ithil:agent_approvals`) lists the
calls of the caller's token and its descendants that wait for approval,
masked as in `chats__active`. It is read-only: a system shows which of its
agents waits, the owner decides in Ithildin. `GET /events` sends the same
list as `approvals` events whenever it changes, without polling the tool. Short runs (`codex exec`,
`qwen -p`) do not always map to a live session, so this list does not
depend on sessions.

`ithil__integrations` (scope `ithil:integrations`, also reached by `*` and
`ithil`) lists the agent engines on the machine so a system can pick one:
`name`, `title`, `installed`, `enabled` (the owner's switch), `mcp` (the
engine's config reaches Ithildin with a valid token), `masking` (its model
traffic is masked now) and `can_mask`. It returns no tokens, config paths or
errors and is read-only: only the owner switches integrations, in the app.
For Claude Code it reports the account in use, not every Claude profile.
Nothing announces a change; call the tool again when needed.

The shared integration tokens (`claude`, `codex`, …) have `*` and so get
neither the explicit tools nor the tools of agent system servers.

### Agent system servers

An MCP server can be marked as an agent system server. Only stdio servers
qualify: a pipe from Ithildin is the only channel the agents cannot call
directly. Such a server:

- receives the caller's identity on every call in `_meta["ithildin/agent"]`
  (agent id and name), set by Ithildin. Clients' `_meta` is not forwarded to
  upstream servers (Ithildin builds the call anew), so an agent cannot forge
  it. Other servers get no identity: agent names are not sent to remote
  services;
- is not reached by `*`: only tokens with its name in their scopes see its
  tools, typically the system's own agents;
- gets its own agent token in its environment, reissued at each start of the
  process under a stable agent id. Its scopes are the ceiling of every
  identity the system creates.

The system maps identities to its own entities (an agent id to one of its
agents or runs) and checks roles from the identity, never from arguments.

### How a session gets its token

The token never goes into argv, logs or chat. Per engine:

| Engine | How | Status |
| --- | --- | --- |
| Claude Code | `--mcp-config` file (mode 0600, kept by Ithildin at a stable path per session) with a server named `ithildin` and the token written into its `Authorization` header. The dynamic server replaces the user's `ithildin`, other user servers stay | `-p` also takes `${ITHIL_AGENT_TOKEN}` from the child's environment. `--bg` does not (verified on 2.1.352): sessions are claimed from spare processes of Claude's daemon, which carry the environment of whoever started the daemon. A background session saves its flags; `--resume` without flags rereads the file at the saved path, `--resume` with flags starts a copy. Claude sends no session id to MCP servers (verified), so the session is bound to the token when it is started |
| Qwen, OpenCode, DeepSeek Harness (ACP) | `mcpServers` with type `http` and headers in `session/new` and `session/load`/`resume`, over the stdio pipe | All three report `mcpCapabilities.http`. Qwen 0.30.0: a passed server named `ithildin` replaces the user's own `ithildin` entry, the user's other servers still load (verified). OpenCode has no `ithildin` entry of its own; DeepSeek Harness is checked when the office moves it to Ithildin |
| Codex | `-c mcp_servers.ithildin.url=…` and `bearer_token_env_var` | `bearer_token_env_var=ITHIL_AGENT_TOKEN` with `http_headers={}` delivers only the run's own token (verified by the office on 0.175). MCP calls come from the Codex process, so they work under `workspace-write` with network off (verified on 0.175) |
| Kimi | Sandbox profile must allow `localhost:<port>`; config inside the sandbox home | Today the profile allows only ports 80 and 443, so Kimi cannot reach Ithildin. Its data goes to Moonshot: its token gets the system's tools only, never `chats` |

Until Ithildin starts sessions (#76), a system that starts them itself issues
a child token and passes it the same way.

## Sessions

A builtin server `sessions` starts, resumes and stops agent sessions and
sends input to them; `chats__active` and the event stream stay the read
side. Its tools are explicit scopes, which `*` does not reach. Rules:

- A session started through `sessions` runs under a child token that
  Ithildin issues and keeps encrypted in the vault; the caller gets the
  agent id, never the token. Every resume passes the token again.
- A caller may act `for_agent`: an agent it issued, directly or deeper. Then
  the rules treat that agent as the initiator and its scopes as the ceiling,
  so an agent that asks its system for a new session gets no more than that
  agent has.
- A caller controls only sessions it or its descendants started; acting
  `for_agent`, only sessions of that agent's subtree. The owner's own
  sessions are not reachable through `sessions`.
- Ithildin records each started session (engine, engine session id, agent,
  parameters) so a daemon restart keeps them; `chats__active` and session
  events show the agent.
- A record that is `stopped`, `failed` or `unknown` and unchanged for 30
  days is forgotten at daemon start or on the next `start`: its token is
  revoked, its files with the token (`sessions/<id>.mcp.json`,
  `sessions/<id>.settings.json`) are removed, and the audit log records it
  with its engine id, state and error. An `unknown` session may still run;
  it loses access to Ithildin. `starting`, `resuming` and `running` records
  stay, and so does a record whose token issued a token that is still live
  (a running child session, for one), since revoking it would revoke that
  token too.
- Claude Code starts through the Claude profile and Tunlock wrapper when they
  are set, directly otherwise (`ClaudeProfile.Direct()`). A protected session
  never starts directly (Protected sessions).
- A Claude background session is tracked by the short id `--bg` prints: it
  survives `/clear` and a resume without flags, while the transcript id
  changes (`claude agents --json` reports both). A start needs a prompt and a
  trusted folder; Ithildin refuses otherwise and does not trust the folder
  itself. A resume never passes flags, so changed parameters mean a copy
  with a new id, asked for explicitly. Resuming a running session also
  makes a copy, so Ithildin returns a running session as is. A copy made
  outside Ithildin does not load the saved `--mcp-config` (verified on
  2.1.352): it runs on the user's own token and is the owner's session,
  not the agent's.
- `tunlock run` checks the guard and sets the exit country's locale and
  time zone, then runs the program; network protection is system-wide. A
  `--bg` session runs in Claude's daemon, so it gets the locale and time
  zone of whoever started that daemon, not of the wrapper.
- ACP and Codex turns are children of the daemon over stdio: a daemon restart
  breaks a running turn, which the caller sees as failed. Claude `--bg`
  sessions survive it.

`sessions__send` types text into a running session as the user:

- It reaches the same sessions as `stop`. The session's own agent is not
  among them, so a session cannot type into itself.
- It types only into a session that waits for its next task. A session
  that works, waits for an answer or a permission, or has a call waiting
  in the Ithildin approval queue gets nothing, and the caller gets a
  refusal and keeps the text. The state comes from the approval queue and
  the engine's own status, never from the screen. Answering a question or
  a permission is not input (Engine permission prompts, #97).
- Claude Code 2.1.352 has no other way into a running `--bg` session, so
  Ithildin opens `claude attach` on a pseudo-terminal. It checks Claude's
  status (`~/.claude/sessions/<pid>.json`) before attaching and again right
  before typing, pastes the text as a bracketed paste and presses Enter.
  The new user message in the transcript confirms delivery; a long paste
  is recorded wrapped in `<pasted_content id="…">`, which the check
  unwraps. Refused before typing, all verified on 2.1.352:
  - control characters other than newlines and tabs: they could end the
    paste and turn the rest into keys;
  - a text that starts with `!`: Claude runs it in the shell with no
    permission prompt;
  - a text that starts with `/`: Claude runs it as its own command
    (verified with `/rename`);
  - a word that starts with `@`: Claude attaches that file without asking,
    outside the session's folders too. An address such as
    `owner@example.com` passes; a file is named in words, and the session
    reads it with its tools and their checks.

  A `#` at the start is an ordinary message. With a permission prompt
  open, the paste, a bare Enter and a pasted `1` were queued, not taken as
  the answer. That is the behavior of one version, so idle-only delivery
  is what keeps it safe.
- A protected session is typed into only while Tunlock holds it under the
  configuration it started with (Protected sessions).
- The caller's key makes a send idempotent: a repeat returns the recorded
  outcome and types nothing; the same key with other text is refused. A
  refusal leaves the key free. If the outcome is unknown (no confirmation,
  or Ithildin stopped while typing), the next send into that session waits
  for the owner's approval, whatever its key. Only a hash of the text is
  kept. Each outcome goes to the log with the agent.

### Protected sessions

A protected session (`protected: true`, #151) runs only through a confirmed
Tunlock route, and Tunlock holds it for its whole life:

- It needs a Claude profile with a Tunlock configuration and a Tunlock with
  `tunlock run --hold` (hunbow-n/tunlock#151). The start is refused with a
  reason when Tunlock is missing (`not_installed`), older (`no_hold`), off
  (`direct`), without a verified exit (`unverified`), unreadable
  (`unreadable`) or on a configuration other than the profile's
  (`config_mismatch`). The decision is Tunlock's own `verdict`, read fresh.
- Claude runs a `--bg` session in a spare process of its own daemon, outside
  the `tunlock run` that launched it, and each tool command in a process
  group of its own (seen on 2.1.352). So before claude starts, Ithildin
  starts an anchor, `ithil session-hold`, under `tunlock run --hold`, and
  records its pid and the hash of the configuration in
  `sessions/<id>.hold`. While the anchor lives, Tunlock refuses direct mode
  and another configuration (`held_runs`).
- When the user ends held sessions in Tunlock (`--end-held`, or End N
  sessions in its app), Tunlock signals the anchor. The anchor freezes and
  kills the session's process and every descendant, found by parent, stops
  the session with `claude stop` (Claude's daemon restarts a killed one
  within seconds) and exits; only then Tunlock removes its rules. The anchor
  looks the session up in `claude agents --json --all` every second; once
  the session's process is gone it stops the session too and lets the hold
  go. It goes by the process, not by the list: a process killed mid-turn
  stays listed with its pid for a while (seen on 2.1.352). A resume first ends the anchor of the earlier run.
- Before each action that may send a request (resume, input, an allow of a
  permission prompt) Ithildin checks that the anchor lives and that Tunlock
  confirms the exit under the hash the session started with. An anchor gone
  while the session runs (killed outright) makes Ithildin stop the session.
  The anchor runs in a process group of its own and outlives a daemon
  restart. A running session without its anchor (killed while the daemon
  was down) is refused: it is stopped and resumed explicitly, which starts
  a new anchor.
- The anchor tracks every process of the session it has seen, by start
  time, and kills those still running before it lets the hold go: a tool
  command that outlives the session's own process (seen on a live run) or
  detaches to launchd (`nohup`, `setsid`) is not found by parent anymore.
  Only processes that run claude count as the session's own (Claude may
  list a pid another program took), and of an earlier look only their
  descendants are kept (Claude may give a process to another session).
- Not covered: a process that is started and detaches within one second,
  between two looks of the anchor; detached processes when the anchor
  itself is killed outright (what it tracked dies with it); and Tunlock's exceptions in
  protected mode: `BYPASS_NETS` and the DNS servers leave through the
  physical interface, so a session reaches them outside the tunnel (seen on
  a live run). Claude's daemon and its spare processes opened no outside
  connections in that run; that is one version's behavior, and the live
  acceptance (#258) checks it again.
- A status check before a start proves nothing about a running process; the
  hold does. What leaves the Mac in each case is measured by the live
  acceptance, #258 (step 15 of Tunlock's `docs/TESTING.md`).
- The hold relies on how Claude Code runs `--bg` sessions, which is not a
  contract. After updating Claude Code, Tunlock or the hold code, run
  `tools/live-hold-check.sh` from the repository (#261). It needs Tunlock
  on and confirmed (`verdict=protected`), nothing held (`held=0`), and
  Claude Code logged in. It never turns protection off or changes the
  route. It builds `ithil` from the tree (`ITHIL=` checks another one).
  Under an anchor it starts two short Haiku sessions in
  `build/live-hold-check`, each running a long `sleep`, and checks that a
  SIGTERM to the anchor ends the session for good (no restart in 30 s) and
  that a SIGKILL to the session's process ends its orphaned tool command.
  Then it removes the sessions, their transcripts and its files, prints
  PASS or FAIL for each scenario, and exits non-zero on any FAIL. A run
  takes about a minute and a half.

### Checking an outcome

A client that lost an answer, or talks to a daemon that restarted, checks
the outcome by repeating the call; it never starts the action another way.

- `start` with the same `op` returns the recorded session: `state` is
  `running`, `failed` (nothing started, the token is revoked) or `unknown`.
  A repeat while the first start runs is refused as in progress. Once the
  record is forgotten (30 days, see Sessions), the same `op` is free and
  starts a new session.
- `send` with the same `key` returns `input: delivered`, or an error that
  names the unknown outcome; it never types the text twice.
- `resume` has no key. Repeated, it returns a session the engine runs as
  is, so a repeat of a resume that ran gets `running`; a prompt to a running
  session is refused, and the session's transcript tells whether the
  earlier prompt arrived.
- `unknown` means the engine may have acted: Claude did not confirm, or
  Ithildin stopped mid-way (`Recover` turns `starting`, `resuming` and an
  input being typed into `unknown` at daemon start). The `error` field says
  which. Nothing retries it on its own: the next resume or send of that
  session waits for the owner's approval, and an unknown start is not
  started again.
- A start that is `unknown` without an engine id is looked up by its name in
  Claude's registry (`ithildin-<id>`, `claude agents --json --all`) on the
  next resume or stop, in the active profile too. Exactly one match gives
  the session its id; otherwise it stays `unknown`, and the owner revokes
  its token if it should not run.
- A resume the engine refuses for a session recorded as `running` makes it
  `stopped` with the engine's reason: the session was lost.
- An engine permission prompt belongs to the hook's open request. When the
  session's process or Ithildin goes away, the request closes, the prompt
  leaves the queue, and a decision made on an old card (the app, Telegram)
  reaches nothing. A prompt of another conversation, an older one included,
  is refused.
- A protected session (#151) keeps `protected` across restarts. A route
  that fails the check before an action refuses it with nothing sent; one
  lost during an input makes it `unknown`. Ithildin never retries through
  another route or directly.

These cases are replayed on a fake engine in
`internal/builtin/sessions_replay_test.go`, without accounts or network.
What the route guarantees for traffic is checked by the live run of #151.

Ithildin does not know who wrote the text it types. An agent system uses
this channel only for the owner's tasks; a message from one agent to
another goes back as the result of that agent's tool, not as typed input.

## Rules

The decision depends on what the action grants, never on the tool name or on
a "confirmed" argument from the model. Rules are checked deny → ask → allow;
the first match decides. No decision before the approval timeout denies.

The rules live in `internal/rules` as one ordered table with a name per
rule; the name goes to the log and the approval prompt. An unknown action,
engine or mode never falls through to allow.

Capability of a session, the highest of its parameters:

| Level | Parameters |
| --- | --- |
| 1 | No shell, or every command asks the owner (Claude `--restricted` with a token scoped to `chats` and `ithil` only: any other MCP server may run commands) |
| 2 | Shell in a sandbox without loopback network |
| 3 | Shell with network as the user (Claude `manual`/`default`, `acceptEdits`, `auto`, `plan`, `dontAsk`; Codex with network) |
| 4 | No checks: Claude `bypassPermissions`, Codex `danger-full-access` with `approval_policy=never`, ACP auto-approve; any engine or mode the table does not know, and Claude without an explicit mode |

Claude `dontAsk` is level 3: it still runs whatever the user's settings
allow, Bash included. Only Claude has an adapter so far; other engines are
level 4 until theirs is added with a checked mapping. Mode names follow
Claude Code 2.1.352.

A level is a promise the adapter keeps, not only a reading of the request.
Settings outside Ithildin can raise it: a `defaultMode` of
`bypassPermissions` in `~/.claude/settings.json`, allow rules, and hooks
and allow rules in the folder's `.claude/settings.json`, which an agent
with write access to that folder can plant. So the adapter:

- takes a closed set of parameters (engine, mode, restricted, folder, extra
  folders, scopes) and passes nothing else that changes what the session
  may do (allowed tools, extra settings, agents, plugins, hooks), except
  its own permission hook (Engine permission prompts);
- always passes the mode, and below level 4 disables `bypassPermissions`
  in the session's `--settings` file
  (`permissions.disableBypassPermissionsMode`);
- passes `--strict-mcp-config`, so the session reaches MCP only through
  its own Ithildin token, not the folder's `.mcp.json`;
- loads user settings only (`--setting-sources user`), never the
  folder's settings or skills, for every session: a resume cannot pass
  flags, so a session started by the calling token and later resumed
  for an agent would otherwise reload what that agent planted. Settings
  passed with `--settings` and managed settings still apply. Claude Code
  2.1.352 keeps both flags on a resume without flags;
- starts the session in the folder with symlinks resolved, as checked.

Default table:

| Action | Initiated by the calling token | Initiated by an agent (`for_agent`) |
| --- | --- | --- |
| Read sessions | allow | allow |
| Issue a child token | allow (narrowed) | allow (narrowed) |
| Send input, stop | allow | allow |
| Send input after an unknown outcome | ask | ask |
| Resume after an unknown outcome | ask | ask |
| Resume with the same or narrower parameters | allow | allow |
| New session, level ≤ 3, folder inside roots | ask | ask |
| Widen mode, folder, engine, level or scopes on resume | ask | deny |
| Level 4, new or resumed | ask | deny |
| Level above the agent's own session | — | deny |
| Folder outside the allowed roots | deny | deny |
| Resume of a session Ithildin has no record of | deny | deny |

Rules are checked deny → ask → allow, so a resumed level 4 session asks
even with the same parameters.

Allowed roots are the initiator's project restriction (`ithil agent
projects`, or the picker in the app): a session's folder and every extra
folder must be a root or lie under one, with symlinks and `..` resolved; a
folder that does not exist is outside. A token without a project
restriction has no roots and cannot start sessions until the owner sets
its projects. Listing what is allowed fails safe: a forgotten folder only
refuses a start, while a list of what is forbidden misses places nobody
thought of.

Scopes wider than the initiator's are refused by issuing itself. An agent
as the initiator gets no level above that of its own session; for a token
without a session the ceiling is level 4, which asks.

A call with a system's token does not prove the owner is present: any
process that can read that token can make it. So new sessions ask even
then, until #86 proves presence.

Default limits: 5 new sessions per hour and 10 running sessions per
top-level token, with its descendants counted. Start and resume requests
waiting for approval count against both, so an agent cannot flood the queue
until the owner approves without reading. The caller rechecks the limits
after approval and takes the slot at once, so two approvals cannot pass
one free slot. Going over rejects the action and logs it.

## Engine permission prompts

Engine prompts guard shell commands and edits, which matters more than MCP
approvals. For sessions Ithildin starts they go to the Ithildin approval
queue with the session bound, masked arguments and the same decision paths
as other approvals (the app, the Telegram control chat). Sessions the user
starts are not changed.

Claude Code, verified on 2.1.352 (#97):

- The session's `--settings` file (mode 0600, next to its `--mcp-config`
  file, rewritten on every resume, which rereads it) holds an HTTP
  `PermissionRequest` hook to `POST /hooks/claude/permission` on the daemon
  with the session's token. The hook waits while the call is in the queue
  and gets `allow` or `deny` with the reason.
- The hook has `onFailure: "block"` (Claude Code 2.1.295 or later): an
  error, a refused token, an answer other than 200 or an unreachable daemon
  denies the call, never runs it. Its timeout (330 s) is longer than the
  approval timeout (5 min), so no decision in time is a deny from the queue.
- Before a start or a resume, Ithildin runs `claude --version` with the
  session's binary and profile and refuses, starting nothing, a version
  older than 2.1.295 or one it cannot read (#249): an older Claude may not
  know `onFailure` and fall back to its own prompt, which nobody sees in a
  `--bg` session.
- The hook input has no tool call id. The token names the Ithildin session;
  its `session_id` must be the transcript the session's live process runs
  (`claude agents`), so a token cannot put its prompt on another session's
  card. A subagent's prompt carries its parent's `session_id`. The call
  shows on that card as a pending approval, server `claude` and the tool's
  name. The token's scopes do not apply to a prompt; a
  revoked token denies it.
- The decision is about the input Claude holds: `allow` goes back without
  `updatedInput`, so the queue's masked preview cannot change what runs.
  `ExitPlanMode` needs its input back with the allow and gets it.
- When the session stops or the turn is interrupted, Claude closes the
  hook's request and the call leaves the queue.
- A protected session (#151) passes the route check of an input before an
  allow goes back; if it fails, the call is denied. A deny needs no route.
- `AskUserQuestion` is an owner question, not an approval (#247). It waits
  in the queue as a question: the app gets each text of its questions and
  options masked as approval arguments are, and answers it at
  `POST /api/approvals/{id}/answer` with one reply per question: the
  indexes of the chosen options and the owner's own text (Claude's own
  prompt always offers one too). Indexes, not labels: the labels the app
  sees may be masked. The daemon checks the replies against the options
  (every question answered, one answer to a single choice) and goes back
  with `allow` and `updatedInput`: the questions exactly as Claude sent
  them plus `answers` (question text → the chosen labels and the text,
  joined with `", "`, verified on 2.1.352). A plain allow of a question
  (the CLI, an older app) is refused; a deny or no answer before the
  timeout denies it. A question with no questions, or two with the same
  text (the answers are keyed by it), is denied before the queue.
- The Telegram control chat shows a question with only a Deny button and
  asks to answer in the app; answering questions there is a later issue.
- Claude still draws its prompt in the session while the hook waits, so
  `claude attach` can answer it with keys. Ithildin never does, and its
  input refuses a session that waits for a decision. An answer typed there
  wins and leaves the hook's request open, so while the call is queued the
  daemon checks every 2 s that Claude still waits (its status `waiting`);
  once it saw the wait and then misses it twice, the call leaves the queue
  and the log says it was answered in the session. With two prompts open
  at once, the answered one stays until the other is answered.
- A call to Ithildin's own MCP tools asks twice when the tool's server asks
  for approval in Ithildin (`ithil__remember` always does): first Claude's
  prompt through the hook, then Ithildin's own approval of the MCP call.
- Sessions started before this change have no hook until they are started
  again.

ACP `session/request_permission` and Codex app-server approvals will arrive
at the daemon, which owns those processes.

Pressing keys in `claude attach` (as `agents_office` did) is not an approval
channel: Ithildin never answers prompts on its own, and no client answers
them without a decision in the approval queue.

## Native chat

The chat inside Ithildin (#152) talks to Claude Code over its print-mode
protocol, not through `--bg` and `claude attach`: `claude -p
--input-format stream-json --output-format stream-json`, a child of the
daemon. It streams partial replies, takes input as protocol messages
(no `/`, `!` or `@` limits of a typed paste), interrupts one turn and keeps
the process, and asks `AskUserQuestion` through the host. Sessions agents
start through `sessions` stay on `--bg`. Decided by the spike #32 on Claude
Code 2.1.352; its findings set these rules:

- One approval channel: the daemon is the SDK host
  (`--permission-prompt-tool stdio`) and answers each `can_use_tool` from
  the approval queue. The session gets no `PermissionRequest` hook: with a
  hook and a host both, Claude asks both at once and takes the first
  answer, so an allow can beat a deny. Without a host, print mode denies
  every prompt, and a closed stdin denies the one waiting.
- A user or plugin `PermissionRequest` hook would race the host the same
  way, so the chat refuses to start with one. Hooks of every settings
  source come from the process (`get_settings`, its `effective.hooks`); a
  plugin's hooks are not among them, so before the start Ithildin reads
  each enabled plugin with `claude plugin details`, which resolves every
  form a plugin declares hooks in, and refuses when it cannot read them.
  A `PreToolUse` hook that allows a call itself skips the prompt and the
  queue, as it does in a terminal: that is the user's own setting.
- A settings file that fails validation is ignored without an error in
  print mode, so the daemon checks the process, not its files. Before the
  first turn (`system/init` comes only with a turn) it asks `initialize`
  for the version and permission mode, `mcp_status` for the MCP servers
  and `get_settings` for the hooks, and ends the process on a mismatch: an
  older Claude Code than 2.1.352, another mode, servers other than the
  requested ones, or a `PermissionRequest` hook.
- Print mode skips the folder trust dialog, so Ithildin starts a chat only
  in a folder Claude already trusts (`hasTrustDialogAccepted` in the
  profile's `.claude.json`); a folder inside a trusted one is trusted, as
  Claude itself treats it. Ithildin never trusts a folder itself.
- Claude does not stop a second writer: two processes resuming one thread
  both write, and the transcript forks. A thread live elsewhere (in
  `chats__active`: a terminal, a `--bg` session, another chat) opens read
  only, with continue in a terminal or `--fork-session`; the daemon runs at
  most one process per thread. A resume from outside while the chat runs
  cannot be prevented, only seen in `chats__active` and shown.
- A protected chat (#151) runs under `tunlock run --hold`, and that is not
  enough alone: a tool command runs in a process group of its own and,
  after Claude's process is killed, goes on and finishes its work. The
  anchor `ithil session-hold` tracks and ends the chat's processes as it
  does for `--bg` (Protected sessions).
- A daemon restart closes the chat's stdin. A turn with an unknown outcome
  is never repeated on its own; the chat continues only by an explicit
  `--resume`, which keeps the thread id and its history.

How the daemon runs it (#274):

- A chat is the owner's, started from the app through the admin API, and
  is kept in the vault apart from `sessions` records (`chats`), so the
  `sessions` tools, their limits and the permission hook never reach it.
  Its token is a child of the token the Claude of its profile uses for
  Ithildin, with the same scopes: the chat reaches what that Claude does.
  Without that integration the start is refused. The token's MCP config
  (`sessions/<id>.mcp.json`, mode 0600) exists only while the process runs;
  a stopped or failed chat unchanged for 30 days is forgotten and its
  token revoked.
- Claude gets the thread id before the first turn (`--session-id`, or
  `--resume` to continue) and the name `ithildin-<id>`, so
  `chats__active` shows the chat with its agent. A permission prompt or a
  question waits in the approval queue bound to `claude:<thread>`; an
  interrupt withdraws it.
- Before a resume the daemon checks that no process writes the thread: none
  of its own chats, and no session in `chats__active` (a process left from
  before a daemon restart included). With the chat archive off it cannot
  see that and does not continue a thread.
- The app gets the run's events (`GET /api/chat/{id}/stream`, from
  `after`), every string masked like the archive. Claude echoes the
  owner's messages (`--replay-user-messages`), so the stream has both sides
  in order. Text that streams in goes out as `chat_text` (`append`, or
  `replace` when masking changed what was shown): an unfinished last word
  and an end that begins a known secret wait for the rest, so a secret
  never shows in part. A tool's input does not stream; it comes whole with
  the assistant message. A start that fails leaves no record and no
  token. Earlier events that no longer fit (16 MB) give
  `chat_gap`; the history before the run comes from the archive.
- Admin API: `GET`/`POST /api/chat` (list, start or continue a thread from
  the archive), `POST /api/chat/{id}/resume`, `/input`, `/interrupt`,
  `/stop`. An input while a turn runs is refused; an input whose outcome is
  unknown (502) is not repeated.
- A protected chat starts its anchor before Claude, as a `--bg` session
  does; the anchor finds the chat by its name, and a print-mode chat has no
  id for `claude stop`. Before each turn and each allow the daemon checks
  the route (refused input: 409, nothing sent). An anchor killed outright
  kills the chat; it continues only by an explicit resume, which starts a
  new anchor.

## What an agent system keeps

The system owns its model and storage. Rules from #73 that apply to any
system:

- An agent's identity is stable while its sessions change (a copy on
  `--resume` of a running session, a new file after `/clear`, a new engine);
  the system maps its agents or runs to agent ids and to the sessions
  Ithildin reports. A system that starts short runs gives each run its own
  child token and revokes it when the run ends.
- Agent text is data, not the owner's voice: session input carries only tasks
  the owner created; messages from other agents arrive as a tool result with
  the sender marked; tasks one agent assigns another state their origin;
  shared memory written by agents is inserted fenced and attributed.
- Task states, if the system needs them, follow A2A (`submitted`, `working`,
  `input-required`, `auth-required`, `completed`, `failed`, `canceled`,
  `rejected`).

Without Ithildin the system either works on its own as before or shows that
Ithildin is not running and how to start it.

# Chat archive

Goal: keep every agent conversation, grouped by project, searchable from
anywhere (app, CLI, MCP), and resumable in its own agent.

## Sources

| Agent | Where | Notes |
| --- | --- | --- |
| Claude Code | `~/.claude/projects/<dir>/<session>.jsonl` | Deletes sessions older than `cleanupPeriodDays` (30 by default); the archive keeps them |
| Codex | `~/.codex/state_5.sqlite` (threads, projects), `thread_history_1.sqlite` (items), `session_index.jsonl` (display names), legacy `sessions/**/rollout-*.jsonl` | Most threads exist only in `thread_history_1.sqlite`; Codex copies of Claude sessions are merged |
| Qwen Code | `~/.qwen/projects/<dir>/chats/*.jsonl` | Gemini-style parts |
| OpenCode | `~/.local/share/opencode/opencode.db`: `session_v2`, `session_message`, `session_part` | 2.x tables, which also hold migrated 1.x sessions; since 2.4 assistant content lives in `session_part` |
| DeepSeek Harness | `~/.dsh/sessions/<project>/<session>/session.v4.jsonl.zstd` | Event log in concatenated zstd frames, header line first; a torn last frame of a live session is skipped. Only the v4 format is read. Running: a process holds `session.lock` open (`lsof`); the last frames give the state. Resume opens the app: `dsh://` cannot open one session yet, and headless continues a session only one message at a time |
| Antigravity | `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl` (fallback `transcript.jsonl`), `conversation_summaries.db` | Prefers untruncated `transcript_full.jsonl`; reads `Cwd`, `Title` and `Parent` from `conversation_summaries.db` when present. Resumed with `agy --resume <id>` |

Projects: an enclosing git repository (with git worktrees resolved to the
main repository root through `commondir`, and symlinks normalized on macOS)
takes priority over a Codex project root, else the folder itself, else
`"(none)"` when empty. Archival threads whose folder was deleted from disk
keep their existing project on regrouping.

## Project-scoped tokens

An agent token can be restricted to one or more canonical project roots
(`projects` on the token, orthogonal to tool `scopes`; empty on a root token
means unrestricted for backward compatibility):

- All archive tools (`chats__search`, `chats__list_projects`,
  `chats__list_threads`, `chats__get_thread`, `chats__resume`,
  `chats__status`) and `ithil__status` filter strictly to the token's
  effective allowed projects before `LIMIT` and before reading messages or
  generating resume commands. Foreign projects and threads return the same
  not-found error (`no project ...` / `no thread ...`), and restricted status
  responses omit global `last_sync` counters and errors.
- `chats__active` and `GET /events` filter running sessions by canonical
  `ProjectKey`; sessions with an unknown project (`""` or `"(none)"`) are
  hidden from restricted tokens (fail-closed) and appear once their project
  becomes known. Cross-project approval fallback matching by tool name is
  blocked.
- Changing a token's (or any ancestor's) `projects` immediately closes its
  `GET /events` stream so the client reconnects with a clean snapshot.

## Source-scoped tokens

An agent token can also restrict which chat sources (`claude`, `codex`, `qwen`,
`opencode`, `dsh`, `antigravity`) it sees (`chat_sources` on the token,
orthogonal to tool `scopes` and `projects`; empty on a root token means all
sources for backward compatibility):

- Prefixing a source with `-` (e.g. `["-codex"]`) denies only those sources
  while keeping future sources visible; positive names (e.g. `["claude",
  "qwen"]`) form an allowlist. Denies always override allows.
- Child tokens inherit their parent's source restrictions (including children
  issued earlier) and can only narrow them; an empty intersection evaluates to
  deny-all.
- Filtering applies consistently across `chats__search`, `chats__list_threads`,
  `chats__list_projects`, `chats__get_thread`, `chats__resume`, `chats__status`,
  `ithil__status`, `chats__active`, and `GET /events`. Restricted status calls
  omit global `last_sync` counters/errors, direct lookups by ID return `no
  thread ...`, and changing a token's (or ancestor's) `chat_sources` closes
  open `GET /events` streams immediately.
- FTS long-message deduplication is scoped per `(project_id, source)` so an
  identical pasted block in a denied source does not hide a matching thread in
  an allowed source (applies to newly imported/updated threads).

## Storage

- One SQLite file, `chats.ith`, encrypted page by page (Adiantum VFS, key
  derived from the vault key with HKDF), files `0600`.
- Message texts of a thread are packed in order into ~512 KB chunks and
  zstd-compressed together; images are stored once per content.
- Injected instructions and context are stored but not indexed. Secrets are
  replaced by placeholders in the index and in everything returned.

## Search

- FTS5 with a custom tokenizer: lower case, `ё`→`е`, Snowball stems for
  Russian and English. Stop words are dropped from queries.
- BM25 over three columns, weighted user 4 : assistant 1.5 : tools 0.5, plus
  thread titles ×6, a gentle recency boost and a bonus for several matches.
- All words must match; if that gives fewer results than asked, threads
  with some of the words follow, marked partial.
- The calling agent can pass `variants` (synonyms, the other language).

## Running sessions

`chats__active` (and `GET /api/sessions` for the app) lists agent sessions
running now, without message text.

`key` (`<source>:<id>`) names a session from its first appearance and stays
the same while it runs; `claude --resume` keeps it, Claude Code's `/clear`
starts a new session with a new key in the same process. It works as
`thread` in `chats__get_thread` and `chats__resume` once the session is
archived, and finds the same thread as its numeric `thread`. `thread` (the
archive id) and `title` are absent until then: when a session not yet in
the archive writes something, the daemon starts its archive sync early,
at most once per write and 5 s after the previous sync, so they usually
appear within seconds instead of at the next minute's sync. A Claude Code
session has nothing to archive before its first message. For a running
session not archived yet, `chats__get_thread` and `chats__resume` answer
`not archived yet` instead of `no thread`, to a token that may also call
`chats__active`. Reading sessions never waits for that sync.

A session whose MCP call waits in the
Ithildin approval queue has `state: waiting`, `activity: approval`,
`approval` (the request id) and `request`:

| Field | Meaning |
| --- | --- |
| `id` | Request id, the same as `approval` |
| `agent` | Name of the Ithildin token that made the call, for example `office/e7` for a token an agent system issued |
| `server`, `tool` | Ithildin server and its tool, without the agent's `mcp__<alias>__` prefix |
| `args` | Arguments as JSON text: secrets (key formats and vault values) masked, cut to 500 characters |
| `created`, `expires` | When the request arrived and when it is denied as a timeout |
| `open_url` | `ithildin://approval/<id>`: opens the request in the Ithildin window, where the user decides. The link only shows the request and takes no decision parameters; for a decided or expired id the window shows the Approvals section with a note |

Claude Code sends each MCP call with its `tool_use` id
(`_meta["claudecode/toolUseId"]`), so the request goes to the session whose
transcript, or one of its subagents' transcripts, holds that id. Other agents
send no session id; their request goes to the session whose running tool has
the same agent-facing name. The first match is kept while the request waits,
so the mark stays when Claude Code moves a long call to the background and
runs the next tool. One request marks one session, and a session shows one
request at a time. `GET /api/approvals` shows the kept match as
`session: "<source>:<id>"`; the field is absent until a session is found.

`pid` is the agent process; for Codex and DeepSeek Harness, the process
that holds the session file open. `host` names the app the session runs
under, found by walking up from `pid` on macOS: the nearest ancestor inside
an `.app` bundle, the outermost bundle when they nest (`IntelliJ IDEA`,
`Terminal`, `Visual Studio Code`; Codex started by the ChatGPT app shows
`ChatGPT`), else `tmux` or `screen` when the chain passes one, else the
session's `TERM_PROGRAM` (iTerm2 runs shells under a server outside its
bundle). The field is absent when nothing matches, for Qwen (no process)
and outside macOS. Windows and tabs inside an app are not told apart: an
IDE's terminals share one parent process.

### What a session waits for

`waiting_for` tells what the agent needs from the user, when its source
shows it:

| Value | When |
| --- | --- |
| `permission` | `activity: user`: the agent asks to allow a tool call. `ask` holds `tool` and `args` (JSON text with secrets and personal data masked, cut to 500 characters) when the tool is known |
| `question` | `activity: user`: the agent asks a question (Claude Code AskUserQuestion or an MCP server asking for input). The question text is not shown here (#99) |
| `input` | `state: paused`: the turn is over and the agent waits for the next task |

Without `waiting_for` the source does not tell, for example a Claude Code
dialog that is neither a prompt nor a question. With `activity: approval` the
field is absent: `request` tells what waits.

| Agent | `permission` | `question` | `input` |
| --- | --- | --- | --- |
| Claude Code | Yes, with `ask`. The `waitingFor` reason in `~/.claude/sessions/<pid>.json` (2.1.323: `permission prompt`, `sandbox request`, `worker request`), or the newest tool call when the reason is absent. A subagent's prompt names the tool from its own transcript | Yes: reason `input needed`, or AskUserQuestion as the newest tool call | Yes |
| Codex | No: the rollout does not record approval prompts | No: `request_user_input_async` returns at once and does not stop the turn | Yes |
| DeepSeek Harness | Yes, `ask` with the tool, without arguments | No | Yes |
| Qwen | No: a session is only guessed from recent writes | No | No |
| OpenCode | Running sessions are not detected | | |

`ask` shows only the newest tool call: of several parallel calls, a prompt
for an earlier one shows no `ask`.

`state_since` (RFC 3339) is when the session entered its current `state`,
`activity` and `waiting_for`, and holds while they stay. Claude Code: the
registry's `statusUpdatedAt`, or the transcript event that started the
current activity while working. Codex: the rollout event that decided the
state. An approval: when the request arrived. Otherwise the last write. A
change and its return between two calls is not seen.

### Events

A client that shows sessions can subscribe instead of polling
`chats__active`: `GET /events` on the daemon address, with the same
`Authorization: Bearer <agent token>` as `/mcp`. The token needs the
`chats` scope (`chats`, `chats:active` or `*`); otherwise the answer is 403,
and 503 when the chat archive is off. The token is checked again every 2 s,
so a revoked token ends the stream. A browser `EventSource` cannot send the
header; use a client that can.

The answer is a server-sent event stream. On connect it sends every running
session, then one event per change:

```text
event: session
data: {"session":"claude:<id>","key":"claude:<id>","state":"waiting","thread":1234,"activity":"approval","state_since":"2026-12-12T10:00:00Z","approval":"<id>"}
```

| Field | Meaning |
| --- | --- |
| `session`, `key` | `<source>:<id>`, the same as `key` in `chats__active`; `session` stays for older clients |
| `thread` | Archive id, as in `chats__active`; absent until the session is archived |
| `state` | `working`, `waiting`, `paused`, or `ended` when the session is gone |
| `activity`, `tool`, `waiting_for`, `state_since`, `approval` | As in `chats__active`; absent when empty |

An event carries ids and state only: arguments (`ask`, `request`), titles
and paths come from `chats__active`. A change of `last` or the title alone
sends nothing; the thread being archived sends the session again with
`thread`, so a client gets the link without polling, Qwen included. An
approval is part of its session's state: a new request
sets `state: waiting`, `activity: approval` and `approval`, and its decision,
timeout or cancellation sends the session's next state; whether it was
allowed is not told. A request whose session is not found sends nothing, as
in `chats__active`. One session open in several processes (Claude Code
resumed in two terminals) is one entry: it carries the state of the copy
that `chats__active` lists first (waiting, then working, then paused; the
newest started first), and `ended` comes when the last copy ends.
`chats__active` lists each copy with its `pid`. A quiet stream gets a
`: ping` comment every 25 s. After a reconnect the stream starts with the
full list again.

A token that also has `ithil:agent_approvals` (an agent system's backend,
see [OFFICE.md](OFFICE.md#delegated-tokens)) gets the calls of its own token
and the tokens it issued that wait for approval, whether or not a session is
found for them. The stream sends the whole list on connect and again each
time it changes, `[]` when nothing waits; items are the same as `request` in
`chats__active`, with `agent`, the token's name:

```text
event: approvals
data: [{"id":"<id>","agent":"office/qwen-1a2b3c","server":"gitlab","tool":"create_issue","args":"…","created":"…","expires":"…","open_url":"ithildin://approval/<id>"}]
```

The daemon checks sessions only while a client is subscribed: every 2 s and
at once when the approval queue changes, one check for all clients. A client
that falls 256 events behind is disconnected and can reconnect. MCP
notifications are not used: the daemon serves MCP without sessions
(`Stateless`), where the GET stream is not available.

The app subscribes the same way with the admin token: `GET /api/events`
shares that one check. It sends `event: sessions` with the whole list in
the format of `GET /api/sessions`, on connect and on each change; a change
of `last` alone sends nothing. The list is whole rather than per key
because one session open in two processes gives two rows with one key
(#271). The app holds the stream only while the Overview is open, so with
the window closed the daemon does not check sessions. A daemon without the
stream (404) is polled every 3 s instead; 503 means the archive is off.
Approval notifications keep using `GET /api/approvals/wait`: they must
arrive with the window closed and include requests without a session.

## Measurements (this Mac, 2026-12-02)

Archive: 550 threads (Claude 47, Codex 484, Qwen 19), 24 projects, 95k
messages, 298 MB of text and images.

| Metric | Value |
| --- | --- |
| Archive size | 113 MB stored data, file 170 MB (incl. index) |
| First import | 32 s, peak RSS ~495 MB, once |
| Incremental sync | 0.2–0.4 s, every minute |
| Daemon RSS, idle | ~140 MB |
| Search latency | p50 13 ms, p95 27 ms (300 queries) |
| Known item, 3 words from your message | top-1 86 %, top-5 97 % |
| Known item, 2 words from the title | top-1 86 %, top-5 96 % |
| Same, one word misremembered | top-1 62 %, top-5 87 % |

Reproduce: `go run ./tools/chatbench -db /tmp/a.db "query"` then
`go run ./tools/chateval /tmp/a.db`.

## Not done yet

- Vector (semantic) search: lexical search plus agent-provided variants
  covers the tested cases; add `sqlite-vec` with a small local model only
  if real misses show up.
- Imports of claude.ai and ChatGPT exports.
- Continuing a thread in a different agent (handoff summary).

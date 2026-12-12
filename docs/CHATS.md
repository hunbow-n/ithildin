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

Projects: the Codex project whose root contains the folder, else the git
repository, else the folder.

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
running now, without message text. A session whose MCP call waits in the
Ithildin approval queue has `state: waiting`, `activity: approval`,
`approval` (the request id) and `request`:

| Field | Meaning |
| --- | --- |
| `id` | Request id, the same as `approval` |
| `server`, `tool` | Ithildin server and its tool, without the agent's `mcp__<alias>__` prefix |
| `args` | Arguments as JSON text: secrets (key formats and vault values) masked, cut to 500 characters |
| `created`, `expires` | When the request arrived and when it is denied as a timeout |

MCP calls carry no session id, so a request is matched to the session whose
running tool has the same agent-facing name; one request marks one session.

### Deciding a request from a client

A token with the approver right (off by default; the user turns it on in the
app under Agents → Tokens, or `POST /api/agents/{id}/approver` with
`{"on": true|false}`) also sees two tools:

- `approvals__list`: every waiting request, oldest first, with `id`, `agent`,
  `server`, `tool`, `args` (masked and cut as above), `created`, `expires`.
- `approvals__decide` with `id` and `allow`: answers it as the app would; the
  waiting agent gets the same result.

The first decision wins: the request leaves the queue for the app and every
client, and a later decision gets "already decided or expired". A request made
with the same token (or an agent of the same name) is refused: only the user
decides it in the app. Integration tokens (`claude`, `codex`, … and their
`-proxy` tokens) cannot get the right, because AI agents use them. The
`approval` event in the activity log has `decided_by`: `app` for the admin
token (the app or `ithil approvals`) or `agent:<name>`. Turning the right off
or revoking the token applies to the next MCP request.

Whoever holds the token can decide for you, so give it only to a client where
you decide yourself and keep its scopes narrow, for example `chats,approvals`.
Its holder must not be an AI agent that could act on instructions in tool
output.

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

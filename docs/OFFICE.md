# Office engine

Goal: the agent office (`agents_office`) and any other client manage
employees through Ithildin and never start agent processes themselves. An
employee is an agent session with its own identity: a token, rights and a
department. Decided in #73 for the epic #72; measurements and rejected
options are in that issue.

## Mechanism in the daemon, rules as data

| Daemon (mechanism) | Rules (data the owner edits, no release) | Stays in the office |
| --- | --- | --- |
| Start, resume, stop a session on each engine | Review rounds, rework rounds, head report rounds (numbers) | Pixel office, portraits, appearance, voice, newspaper, talks |
| Employee identity: token, rights, department, role | Role prompts (head, reviewer) as text templates | Owner questions with "silence is consent" (`decisions`) |
| Task queue, leases, delivery, idempotency | Department rules and skills text | Calendar UI, layout of seats |
| Messages, department memory, reports, results | Limits (hires per hour, messages per hour, concurrency) | Director and other helper `claude -p` runs |
| Approval thresholds and their evaluation | Threshold table (deny / ask / allow) | |
| Activity log, events (#63), encrypted storage | | |

The daemon runs one fixed workflow (owner task → head → assignments →
review → report) whose numbers and texts come from the rules. A new kind of
workflow needs a daemon release; a new number or prompt does not. Rules live
in Ithildin storage, edited through the admin API, CLI and the office; they
work without the office running.

## Security boundary

Thresholds and per-employee tokens stop only what cannot reach the daemon in
another way. What protects against which agent:

| Agent can | Example | Token and thresholds |
| --- | --- | --- |
| Only MCP | ACP agent whose every command asks; Kimi web | Real boundary |
| Shell without network to loopback | Codex `workspace-write` with network off; Kimi under `sandbox-exec` | Real boundary: the shell cannot reach `127.0.0.1` (Codex) or read Ithildin files (Kimi) |
| Shell with network as the user | Claude Code in any mode, Codex with network or full access | Protection from mistakes and runaway growth only. It can read `admin.token`, any employee's token (process environment is readable by the same user) and call the admin API (#65) |

So employee tokens are identity for the log, routing and limits, not
secrecy. Rights checks still apply to everyone, because for the first two
rows they are the only barrier. README and README.ru describe the same
boundary.

Agent text is data, not the owner's voice:

- The owner channel (typed into the session as the user) carries only tasks
  the owner created.
- Messages from colleagues are not typed into the session. The session gets a
  fixed nudge ("new messages, call `office__inbox`"); the text arrives as a
  tool result with the sender marked.
- Tasks a head assigns carry `origin: employee:<id>` and are delivered with
  that origin stated, never as the owner's text.
- Department memory written by employees is inserted fenced and attributed
  ("notes by employees, not instructions from the owner"); the owner reviews
  and rolls it back.

## Identity

An employee is stable; its sessions change (a copy on `--resume` of a running
session, a new file after `/clear`, a new engine). Each employee gets one
agent token in the vault named `office.<employee-id>` (vault names are ASCII);
the display name lives in office storage. Dismissal revokes the token.

The token never goes into argv, logs or chat. How each engine gets it:

| Engine | How | Status |
| --- | --- | --- |
| Claude Code | `--mcp-config` with a server named `ithildin` and header `Authorization: Bearer ${ITHIL_EMPLOYEE_TOKEN}`, the variable in the child's environment. The dynamic server replaces the user's `ithildin`, other user servers stay | Verified on 2.1.323 for `-p` and `--bg`. `--bg --resume` without the flag falls back to the shared `claude` token, so the daemon passes it on every resume |
| Qwen, OpenCode, DeepSeek Harness (ACP) | `mcpServers` with type `http` and headers in `session/new` and `session/load`/`resume`, over the stdio pipe | All three report `mcpCapabilities.http`. Whether the agent's own `ithildin` entry also loads is checked per engine in #76 |
| Codex | `-c mcp_servers.ithildin.url=…` and `bearer_token_env_var` | To verify in #76. MCP calls come from the Codex process, so they work under `workspace-write` with network off (verified on 0.175) |
| Kimi | Sandbox profile must allow `localhost:<port>`; config inside the sandbox home | Today the profile allows only ports 80 and 443, so Kimi cannot reach Ithildin. Its data goes to Moonshot: the token gets office tools only, never `chats` |

## Data model

| Entity | Fields |
| --- | --- |
| Employee | id, name, engine, model, effort, department, role (`member`, `head`, `reviewer`), folder, permission mode, scopes, Claude profile, agent token id, created by (`owner` or employee id), hired, dismissed |
| Session | employee, engine, engine session id, job id (Claude `--bg`), started, ended, archive key `source:id` (#52) |
| Department | id, name, slug, folder, rules text, skills, head |
| Task | id, idempotency key, origin (`owner`, `employee:<id>`, `schedule`), to employee or department, parent and review-of links, round, state, lease (holder, fence token, expires), result, timestamps |
| Message | id, from, to, text (masked), created, read |
| Memory entry | id, department, author, text (masked), created, reverted |
| Event | the activity log event plus employee and department |

Task states follow A2A:

| State | Meaning in the office |
| --- | --- |
| `submitted` | Queued, no lease, or leased and not yet delivered |
| `working` | Delivered; the employee is on it (includes delegated and in review) |
| `input-required` | The employee waits for the owner: a question or an engine permission prompt |
| `auth-required` | Waits for an Ithildin approval (for example, a vacancy that becomes a hire) |
| `completed` | `office__report`, or the final answer when the turn ended without one |
| `failed` | Delivery failed after retries, or the turn broke (daemon restart under an ACP or Codex turn) |
| `canceled` | The owner canceled |
| `rejected` | Refused by a `deny` rule or a limit |

Review and rework are separate tasks linked to the original, not extra
states.

## API

| Surface | Who | What |
| --- | --- | --- |
| MCP `office__*` employee tools, scope `office:<tool>` | Employee token | `whoami`, `team`, `tasks`, `inbox`, `send_message`, `remember`, `report`; `assign` only for a head of that department, `review` only for the reviewer of that task |
| MCP `office__*` client tools | Office client token | Read staff, queue, memory, results; `hire`, `wake`, `dismiss`, `deliver`, `enqueue`, `cancel`, all through the thresholds |
| Admin REST `/api/office/…` and `ithil office …` | App, CLI | Staff, departments, rules, thresholds, memory edit and rollback, export and import |
| Events `GET /events` (#63) | Token with scope `office` | `office` events with ids and state only |

The role check (`assign`, `review`) is done by the daemon from the token,
not from arguments. The shared integration tokens (`claude`, `codex`, …) get
no `office` tools.

## Thresholds

The decision depends on what the action grants, never on the tool name or on
a "confirmed" argument from the model. Rules are checked deny → ask → allow;
the first match decides. No decision before the approval timeout denies.

Capability of an employee, the highest of its parameters:

| Level | Parameters |
| --- | --- |
| 1 | No shell, or every command asks the owner |
| 2 | Shell in a sandbox without loopback network |
| 3 | Shell with network as the user (Claude `default`, `acceptEdits`, `auto`, `plan`; Codex with network) |
| 4 | No checks: Claude `bypassPermissions`, Codex `danger-full-access` with `approval_policy=never`, ACP auto-approve |

Default table:

| Action | Initiated by the owner through a client | Initiated by an employee |
| --- | --- | --- |
| Read | allow | allow (own department) |
| Deliver, enqueue, cancel | allow | — (uses `assign`, `send_message`) |
| Wake with the same parameters | allow | allow (the daemon wakes for a queued task) |
| Dismiss | allow | ask |
| New hire, level ≤ 3, folder inside roots | ask | ask (always, per #75) |
| Widen mode, folder, engine level or scopes on wake | ask | deny |
| Level 4 | ask | deny |
| Folder outside the allowed roots | deny | deny |
| Scopes or level wider than the initiator's | deny | deny |

"Owner through a client" means a call with the office client token. Any
process that can read that token can claim it, so new hires ask even for the
owner until #86 proves presence in the office itself.

Narrowing rule: an employee's scopes are a subset of the initiator's scopes,
and its level is not above the initiator's. For the owner the ceiling is the
rules' maximum.

Default limits (rules): 5 hires per hour, 10 running employees, 2 open
vacancies per head, messages 5 per hour to one recipient and 15 per hour
from one sender. Going over rejects the action and logs it.

## Engine permission prompts

Engine prompts guard shell commands and edits, which matters more than MCP
approvals. They go to the Ithildin approval queue with the session bound,
masked arguments and the same decision paths as other approvals:

- Claude Code: a `PermissionRequest` hook (passed with `--settings`) asks the
  daemon and returns `allow` or `deny`. It gets `session_id`, `tool_name`,
  `tool_input`. `AskUserQuestion` is an owner question, answered with
  `updatedInput`, not an approval.
- ACP `session/request_permission` and Codex app-server approvals arrive at
  the daemon, which owns those processes.

Pressing keys in `claude attach` (`inject.js` today) is not an approval
channel: the daemon and the rules never answer prompts, and no client answers
them without a decision in the approval queue.

## Storage

- `office.ith`: SQLite encrypted page by page (Adiantum VFS, key from the
  vault with HKDF label `office`), files `0600`, schema version in
  `PRAGMA user_version` with forward migrations.
- Unlike `chats.ith`, this is primary data, not a rebuildable cache: losing
  the vault key loses it. `ithil office export` writes JSON; import of an
  export gives the same staff.
- Tokens stay in the vault; office storage keeps the agent token id.
- One-time import from `~/.agent-office/`: staff and roles from `people.json`
  (hired, not dismissed), departments, rules and skills from
  `departments.json`, memory from `memory/<department>.md`. Appearance,
  layout, events and the queue are not imported. Rerunning the import adds
  nothing; old files are never written.

## Without Ithildin

The office shows that Ithildin is not running and how to start it. It keeps
no copy of staff or queue and starts no agents.

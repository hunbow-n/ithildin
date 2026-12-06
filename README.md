# Ithildin

**One local box for your AI agents: every key and MCP server in one vault, one endpoint for any agent, and personal data masked before it reaches the model.**

macOS 13+ · menu bar app + `ithil` CLI · [Русский](README.ru.md)

Named after the moon-letters on the Doors of Durin: writing only the right eyes can read.

## What it does

- **Keys vault.** API keys and tokens live in one file encrypted with XChaCha20-Poly1305; the data key is in the macOS Keychain. Servers reference keys as `ref:<name>`; agents never see them.
- **One MCP endpoint.** Ithildin connects to your MCP servers (stdio and HTTP) and serves all their tools at `http://127.0.0.1:47390/mcp` as `<server>__<tool>`. Each agent gets its own scoped, expiring token.
- **Approvals.** Tools that change something (send, create, delete…) wait for *Allow* in the menu bar. Agents can propose new servers; they stay drafts until you confirm.
- **Masking proxy.** `ithil run claude` routes Claude Code's model traffic through Ithildin. Names, phones, emails, passports, INN, SNILS, cards and keys become placeholders such as `{{PERSON_1}}`; answers and tool calls get the real values back on your Mac. Rule-based, about 1.5 ms per 100 KB uncached, sub-millisecond for re-sent history.
- **Per-agent switch.** Turn an agent on (Claude Code, Codex, Qwen, Cursor) and it gets everything: every MCP server and key, masking of its model traffic where the agent allows it, and the chat archive. Ithildin checks the setup every minute and repairs it; turning the agent off restores its config. Agents are told to look up how you did a task before (`chats__search`) when they start one.
- **Chat archive.** Every Claude Code, Codex and Qwen conversation is imported into one encrypted archive, grouped by project, and kept even after the agent deletes it. Search it from the app, the CLI or any agent over MCP (`chats__search`): Russian and English word forms match, a half-remembered query still finds the thread, and each result comes with the command that resumes it.
- **Tunlock aware.** If [Tunlock](https://github.com/hunbow-n/tunlock) is in protected mode but its exit is not verified, Ithildin holds agent requests until it is (up to 3 minutes), so agents see a pause, not an error; without Tunlock, model requests wait out a lost network the same way. Settings can switch this to refusing at once or ignoring Tunlock. It only reads Tunlock's status.

## Quick start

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
ithil agent ls|add|revoke | connect claude|codex|cursor|qwen | run -- CMD
ithil import claude [--apply] | approvals [allow|deny ID] | activity | mask
ithil chats search QUERY | show ID | projects | sync | status
```

Secret values are read from stdin or a hidden prompt, never from argv.

## Security model

| Threat | What Ithildin does |
| --- | --- |
| Keys in plaintext MCP configs | Imported into the encrypted vault; configs hold an agent token instead |
| Agent leaks a key to the model | Vault values and key formats are masked in model requests |
| Prompt injection sends data or messages | Write tools wait for approval; secrets are not restored into tool calls by default |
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

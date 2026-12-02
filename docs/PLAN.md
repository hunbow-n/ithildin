# Ithildin MVP plan

Local box for AI agents: one vault for keys, one MCP endpoint for every
integration, and a masking proxy that keeps personal data and secrets out of
model requests. macOS first.

## Decisions

| # | Decision | Why |
| --- | --- | --- |
| D1 | Core daemon in Go, one binary `ithil` (CLI + `ithil serve`) | Single static binary, RE2 regexes run in linear time, official MCP Go SDK |
| D2 | macOS app in SwiftUI, built with `swiftc` like Tunlock (no Xcode) | Native look, same toolchain as Tunlock |
| D3 | Vault: whole state encrypted with XChaCha20-Poly1305, data key in macOS Keychain | No plaintext on disk, no custom crypto |
| D4 | Agents get a scoped, expiring token; `ithil connect <agent>` writes it into the agent config | Works with every MCP client today; OAuth consent is a later step |
| D5 | Tools that change something wait for approval in the app by default | Limits damage from prompt injection |
| D6 | Masker is a Go port of the alfabanck ideas, in process, no model in the hot path | Sub-millisecond to low-millisecond latency |
| D7 | Placeholders are deterministic per value (`{{PHONE_3}}` is always the same phone) | Stable prompt cache, consistent multi-turn conversations |
| D8 | Values the box has already mapped are re-masked by exact match | Demasked answers never leak back to the model on the next turn |
| D9 | Secrets are masked but not demasked into tool calls by default | A prompt-injected command cannot pull a real secret |
| D10 | Tunlock is read-only: `tunlock status`; the gate blocks outbound traffic only when Tunlock is in protected mode but not verified | Never touches Tunlock, keeps fail-closed behaviour |
| D11 | Masking proxy is enabled per process with `ithil run -- claude` | Does not change global agent settings |

## Steps

Each step ends with tests and a local commit.

- [x] 1. Skeleton: Go module, CLI, Makefile, README stub
- [x] 2. Masker: detectors (email, phone, INN, SNILS, card, passport, person, secrets), deterministic token table, mask/unmask, stream demasker, benchmarks
- [x] 3. Vault: encrypted state, Keychain key, secrets, servers, agents, settings
- [x] 4. MCP hub: stdio and HTTP upstreams, `ref:` secret injection, aggregated per-agent endpoint, scopes, approvals, audit log
- [x] 5. Built-in tools: `ithil` (status, servers, drafts) and `telegram` (bot API)
- [x] 6. Anthropic proxy: request masking, SSE demasking, tool input demasking, fail-closed timeout, Tunlock gate
- [x] 7. CLI: `secret`, `server`, `agent`, `connect`, `run`, `import claude`, `approvals`, `mask`, `status`
- [x] 8. macOS app: menu bar + window (Overview, Secrets, Servers, Agents, Approvals, Activity), launchd agent
- [x] 9. Acceptance on real services: Sentry, Grafana, Tunlock status, Claude Code through the proxy (Telegram: fake Bot API only; a real test bot is pending)
- [x] 10. Docs: README (en/ru), threat model, what is verified and what is not

## Next: chat archive (done)

- [x] Encrypted archive with per-thread zstd chunks
- [x] Importers: Claude Code, Codex (thread history, rollouts, display names), Qwen
- [x] FTS5 with Russian/English stemming, titles, partial matches
- [x] MCP tools `chats__search`, `get_thread`, `list_projects`, `list_threads`, `resume`, `status`
- [x] App section "Chats", CLI `ithil chats`
- [x] Measured on the real history: see docs/CHATS.md

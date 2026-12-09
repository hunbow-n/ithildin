# Ithildin: правила для агентов

Go-демон и CLI (`cmd/ithil`, `internal/`), приложение на SwiftUI (`app/`).
Перед сдачей: `go test ./...`, `gofmt -l cmd internal` пусто, `bash build-app.sh` собирается.

- Пользовательские тексты двуязычные: `T("English", "Русский")` в Swift, README и README.ru — вместе.
- Ничего не копировать и не перезаписывать в профилях Claude без явного действия пользователя.
- Tunlock необязателен: всё, что зовёт `tunlock`, должно работать и без него (`ClaudeProfile.Direct()`).
- Скриншоты для сайта и документации — только на вымышленных данных: `Ithildin --snapshot DIR`
  против отдельного демона (`ITHIL_HOME`, `ITHIL_LISTEN`, `ITHIL_KEY_FILE`, `ITHIL_CHATS_HOME`), не на своём архиве.

## Сообщения коммитов и версии

Use Conventional Commits for new commits and for the final squash commit
that will land on `main`. Write the subject as `type(scope): description`
in English, with a short imperative description. The scope is optional.
Choose the type based on what changes for users.

| Type | Use | Release bump |
| --- | --- | --- |
| `fix:` | Fix behavior without breaking compatibility | Patch |
| `perf:` | Improve performance without breaking compatibility | Patch |
| `feat:` | Add a compatible feature | Minor |
| `docs:`, `test:`, `ci:`, `build:`, `refactor:`, `chore:`, `style:` | Maintain the project without a user-facing release | None |

Mark incompatible changes to the CLI, config, or MCP API with
`BREAKING CHANGE: <what breaks and how to migrate>` on one line in the
footer. You can also add `!` before the colon to flag the subject.
Breaking changes bump the minor version while Ithildin is on `0.x`
and the major version from `1.0.0` onward. Moving from `0.x` to `1.0.0` is
an explicit release decision.

### Examples

```text
fix(chats): keep threads a Codex root used to swallow
feat(claude): export between accounts by part
ci(release): verify the packaged checksum
```

```text
feat(api)!: rename the chats search parameter

BREAKING CHANGE: chats__search takes "query" instead of "q"; update agent prompts that pass "q".
```

See [release workflow and verification](docs/RELEASES.md).

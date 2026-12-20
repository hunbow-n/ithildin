# Работа с Ithildin

Этот файл задаёт правила работы с репозиторием для людей и агентов.
Пользовательские сценарии описаны в [README](README.ru.md), публикация
и проверка релизов — в [docs/RELEASES.md](docs/RELEASES.md).

## Issue, ветка и PR

1. Для самостоятельной задачи используйте существующий issue или подготовьте
   карточку по [шаблону](.github/ISSUE_TEMPLATE/). Опишите проблему, область
   изменений, проверяемые критерии приёмки и зависимости со ссылками на issue.
   Перед работой проверьте статус блокеров. Большую задачу разбейте на части,
   которые можно принять отдельно. Небольшую правку по прямому запросу можно
   выполнить локально без отдельной карточки.
2. Для задачи с issue используйте одну ветку `issue-<N>-<slug>` и один PR.
   Обновите `origin/main`, создайте ветку через
   `git switch --no-track -c issue-<N>-<slug> origin/main` и убедитесь, что
   upstream не задан. Другую базу согласуйте и укажите в PR. Сохраните
   посторонние изменения в рабочем дереве. Попутные находки вынесите отдельно.
3. Заполните [шаблон PR](.github/pull_request_template.md). Привяжите PR
   к issue строкой `Closes #N` в описании: GitHub покажет связь в обоих
   и закроет issue после merge в ветку по умолчанию. `Refs #N` не создаёт
   привязку. Если PR выполняет задачу не полностью, до merge вынесите
   остаток в новый issue со ссылкой на исходный и укажите это в PR.
   Опишите решения, отклонения от задачи и фактические результаты проверок.
4. Владелец принимает решение о merge после ревью и проверок. Агент
   публикует issue и PR, создаёт или меняет коммиты, пушит, мержит,
   ставит теги и публикует релизы только по явному разрешению на каждое
   действие в рамках задачи. При разрешённом push укажите remote и ветку
   явно. Merge в `main` с `feat`, `fix`, `perf` или несовместимым изменением
   выпускает релиз и выкладывает DMG на сайт.
5. Для исследования (spike) зафиксируйте в issue варианты, результаты,
   ограничения и вывод. Если решение задаёт долговременное правило проекта,
   обновите соответствующий документ в `docs/`. Реализацию оформите
   отдельной задачей, когда она нужна.
6. После merge в ветку по умолчанию проверьте по GitHub, закрылся ли
   связанный issue. Если он открыт, укажите причину или сообщите, что
   причину ещё нужно выяснить. Проверьте завершение workflow и появление
   релиза по [инструкции](docs/RELEASES.md).

## Код и контракты

| Область | Где смотреть |
| --- | --- |
| CLI `ithil` | `cmd/ithil/` |
| Демон: MCP hub, одобрения, встроенные инструменты, прокси с маскированием, admin API | `internal/hub/`, `internal/builtin/`, `internal/server/`, `internal/proxy/`, `internal/mask/` |
| Ключи, агенты, профили Claude, Tunlock | `internal/vault/`, `internal/agents/`, `internal/tunlock/` |
| Архив чатов | `internal/chats/`, `docs/CHATS.md` |
| Приложение | `app/Sources/Ithildin/` |
| Сборка и релиз | `build-app.sh`, `tools/make-dmg.sh`, `tools/deploy/`, `.github/workflows/release.yml`, `docs/RELEASES.md` |

- Следуйте существующим соглашениям Go и Swift, переиспользуйте текущие
  пакеты и тестовые данные. Новую зависимость обоснуйте в PR.
- Пользовательские тексты двуязычные: `T("English", "Русский")` в Swift,
  README и README.ru меняются вместе.
- Ничего не копируйте и не перезаписывайте в профилях Claude без явного
  действия пользователя. Исключение: общие инструкции Ithildin
  (`rules/ithildin.md`). Они включены по умолчанию, а их текст задаёт
  пользователь: сохранением набора или одобрением `ithil__remember`.
- Tunlock необязателен: всё, что зовёт `tunlock`, должно работать и без него
  (`ClaudeProfile.Direct()`).
- Подтверждение MCP-вызовов настраивается по серверам (по умолчанию `none`;
  доступны `writes` — эвристика по имени и недоверенным аннотациям upstream —
  и `all`, а также явные исключения `write_tools`/`read_tools`; встроенный
  `ithil__remember` всегда ждёт одобрения).
  Не добавляйте в код, логи, тестовые данные, issue и PR реальные ключи,
  токены, пароли, переписку из архива чатов и приватные настройки.
- Скриншоты для сайта и документации — только на вымышленных данных:
  `Ithildin --snapshot DIR` против отдельного демона (`ITHIL_HOME`,
  `ITHIL_LISTEN`, `ITHIL_KEY_FILE`, `ITHIL_CHATS_HOME`, `ITHIL_AGENTS_HOME`),
  не на своём архиве. Демон запускайте через `ithil serve` с теми же
  переменными; `ithil install` с отдельным `ITHIL_HOME` откажет, чтобы
  не заменить рабочий демон в launchd.
- Сохраняйте совместимость CLI, конфигурации и MCP API. Согласованные
  несовместимые изменения требуют инструкции по миграции и отметки
  в коммите.
- Issue и PR можно вести на русском или английском. Идентификаторы,
  комментарии в коде и сообщения коммитов пишите на английском.

## Проверка и готовность

| Изменение | Проверки |
| --- | --- |
| Любое изменение кода | `go test ./...`, `gofmt -l cmd internal` пусто, `bash build-app.sh` собирается (бандл включает демон и `ithil`) |
| Зависимости или версия Go | дополнительно `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` без находок; CI выполняет его перед сборкой |
| Сборка и релиз | дополнительно `tools/make-dmg.sh` и зелёный job `build` в [CI](.github/workflows/release.yml), запущенный на ветке вручную: `gh workflow run release.yml --ref <ветка>` |

При приёмке перечислите команды, результаты и пропуски. Задача готова, когда
выполнены критерии приёмки, пройдены применимые проверки, обновлена
затронутая документация, а в PR описаны фактические результаты
и ограничения. На каждом PR (включая форки) запускается лёгкий Linux-preflight
[`.github/workflows/go-preflight.yml`](.github/workflows/go-preflight.yml) с правами
только чтения и без секретов релиза: `gofmt -l .`, `go vet ./...` и переносимые
`go test ./...`. Платформенные macOS-сценарии (`internal/chats/live_darwin_test.go`
с `sysctl`, Keychain/`launchctl`/`lsof`, сборка Swift-приложения `build-app.sh`,
подпись и DMG) на PR не запускаются, чтобы не тратить минуты macOS — они
выполняются локально, а после merge в `main` [release.yml](.github/workflows/release.yml)
собирает релиз.

При передаче работы укажите issue и ветку, изменённые области, результаты
проверок и оставшиеся шаги. Уточните, где находится результат: в рабочем
дереве, в коммите, в открытом PR или уже в релизе.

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

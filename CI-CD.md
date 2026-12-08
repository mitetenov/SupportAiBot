> Актуальный стандарт Go CI: [docs/ci.md](docs/ci.md). Ниже историческая
> документация доставки; внешние DB/process/runtime integration-проверки удалены.

# CI/CD Pipeline — SupportAiBot

Бот и два MCP-сервера собираются и публикуются независимо, как три отдельных
образа. Связей между их пайплайнами нет: `docker-compose.yml` сводит их вместе
уже на сервере.

```
push → SupportAiBot (master)
  └─ test (Go race/PG + Python reference) → build → mitetenov/supportbot:latest + :{version} + :{sha}
                                       └─ Deploy (вручную, workflow_dispatch) → SSH на сервер

push → mcp-remnawave (main)
  └─ build → GitHub Release (mcp-release.zip) + mitetenov/remnawave-mcp:latest + :v{version} + :{sha}

push → peipivo-mcp (main)
  └─ build → mitetenov/peipivo-mcp:latest + :{version} + :{sha}
```

## SupportAiBot

`.github/workflows/docker-multiarch.yml`, триггеры: push в `master`, pull request
в `master`, `workflow_dispatch`.

| Job | Когда | Что делает |
|-----|-------|------------|
| `test` | всегда, включая PR | Проверка модулей, `gofmt`, `go vet`, golangci-lint, изолированные unit/mock и race-тесты, production build. Это merge-gate: именно его стоит требовать в branch protection |
| `build` | только не-PR (`master`, ручной запуск) | multi-arch образ (linux/amd64 + linux/arm64), пуш в Docker Hub |

Образ бота содержит нативный Go-бинарник `/app/supportbot`; Python остаётся только в CI для эталонных проверок и выбора версии релиза. Healthcheck выполняет `/app/supportbot healthcheck`.

Теги образа: `latest`, `:{version}`, `:{sha}`.

`latest` и `:{sha}` перезаписываются свободно, а версия — нет: заменить образ,
на который указывает тег версии, значит остаться без того, на что откатываться.

Поэтому версия не редактируется под каждый мерж. Руками в `pyproject.toml`
задаётся только **мажорная** часть; минорную выбирает
`.github/scripts/next_version.py`: он берёт список тегов
`mitetenov/supportbot` с Docker Hub, находит старшую опубликованную минорную
версию в этой мажорной линии и публикует следующую. Патч всегда `0`.

Источник истины — реестр, а не репозиторий. Это то, с чем тег и столкнулся бы;
не нужен коммит обратно в master, поэтому два мержа, пришедшие одновременно, не
могут выбрать один номер; а прогон, который успел запушить образ и упал после,
просто учитывается следующим.

Сравнение числовое, не строковое: среди опубликованных есть `1.6.9` и `1.6.17`,
и как строки они сравниваются наоборот. Тег с суффиксом (`2.4.0-rc1`) счётчик не
двигает. Если реестр недоступен, шаг падает — считать «ничего не опубликовано»
значило бы перезаписать существующий образ.

Проверка «тег ещё не занят» осталась на месте после логина как вторая пара глаз:
теперь её срабатывание означает, что список тегов пришёл неполным, и повторять
прогон вслепую нельзя.

Мажорную версию поднимайте в `pyproject.toml` и следом выполняйте `uv lock` —
иначе шаг `uv lock --check` в job `test` упадёт на рассинхроне.

`.github/workflows/deploy.yml` — отдельный ручной workflow (`workflow_dispatch`,
на вход тег). Ходит по SSH на сервер, выставляет `BOT_TAG`, скачивает и перезапускает
только контейнер бота: `docker compose pull support-bot && docker compose up -d --wait support-bot`.
Контейнеры MCP и PostgreSQL при этом не пересоздаются. Автоматически после сборки не
запускается.

## mcp-remnawave

Живёт в [mitetenov/mcp-remnawave](https://github.com/mitetenov/mcp-remnawave),
собирается своим CI на Node 22.

| Workflow | Когда | Что делает |
|----------|-------|------------|
| `pr.yml` | pull request в `main` | `tsc --noEmit`, `npm test`, `npm run build` |
| `ci.yml` | push в `main` | build → GitHub Release с `mcp-release.zip` → multi-arch образ в Docker Hub |

Теги образа: `latest`, `:v{version из package.json}`, `:{sha}`. Тег релиза берётся
оттуда же, поэтому версию в `package.json` нужно поднимать в том же PR, что и
изменения — иначе релиз с этим тегом уже существует.

Бот подключается к MCP по HTTP (`REMNAWAVE_MCP_URL`), образ в compose закреплён
через `MCP_TAG` — намеренно не `latest`: набор инструментов MCP зависит от его
версии и от `REMNAWAVE_IS_SUPPORT`, так что молчаливое обновление образа может
незаметно забрать у бота инструменты.

`mcp-release.zip` остаётся артефактом релиза, но в сборке бота не участвует:
Dockerfile SupportAiBot его не скачивает, MCP запускается отдельным сервисом
`mcp-remnawave` из compose.

### Обновление MCP-серверов

Порядок миграции на сервере:

```bash
cd /root/supportBot
cp .env .env.before-mcp-update
sed -i 's/^MCP_TAG=.*/MCP_TAG=v3.3.0/' .env
sed -i 's/^PEIPIVO_MCP_TAG=.*/PEIPIVO_MCP_TAG=2.0.0/' .env
docker compose pull mcp-remnawave peipivo-mcp
docker compose up -d --wait mcp-remnawave peipivo-mcp
docker compose pull support-bot
docker compose up -d --wait --no-deps support-bot
```

- Новые MCP-серверы разворачиваются первыми; благодаря дуальной поддержке протоколов они бесшовно обслуживают как старый клиент, так и новый SDK v2 клиент.
- После деплоя обеих версий перезапуск бота `docker compose restart support-bot` безопасен и не перезапускает MCP.
- При независимом откате любого компонента fallback отрабатывает автоматически.

## peipivo-mcp

Живёт в [mitetenov/peipivo-mcp](https://github.com/mitetenov/peipivo-mcp),
собирается своим CI (Go). Читает служебное API backend peipivobot
(`PEIPIVO_SUPPORT_API_URL`, `PEIPIVO_SUPPORT_API_KEY`). Тег образа
закрепляется в `.env` через `PEIPIVO_MCP_TAG`.

### Обновление и откат

```bash
cd /root/supportBot
cp .env .env.before-peipivo-mcp
sed -i 's/^PEIPIVO_MCP_TAG=.*/PEIPIVO_MCP_TAG=<новый тег>/' .env
docker compose pull peipivo-mcp
docker compose up -d --wait peipivo-mcp
# проверьте health и список инструментов (внутренняя сеть), затем бот:
docker compose pull support-bot
docker compose up -d --wait support-bot
```

- Сначала обновляется образ Peipivo MCP и проверяются его health
  (`GET /health`) и список инструментов — только затем бот с новым
  allowlist/промптом.
- Откат supportBot (`BOT_TAG` на предыдущий тег) не требует отката
  MCP-серверов: образы и инструменты независимы, каждый сервис держит свой
  тег. Связка «новый MCP + старый бот» допустима: старый allowlist просто не
  увидит новые инструменты.
- `peipivo-mcp` живёт только во внутренних сетях compose; host-порт не
  публикуется.
- **Rollback интеграции:** `PEIPIVO_MCP_ENABLED=false` в `.env` и перезапуск
  бота возвращают его в Remnawave-only режим. MCP read-only, база данных и
  финансовые данные не меняются; обработка тикетов Peipivo от флага не зависит.

## Docker-образы

| | Бот | MCP (Remnawave) | MCP (Peipivo) |
|---|---|---|---|
| Репозиторий | `mitetenov/supportbot` | `mitetenov/remnawave-mcp` | `mitetenov/peipivo-mcp` |
| Теги | `latest`, `:{version}`, `:{sha}` | `latest`, `:v{version}`, `:{sha}` | `latest`, `:{version}`, `:{sha}` |
| Платформы | `linux/amd64`, `linux/arm64` | `linux/amd64` | `linux/amd64` |
| Кэш | GitHub Actions Cache (`type=gha, mode=max`) | нет | GitHub Actions Cache |

> Образ mcp-remnawave собирается без `platforms:`, то есть только под архитектуру раннера —
> `linux/amd64`. На arm64-хосте он пойдёт через эмуляцию (или не запустится
> вовсе), в отличие от образа бота. Если сервер на arm — в `ci.yml`
> mcp-remnawave нужно дописать `platforms: linux/amd64,linux/arm64`.

## Secrets

| Secret | Где хранится | Назначение |
|--------|-------------|------------|
| `DOCKER_USERNAME` | SupportAiBot + mcp-remnawave + peipivo-mcp | Логин Docker Hub |
| `DOCKER_TOKEN` | SupportAiBot + mcp-remnawave + peipivo-mcp | Токен Docker Hub |
| `SERVER_HOST` / `SERVER_USER` / `SERVER_SSH_KEY` / `SERVER_PORT` | SupportAiBot | Доступ для ручного деплоя по SSH |

Current standard: Go 1.27.3, Ubuntu 26.04, SHA-pinned Actions, module tidy/verify,
format/vet/golangci-lint v2.15.0, isolated unit/mock and race tests, production and
Docker builds. Weekly Dependabot covers Go, Docker and Actions; minor/patch groups
exclude majors. Real database, subprocess/service and FFmpeg integration tests
and test-only fixtures were removed by request. Production runtime dependencies,
health commands, persisted formats and operational utilities remain unchanged.
Historical integration results above describe the earlier test scope.

# VPN Support Bot (Go)

Telegram-бот первой линии поддержки VPN-сервиса. Он отвечает на типовые
вопросы, помогает проверить подписку и подключение, принимает скриншоты и при
необходимости передаёт диалог живому оператору.

Бот работает с обращениями из Telegram и, опционально, с тикетами поддержки
Peipivo Mini App и веб-кабинета (backend peipivobot).

Основной процесс бота написан на Go и запускается бинарником `/app/supportbot`.
Существующие переменные `.env`, PostgreSQL/pgvector, FAQ и независимые MCP-сервисы
сохранены. Приложение, инструменты оценки и проверки написаны на Go.
Эталонные данные совместимости сохранены в `internal/**/testdata/`.

Локальная сборка: `go build -o supportbot ./cmd/supportbot`; запуск: `./supportbot`.
Проверки: `go test -race -count=1 ./...`; используются только изолированные unit/mock-тесты. Матрица функционального переноса и границы подтверждённых
проверок находятся в [docs/go-migration/parity-matrix.md](docs/go-migration/parity-matrix.md).

## Возможности

- Ответы по базе знаний сервиса.
- Персональная помощь по данным пользователя из Remnawave.
- Работа со скриншотами при использовании модели с поддержкой изображений.
- Отдельный топик для каждого пользователя в форум-группе поддержки.
- Передача сложных обращений оператору без параллельных ответов от бота.
- Команда оператора для запроса ответа у модели прямо из топика поддержки.
- Статистика использования и список частых вопросов, на которые не хватило
  базы знаний.
- Автоматическая обработка тикетов Peipivo Mini App и кабинета.

Персональные данные всегда запрашиваются для реального отправителя сообщения.
Пользователь или модель не могут подставить чужой Telegram ID и получить данные
другого аккаунта.

## Как проходит обращение

1. Пользователь пишет боту или создаёт тикет в кабинете.
2. Бот учитывает текущий вопрос, недавнюю историю диалога и базу знаний.
3. Если Telegram пользователя связан с Remnawave, бот может проверить его
   подписку, устройства и доступность серверов.
4. Ответ отправляется пользователю, а копия обращения появляется в его топике
   в группе поддержки.
5. Если нужен человек, оператор получает уведомление и продолжает диалог.
   Пока оператор общается с пользователем, бот не вмешивается.

Несколько коротких сообщений, отправленных подряд, обрабатываются как один
вопрос. Голосовые сообщения, видео, документы и стикеры бот не распознаёт, но
пересылает оператору вместе с обращением.

## Два MCP: Remnawave и Peipivo

Бот подключается к двум независимым MCP-серверам. У каждого свой клиент, своя
MCP-сессия и свой allowlist инструментов.

```
LLM ──► McpRouter ──┬──► peipivo-mcp ──► служебное API backend peipivobot
                    │        │  аккаунт, баланс, платежи, подписки, тикеты,
                    │        │  рефералы, подарки
                    │        │  (http://peipivo-mcp:3100, только внутренняя сеть)
                    │
                    └──► mcp-remnawave ──► Remnawave panel
                             │  состояние панели, узлы, HWID
                             │  (http://mcp-remnawave:3100, только внутренняя сеть)
```

`McpRouter` маршрутизирует вызов инструмента к его владельцу: имя доступно
модели, только если его объявил владелец и оно есть в его allowlist. Сессии у
серверов независимые — ошибка инициализации или падение одного MCP не
отключает инструменты другого.

- **Remnawave MCP** — состояние панели: подписка пользователя, узлы, HWID.
  Отдельный scoped-инструмент отдаёт модели только URL подписки текущего
  Telegram-пользователя, чтобы бот мог вернуть ссылку по запросу. Поднимается
  всегда.
- **Peipivo MCP** — данные аккаунта Peipivo: баланс, платежи, покупки,
  подписки, тикеты, рефералы и подарки. Читает служебное API backend
  (`/internal/support/accounts/...`) по `PEIPIVO_SUPPORT_API_URL` и
  `PEIPIVO_SUPPORT_API_KEY`. Включается флагом `PEIPIVO_MCP_ENABLED`. Обработка
  тикетов (см. «Тикеты Peipivo») от этого флага не зависит.

Идентичность всегда пинится системой и никогда не приходит от модели:
положительный `telegram_id` из аутентифицированного Telegram update, либо
внутренний `user_id` Peipivo для тикета аккаунта без Telegram (абсолютное
значение отрицательного synthetic conversation key). Для таких тикетов данные
Peipivo доступны (пинится `user_id`). Из Remnawave-инструментов для них открыт
только `subscriptions_get_by_user_id` (в том числе ссылка подписки): `userId`
должен совпасть с `panel_user_id` подписки этого аккаунта, что роутер сверяет
свежим вызовом `peipivo_subscription_get`. Остальные инструменты панели вернут
`identity_unavailable` — у пользователя нет Telegram-идентичности.

### Версионная совместимость

| Компонент | Версия | Протокол |
|---|---|---|
| supportBot | `2.0.1` (Go MCP SDK `1.7.0`, modern с legacy fallback) | `2026-07-28` (fallback до `2025-11-25`) |
| peipivo-mcp | `2.1.0`, независимый Go-сервис | Современный MCP с legacy-совместимостью |
| backend peipivobot | служебное API `/internal/support` с маршрутами аккаунта | — |
| mcp-remnawave | Независимый Go-сервис | Современный MCP с legacy-совместимостью |

Контракт инструментов описан в `README.md` репозитория peipivo-mcp, маршруты
служебного API — в `docs/SUPPORT.md` backend peipivobot.

supportBot ожидает только следующие read-only инструменты Peipivo:
`peipivo_user_get`, `peipivo_billing_get`, `peipivo_referrals_get`,
`peipivo_subscription_get`, `peipivo_tickets_get`,
`peipivo_payment_status_get`, `peipivo_gifts_get`. Промокодов в Peipivo нет,
поэтому инструмента для них тоже нет.

### Частичная деградация

После старта, если один MCP умирает, бот продолжает работать на втором:
жив `mcp-remnawave` — работают инструменты панели; жив `peipivo-mcp` —
работают инструменты аккаунта. `depends_on: service_healthy` в compose
требует, чтобы оба MCP были здоровы до старта бота — это про порядок запуска,
а не про время жизни. Если Peipivo MCP не нужен, уберите сервис `peipivo-mcp`
и его запись в `depends_on` бота: при `PEIPIVO_MCP_ENABLED=false` бот его и
так не использует.

### Обновление и откат

Каждый MCP — отдельный образ со своим тегом:

- `mitetenov/remnawave-mcp:${MCP_TAG}` (по умолчанию `v3.3.0`)
- `mitetenov/peipivo-mcp:${PEIPIVO_MCP_TAG}` (по умолчанию `2.0.0`; публикуются `:latest`, `:{version}` и `:{sha}`).

Порядок обновления стека:

```bash
cd /root/supportBot
cp .env .env.before-update
# Задайте в .env MCP_TAG, PEIPIVO_MCP_TAG и новый BOT_TAG
docker compose pull mcp-remnawave peipivo-mcp
docker compose up -d --wait mcp-remnawave peipivo-mcp
docker compose pull support-bot
docker compose up -d --wait --no-deps support-bot
```

Сначала разворачиваются MCP-серверы, затем supportBot.

**Сценарии независимого отката:**

1. **Сбой только бота:** вернуть предыдущий `BOT_TAG` в `.env` и выполнить `docker compose up -d --wait --no-deps support-bot`.
2. **Сбой одного из MCP-серверов:** вернуть тег этого сервера на предыдущую версию.
3. **Отключение данных аккаунта:** `PEIPIVO_MCP_ENABLED=false` возвращает бота в Remnawave-only режим. Peipivo MCP read-only и не хранит состояние; обработка тикетов продолжает работать.

### Эксплуатационная граница

- `peipivo-mcp` и обработка тикетов читают один `.env` и используют один ключ
  `PEIPIVO_SUPPORT_API_KEY` (равен `SUPPORT_BOT_API_KEY` в backend).
- MCP-сервис работает только во внутренних Docker-сетях: порт на host не
  публикуется. Backend peipivobot должен быть доступен из сети `peipivo-mcp`.
- Служебный ключ не делится на scopes: allowlist MCP ограничивает поверхность
  LLM, но не является полной границей, если сам процесс MCP будет
  скомпрометирован.

## Быстрый старт

Перед запуском:

- создайте Telegram-бота через BotFather;
- подготовьте форум-группу поддержки и добавьте в неё бота;
- отключите privacy mode в BotFather (`/setprivacy` → Disable), иначе бот не
  увидит сообщения операторов в топиках;
- подготовьте Remnawave 3.3.x и API-токен;
- получите ключ выбранного LLM-провайдера.

```bash
git clone https://github.com/mitetenov/SupportAiBot.git
cd SupportAiBot
cp .env.example .env
# заполните .env
docker compose pull
docker compose up -d
docker compose exec support-bot /app/supportbot healthcheck
```

Если последняя команда завершилась без ошибки, бот запущен.

После перехода с Python проверьте также `healthcheck.test` в серверном
Compose: он должен быть `["CMD", "/app/supportbot", "healthcheck"]`, как в этом
репозитории. Старый вызов `python3` помечает работающий Go-контейнер как
`unhealthy`. После исправления пересоздайте только `support-bot`; для ремонта
проверки без обновления версии сохраните текущий digest образа и используйте
`docker compose up -d --no-deps --no-build --pull never --wait support-bot`.

## Основные настройки

Все сервисы читают файл `.env`. Полный пример находится в `.env.example`.

### Telegram и Remnawave

| Переменная | Обязательна | Описание |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | да | Токен от BotFather |
| `TELEGRAM_SUPPORT_GROUP_CHAT_ID` | да | ID форум-группы поддержки, например `-1001234567890` |
| `TELEGRAM_SUPPORT_ADMIN_USERNAME` | нет | Username оператора без `@`, которого нужно отмечать при эскалации |
| `TELEGRAM_SUPPORT_ADMIN_TELEGRAM_IDS` | нет | Telegram ID администраторов для `/stats` и `/gaps`, через запятую |
| `REMNAWAVE_BASE_URL` | да | Адрес панели Remnawave |
| `REMNAWAVE_API_TOKEN` | да | API-токен Remnawave |
| `REMNAWAVE_MCP_URL` | да | Адрес сервиса интеграции с Remnawave; в Docker — `http://mcp-remnawave:3100` |
| `REMNAWAVE_MCP_READONLY` | нет | `true` запрещает боту выполнять изменения, например удалять HWID-устройства |
| `REMNAWAVE_IS_SUPPORT` | рекомендуется `true` | Безопасный режим поддержки на стороне сервиса Remnawave |

### Модель и база знаний

| Переменная | По умолчанию | Описание |
|---|---|---|
| `LLM_PROVIDER` | `openai` | `openai`, `gemini`, `deepseek`, `groq`, `openrouter` или `zai` |
| `LLM_FALLBACK_CHAIN` | — | Необязательные резервные цели в порядке `provider:model` через запятую |
| `REASONING_EFFORT` | `none` | Профиль reasoning: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`; `auto` не поддерживается |
| `OPENAI_API_KEY` | — | Нужен при `LLM_PROVIDER=openai`, `EMBEDDING_PROVIDER=openai` или резервной цели `openai:...` |
| `OPENAI_MODEL` | `gpt-5.6-luna` | Основная модель OpenAI; резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `GEMINI_API_KEY` | — | Нужен при выборе Gemini или Gemini-эмбеддингов, включая резервную цель `gemini:...` |
| `GEMINI_MODEL` | — | Основная модель Gemini; резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `DEEPSEEK_API_KEY` | — | Нужен при `LLM_PROVIDER=deepseek` или резервной цели `deepseek:...` |
| `DEEPSEEK_MODEL` | — | Основная модель DeepSeek; резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `GROQ_API_KEY` | — | Нужен при `LLM_PROVIDER=groq` или резервной цели `groq:...` |
| `GROQ_MODEL` | `llama-3.3-70b-versatile` | Основная модель Groq; резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `GROQ_BASE_URL` | `https://api.groq.com/openai/v1` | OpenAI-совместимый endpoint Groq |
| `OPENROUTER_API_KEY` | — | Нужен при `LLM_PROVIDER=openrouter` или резервной цели `openrouter:...` |
| `OPENROUTER_MODEL` | — | Основная модель OpenRouter (например `z-ai/glm-5.3-flash`); резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `OPENROUTER_BASE_URL` | `https://openrouter.ai/api/v1` | OpenAI-совместимый endpoint OpenRouter |
| `OPENROUTER_TIMEOUT_SECONDS` | `120.0` | Таймаут HTTP-запросов к OpenRouter в секундах |
| `ZAI_API_KEY` | — | Нужен при `LLM_PROVIDER=zai` или резервной цели `zai:...` |
| `ZAI_MODEL` | — | Основная модель Z.AI (например `glm-5.3-flash`); резервная цель задаёт модель в `LLM_FALLBACK_CHAIN` |
| `ZAI_BASE_URL` | `https://api.z.ai/api/paas/v4` | OpenAI-совместимый endpoint Z.AI (General API) |
| `ZAI_TIMEOUT_SECONDS` | `120.0` | Таймаут HTTP-запросов к Z.AI в секундах |
| `EMBEDDING_PROVIDER` | `gemini` | Провайдер поиска по базе знаний: `gemini` или `openai`. OpenRouter и Z.AI предоставляют только Chat Completions; для базы знаний всегда настраиваются отдельные credentials |
| `OPENAI_EMBEDDING_MODEL` | `text-embedding-3-small` | Модель поиска при `EMBEDDING_PROVIDER=openai` |

### Резервные LLM-провайдеры

`LLM_PROVIDER` остаётся основной целью и использует значение соответствующей
переменной `*_MODEL`. `LLM_FALLBACK_CHAIN` добавляет только резервные цели в
указанном порядке; каждая имеет формат `provider:model`. Модель в цели цепочки
переопределяет `*_MODEL` только для этой попытки. Допустимые провайдеры:
`openai`, `gemini`, `deepseek`, `groq`, `openrouter`, `zai`.

Идентификатор провайдера Z.AI — строго `zai` (`z.ai` является названием компании,
а не идентификатором цели). Z.AI использует нативный формат имён моделей
(например, `glm-5.3-flash`, `glm-5.3`), в отличие от OpenRouter, где требуется namespace
вендора (например, `z-ai/glm-5.3-flash`, `z-ai/glm-5.3`).

Базовый endpoint `ZAI_BASE_URL` по умолчанию настроен на General API
(`https://api.z.ai/api/paas/v4`). Обратите внимание: API-ключи тарифа Coding Plan
несовместимы с General API. Автоматическая смена endpoint не производится:
запросы отправляются строго на сконфигурированный базовый URL.

Если `openrouter` или `zai` используется только в `LLM_FALLBACK_CHAIN`, переменные
`OPENROUTER_MODEL` / `ZAI_MODEL` не требуются — модель берётся из элемента цепочки
(например, `openrouter:z-ai/glm-5.3-flash` или `zai:glm-5.3-flash`).

> [!NOTE]
> Адаптер OpenRouter поддерживает текст и вызовы инструментов (MCP),
> но не поддерживает изображения (`supports_images() == False`). При наличии изображения
> цепочка fallback пропускает текстовые модели и направляет запрос провайдеру с поддержкой
> изображений (OpenAI, Gemini, DeepSeek Flash или Z.AI GLM-5.3-Flash). Если цепочка состоит только из текстовых моделей,
> бот сразу возвращает понятное сообщение с просьбой описать проблему текстом.

Z.AI `glm-5.3-flash`, `glm-5.3-flashx` и OpenAI `gpt-6.2-sol`, `gpt-6.2-astra`
принимают фото и PDF в личном Telegram-чате. PDF передаётся как Base64 Data URL
(`application/pdf`) в `file.file_data` для Z.AI и как `input_file` для OpenAI.
PDF ограничены 20 МБ: проверяются заявленный размер, размер при скачивании и PDF-заголовок.
Подпись и соседние текстовые сообщения сохраняются; каждое новое вложение начинает отдельный
ход, если в буфере уже есть фото или PDF. В постоянной истории хранится только текст, без Base64.
Для фото и PDF выбирается первый совместимый провайдер в заданной цепочке.
При отсутствии совместимого клиента бот предлагает описать проблему текстом или вызвать оператора.
Форматы запросов описаны в [схеме Z.AI API](https://docs.z.ai/openapi.json) и [руководстве OpenAI по файлам](https://developers.openai.com/api/docs/guides/file-inputs).

#### Согласованные примеры конфигурации

Во всех примерах ниже ключи заведомо фиктивны; для базы знаний обязательно задаются отдельные embedding credentials:

**Пример 1: OpenRouter как основной провайдер с моделью `z-ai/glm-5.3-flash`**
```env
LLM_PROVIDER=openrouter
OPENROUTER_API_KEY=openrouter_example_key_not_a_real_secret
OPENROUTER_MODEL=z-ai/glm-5.3-flash
REASONING_EFFORT=none
EMBEDDING_PROVIDER=openai
OPENAI_API_KEY=sk-example-not-a-real-secret
```

**Пример 2: Z.AI как основной провайдер с моделью `glm-5.3-flash`**
```env
LLM_PROVIDER=zai
ZAI_API_KEY=zai_example_key_not_a_real_secret
ZAI_MODEL=glm-5.3-flash
REASONING_EFFORT=low
EMBEDDING_PROVIDER=gemini
GEMINI_API_KEY=gemini_example_key_not_a_real_secret
```

**Пример 3: OpenAI как основной провайдер с цепочкой fallback `openrouter:z-ai/glm-5.3-flash,zai:glm-5.3-flash`**
```env
LLM_PROVIDER=openai
OPENAI_API_KEY=sk-example-not-a-real-secret
OPENAI_MODEL=gpt-4.1
OPENROUTER_API_KEY=openrouter_example_key_not_a_real_secret
ZAI_API_KEY=zai_example_key_not_a_real_secret
LLM_FALLBACK_CHAIN=openrouter:z-ai/glm-5.3-flash,zai:glm-5.3-flash
REASONING_EFFORT=low
EMBEDDING_PROVIDER=openai
```

> [!IMPORTANT]
> Для моделей **GLM-5.3** (как через OpenRouter под именем `z-ai/glm-5.3`, так и напрямую через Z.AI под именем `glm-5.3`) рассуждения являются обязательными: `REASONING_EFFORT` не может быть `none`. Требуется выбрать ненулевой уровень (`low`, `high` или `max`). При значении `none` валидатор конфигурации при старте завершит работу с ошибкой и подсказкой использовать `low`.

В примерах ключи заведомо фиктивны. При запуске приложение проверяет ключ и
модель основной цели, а также ключ каждого провайдера и модель каждой резервной
цели. Поэтому ключи неиспользуемых провайдеров не требуются, но ключ провайдера,
упомянутого в `LLM_FALLBACK_CHAIN`, обязателен. Пустая или отсутствующая
`LLM_FALLBACK_CHAIN` полностью сохраняет прежнее поведение: создаётся и
используется один клиент из `LLM_PROVIDER`.

После изменения `.env` перезапустите бота; пересобирать образ не нужно.

#### Когда выполняется fallback

Бот переходит к следующей цели при HTTP `401`, `402`, `403`, `408`, `413`, `429`,
`500`, `502`, `503` или `504`, при timeout/transport-ошибке, а также при
распознанном безопасном маркере исчерпания баланса или квоты. Ошибки валидации
запроса и некорректный ответ провайдера не переключают модель: повтор на другой
цели не исправит такой запрос или ответ.

`413` означает превышение допустимого размера запроса. Лимиты провайдеров
могут отличаться, поэтому бот пробует следующую цель без повторов на том же
endpoint. Само переключение не уменьшает историю, FAQ-контекст или результаты
MCP: если запрос слишком велик и для резервных моделей, цепочка исчерпается.

RAG-контекст и состояние одного обращения подготавливаются один раз. История
диалога записывается один раз — только после окончательного успешного ответа;
учёт токенов сохраняется для каждого завершённого вызова API. Для сообщений со
скриншотом используются только цели с поддержкой изображений; если таких целей
нет, бот попросит описать проблему текстом.

После завершённого MCP tool call переключение продолжается при сбое
LLM-провайдера. Резервная модель получает сохранённые результаты инструментов;
повторный запрос того же инструмента с теми же аргументами получает сохранённый
результат без повторного обращения к MCP, включая удаление устройства. Кэш
действует только внутри текущего обращения. Новые вызовы инструментов выполняются
обычным образом. Если сам вызов MCP выбросил исключение и его исход неизвестен,
переключение не выполняется, чтобы не повторить действие с возможным побочным
эффектом. При исчерпании всей цепочки пользователь получает
только общее сообщение «Сервис временно недоступен. Попробуйте позже.» без
текста ответов провайдеров и без ключей.

Результат `hwid_devices_list` сохраняется отдельно от текста переписки, в памяти
и PostgreSQL. Следующее сообщение, например «2 и 3 удалить», получает точные
пары `userId`/`hwid` из последнего успешно показанного списка. Снимок изолирован
по пользователю, переживает перезапуск и удаляется при очистке истории, истечении
её срока хранения, новой попытке чтения списка или удаления устройства. Внутри
текущего обращения данные сохраняются при переключении провайдера, чтобы
завершить выбор без повторного удаления. Ошибка `ownership_unverified` требует
перечитать список и проверить выбранный аккаунт; `ownership_check_unavailable`
означает временный сбой проверки. `identity_unavailable` относится к отсутствию
Telegram-идентичности разговора.

#### Хранение секретов

- Создайте локальный `.env` из `.env.example`; `.env` не должен попадать в git,
  логи, исключения или скриншоты.
- В production передавайте ключи через секрет-хранилище или переменные окружения
  системы развёртывания, а не через образ или исходный код. Ограничьте доступ к
  локальному файлу, например `chmod 600 .env`.
- Используйте отдельные ключи с минимальными правами для каждого провайдера,
  регулярно ротируйте их и немедленно заменяйте ключ, который мог попасть в
  историю команд, лог или репозиторий.

`REASONING_EFFORT` — общий профиль, который каждый клиент преобразует в
нативную настройку выбранной модели. Известные несовместимые пары модель/профиль
отклоняются при старте. OpenAI GPT-5.6 принимает `none`, `low`, `medium`,
`high`, `xhigh`, `max`. GPT-6 Sol и Luna принимают те же уровни; GPT-6 Astra
принимает `low`, `medium`, `high`, `xhigh`, `max`.
Gemini преобразует `xhigh`/`max` в `high`.

`gpt-6.2-sol` и `gpt-6.2-astra` также принимают `low`, `medium`, `high`, `xhigh`,
`max`. При `none` или `minimal` бот сообщит об ошибке при старте. Модели работают
через Responses API с MCP-инструментами. `OPENAI_TEMPERATURE` для них игнорируется.
[Параметры GPT‑6.2 в OpenAI API](https://developers.openai.com/api/docs/guides/latest-model#update-api-and-model-parameters).

DeepSeek использует [нативные параметры thinking](https://api-docs.deepseek.com/guides/thinking_mode/):
`none` отключает reasoning, `minimal`/`low` преобразуются в `low`,
`medium`/`high`/`xhigh` — в `high`, `max` — в `max`. Модели Flash принимают
скриншоты в OpenAI-совместимом формате `image_url` согласно
[официальному Vision API](https://api-docs.deepseek.com/guides/vision/).
Для V4.1 Flash укажите `DEEPSEEK_MODEL=deepseek-flash`. Старый
`deepseek-v4-flash` временно маршрутизируется к V4.1 Flash, поэтому это
совместимый алиас, а не отдельная версия модели.

Groq использует [нативные параметры reasoning](https://console.groq.com/docs/reasoning):

| Модели Groq | Преобразование `REASONING_EFFORT` |
|---|---|
| `openai/gpt-oss-20b`, `openai/gpt-oss-120b`, `openai/gpt-oss-safeguard-20b` | `none`/`minimal` → `low`, `low`/`medium`/`high` без изменений, `xhigh`/`max` → `high` |
| `qwen/qwen3-32b`, `qwen/qwen3.6-27b` | `none` отключает reasoning; остальные профили → `default` |
| `qwen/qwen3.8-27b` | `none` отключает reasoning, `minimal` → `low`, `low`/`medium`/`high` без изменений, `xhigh`/`max` → `high` |

У GPT-OSS reasoning всегда включён: при `none` бот предупреждает в логе и
выбирает минимальный уровень `low`. Для Llama и моделей без известных клиенту
настроек reasoning дополнительные параметры не отправляются. GPT-OSS получает
`include_reasoning=false`, Qwen — `reasoning_format=hidden`, в том числе когда
инструментов MCP нет. Пользователю и в историю диалога передаётся только ответ;
блоки `<think>` из нестандартных ответов дополнительно удаляются парсером.

OpenRouter преобразует `REASONING_EFFORT` по нативным правилам моделей:

| Модели OpenRouter | Преобразование `REASONING_EFFORT` |
|---|---|
| `z-ai/glm-5.3-flash`, `z-ai/glm-4.7` | `none` → `reasoning: {"enabled": false}`; остальные профили (`minimal`, `low`, `medium`, `high`, `xhigh`, `max`) → `reasoning: {"enabled": true}` |
| `z-ai/glm-5.3` | `none` запрещён (ошибка валидации при старте); `minimal`/`low` → `low`, `medium`/`high`/`xhigh` → `high`, `max` → `max` (`reasoning: {"effort": <effective>}`) |
| Неизвестные модели | Параметр `reasoning` не передаётся в теле запроса; в логе INFO фиксируется сообщение о пропуске неиспользуемого профиля |

Z.AI использует нативные параметры `thinking` и `reasoning_effort`:

| Модели Z.AI | Преобразование `REASONING_EFFORT` |
|---|---|
| `glm-4.7` | `none` → `thinking: {"type": "disabled"}`; остальные профили → `thinking: {"type": "enabled"}` (без поля `reasoning_effort`) |
| `glm-5.3-flash`, `glm-5.3-flashx` | Рассуждения всегда включены; `none`/`minimal`/`low` → `low`, `medium`/`high` → `high`, `xhigh`/`max` → `max`. Передаются `reasoning_effort` и `thinking: {"type": "enabled", "clear_thinking": false}`; `none` сохраняет совместимость конфигурации, но не отключает обязательные рассуждения модели |
| `glm-5.3` | `none` запрещён (ошибка валидации при старте); `minimal`/`low` → `low`, `medium`/`high`/`xhigh` → `high`, `max` → `max` (`thinking: {"type": "enabled"}`, `reasoning_effort: <effective>`) |
| Неизвестные модели | Параметры `thinking` и `reasoning_effort` не передаются в теле запроса; в логе INFO фиксируется сообщение о пропуске неиспользуемого профиля |

Внутри нативного цикла вызова MCP-инструментов токены рассуждений (`reasoning`, `reasoning_details`, `reasoning_content`) сохраняются в контексте текущего хода, чтобы модель удерживала последовательность действий между вызовами инструментов. При этом токены рассуждений никогда не попадают в итоговый ответ пользователю, не сохраняются в постоянную историю чата БД и не передаются другим моделям при переключении по fallback.

#### Семантика повторов (retry) и таймаутов

- Для каждого провайдера настраивается независимый таймаут HTTP-запросов (по умолчанию `120.0` секунд через поля `*_TIMEOUT_SECONDS`). Допустимы только положительные конечные числа.
- Все исходящие HTTP-запросы используют единую политику из 3 попыток с экспоненциальным backoff и джиттером для временных сбоев: HTTP `408`, `429`, `500`, `502`, `503`, `504`, сетевые тайм-ауты и ошибки соединения (транспортные ошибки).
- Клиентские ошибки (HTTP `400`, `401`, `403`, `404`, `413`, `422`), а также бизнес-ошибки в теле ответа (например, код `1113` исчерпания баланса или код `1210` в Z.AI) не вызывают бесполезных повторных запросов к тому же endpoint, а сразу переводят ход на fallback (если статус входит в список разрешённых) либо возвращают ошибку.
- Автоматическая смена или эвристическая подмена endpoint отсутствует: запросы направляются строго по сконфигурированному URL.

### База данных и образы

| Переменная | По умолчанию | Описание |
|---|---|---|
| `POSTGRES_USER` / `PGVECTOR_USER` | `bot` | Пользователь базы; значения должны совпадать |
| `POSTGRES_PASSWORD` / `PGVECTOR_PASSWORD` | — | Пароль базы; значения должны совпадать |
| `POSTGRES_DB` / `PGVECTOR_DB` | `vpnsupport` | Название базы; значения должны совпадать |
| `PGVECTOR_HOST` | `pgvector` | Адрес базы данных |
| `PGVECTOR_PORT` | `5432` | Порт базы данных |
| `BOT_TAG` | `latest` | Тег образа бота |
| `MCP_TAG` | `v3.3.0` | Тег образа интеграции с Remnawave |
| `PEIPIVO_MCP_TAG` | `2.0.0` | Тег образа peipivo-mcp |

## Использование в Telegram

### Команды пользователя

- `/start` — начать новый диалог и сбросить предыдущий контекст.
- `/help` — показать возможности и команды.
- `/operator` — позвать живого оператора.

### Команды администратора

- `/stats` — показать 10 пользователей с наибольшим расходом токенов.
- `/stats N` — показать первые N пользователей, от 1 до 100.
- `/stats TELEGRAM_ID` — показать статистику конкретного пользователя.
- `/stats clear` — удалить всю статистику токенов.
- `/gaps` — показать частые вопросы, на которые не хватило базы знаний.
- `/gaps clear` — удалить накопленный список таких вопросов.

Команды `/stats` и `/gaps` доступны только ID из
`TELEGRAM_SUPPORT_ADMIN_TELEGRAM_IDS`. Очистка выполняется сразу и необратима.

### Работа оператора

Оператор отвечает пользователю обычным сообщением внутри его топика. После
ответа бот временно перестаёт вести этот диалог, чтобы не перебивать человека.

Команда `/ask <вопрос>` позволяет оператору запросить ответ у модели. Ответ
отправляется пользователю от имени бота и дублируется в топик. Команда полезна,
когда оператор уже ведёт диалог, но хочет воспользоваться базой знаний и
данными Remnawave.

## База знаний

FAQ находится в `faq/faq.json`. Запись может содержать:

- `question` — вопрос;
- `answer` — готовый ответ;
- `keywords` — дополнительные формулировки для поиска;
- `image` — имя иллюстрации из `faq/images/`.

Если для ответа указана иллюстрация, бот отправляет её пользователю после
текста и показывает оператору в топике поддержки.

### Изолированные проверки контрактов

Go unit-тесты в `internal/eval`, `internal/llm`, `internal/mcp` и `internal/rag`
проверяют контекст, mock-историю/инструменты, продуктовые правила FAQ и чистый
оценщик ответов по сохранённым JSON-сценариям. Реальные provider API и БД не нужны.
Живой opt-in benchmark CLI и его внешние integration-сценарии удалены.

```bash
go test ./internal/eval ./internal/llm ./internal/mcp ./internal/rag
```

При использовании готового Docker-образа FAQ уже включён в него. После
изменения FAQ или иллюстраций пересоберите образ и перезапустите бота:

```bash
docker build -t mitetenov/supportbot:latest .
docker compose up -d --wait support-bot
```

## Тикеты Peipivo

Бот отвечает на сообщения, которые пользователи пишут в чат «Поддержка»
Peipivo Mini App или веб-кабинета. Ответ появляется в чате от имени поддержки.
У каждого пользователя один топик в форум-группе поддержки: туда приходят и
его сообщения боту в Telegram, и сообщения из чата Peipivo. Аккаунт без Telegram
получает топик по своему адресу почты.

### Что получает пользователь и оператор

- Бот отвечает на новые тикеты и новые сообщения в открытых тикетах. В вопрос
  модели попадают тема тикета и последние сообщения пользователя.
- Для пользователей с привязанным Telegram доступны данные Peipivo и
  Remnawave; для аккаунтов без Telegram — данные Peipivo (по закреплённому
  `user_id`) и подписка в Remnawave вместе со ссылкой.
- Пользователь может приложить фото, видео и файлы. Бот пересылает их в топик.
  Сообщение только из вложений бот сразу передаёт оператору с высоким
  приоритетом и сам на него не отвечает.
- Когда нужен человек, тикет получает высокий приоритет, а оператор видит
  уведомление в группе поддержки.
- Пока оператор ведёт диалог, бот передаёт новые сообщения в топик пользователя.
  После 30 минут без ответа оператора бот может ответить на следующее сообщение
  пользователя. Переданные оператору сообщения остаются у оператора.
- Бот периодически проверяет открытые тикеты, поэтому пропущенное уведомление
  не приводит к потере обращения.

### Настройка

> **Перед первым включением разберите старые тикеты.** Бот обработает все
> тикеты в статусах `open` и `pending`, включая старые.

1. Добавьте в `.env` бота:

```env
PEIPIVO_SUPPORT_API_URL=http://peipivo-bot:8080/internal/support
PEIPIVO_SUPPORT_API_KEY=same_as_SUPPORT_BOT_API_KEY
PEIPIVO_SUPPORT_POLL_INTERVAL_SECONDS=60
PEIPIVO_SUPPORT_MAX_CONCURRENT_TICKETS=5
```

Без `PEIPIVO_SUPPORT_API_URL` обработка тикетов выключена.

2. Необязательно: для мгновенной доставки задайте одинаковый секрет (не короче
   32 символов) в `PEIPIVO_SUPPORT_WEBHOOK_SECRET` бота и
   `SUPPORT_BOT_WEBHOOK_SECRET` backend, а в `SUPPORT_BOT_WEBHOOK_URL` backend —
   адрес бота с путём `/peipivo/tickets/webhook`. Если backend ходит к боту не
   по общей Docker-сети, опубликуйте порт оверлеем:

```bash
docker compose -f docker-compose.yml -f docker-compose.webhook.yml up -d
```

По умолчанию порт `8080` публикуется только на `127.0.0.1`
(`PEIPIVO_WEBHOOK_BIND`).

3. Откройте тестовый тикет и убедитесь, что ответ появился в Mini App, а копия
   обращения — в форум-группе поддержки.

### Работа оператора с тикетом

- Ответ из топика уходит туда, где пользователь писал последним. Если последнее
  сообщение пришло из чата Peipivo, ответ появляется в Mini App и кабинете. Если
  пользователь написал боту в Telegram, ответ приходит ему в личные сообщения.
  Ответ в топике аккаунта без Telegram всегда идёт в чат Peipivo.
- В чат Peipivo можно отправить текст, а также фото, видео или файл до 20 МБ с
  подписью или без неё. Стикеры и другие типы сообщений не доставляются, бот
  сообщает об этом в топике.
- Старые топики «Peipivo №…» продолжают работать: ответ в них попадает в их
  тикет.
- Когда оператор отвечает пользователю, бот временно перестаёт вести этот
  тикет.

## Выбор модели

Провайдер и модель меняются через `.env`; пересобирать образ не нужно, достаточно
перезапустить бота.

| Провайдер | Поддерживаемые модели | Скриншоты | Можно использовать для индекса FAQ |
|---|---|---|---|
| OpenAI | `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6-astra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-5.6-sol`, `gpt-5.6-terra`, `gpt-5.6-luna` | да | да |
| Gemini | `gemini-3.6-flash`, `gemini-3.5-flash`, `gemini-3.5-flash-lite`, `gemini-3.1-flash-lite` | да | да |
| DeepSeek | `deepseek-flash` (V4.1 Flash), `deepseek-v4-flash` (временный алиас), `deepseek-v4-pro` | да, только Flash | нет |
| Groq | `llama-3.3-70b-versatile` и другие модели Groq | нет | нет |

## Логирование

Уровень задаётся единственной переменной `BOT_LOG_LEVEL` в `.env`. После её
изменения перезапустите бот.

| Уровень | Что попадает в журнал |
|---|---|
| `ERROR` | Только неуспешные операции: тип ошибки, код или HTTP-статус и место сбоя. |
| `INFO` | Старт и остановка, выбранные LLM-провайдер/модель/effort, переход на fallback, факт вызова MCP или RAG и описания загруженных MCP-инструментов. |
| `TRACE` | Всё из `INFO` и `ERROR`, а также полные текстовые обмены Telegram, LLM, MCP, служебного API Peipivo, RAG и SQL-параметры. |

По умолчанию используется `INFO`. Для локального тестового бота задайте
`BOT_LOG_LEVEL=TRACE`: в журнал попадут тексты переписки и полные payloads.
Ключи, токены, cookies, пароли и URL с credential-частью скрываются на любом
уровне. Отдельно передаваемые бинарные файлы не копируются в текстовый журнал:
для них фиксируются метаданные операции и результат. Этот параметр управляет
только процессом supportBot, а не внутренними журналами PostgreSQL, MCP и
reverse proxy.

Текстовые HTTP-ответы фиксируются после их чтения приложением. Логирование
не вычитывает потоки самостоятельно; для SSE и потоков без указанного текстового
типа содержимого записываются только метаданные.

## Локальная разработка

Требуется Go 1.27.3.

```bash
go build -o supportbot ./cmd/supportbot
./supportbot                 # читает .env и переменные окружения
./supportbot healthcheck
```

Проверки перед отправкой изменений:

```bash
go vet ./...
go test -race ./...
```

Тесты с реальной PostgreSQL/pgvector и отдельными MCP-процессами удалены.
Исторические результаты переноса находятся в
[validation.md](docs/go-migration/validation.md); текущие проверки описаны в
[docs/ci.md](docs/ci.md). Настройки запуска и отката — в
[operations.md](docs/go-migration/operations.md).

Живой evaluator с provider API/pgvector удалён; чистый scorer и изолированные
mock/JSON unit-контракты сохранены.
`go run ./cmd/verify cache` сохраняет измерение Docker build-cache без запуска
приложения. DB-обёртка cmd/check, runtimeprobe и ручные smoke/runtime test harnesses
удалены; Dockerfile проверяется сборкой.
Версия для публикации выбирается из `VERSION` и тегов Docker Hub командой
`go run ./cmd/nextversion mitetenov/supportbot`.

## Обновление MCP 3.2.0 → 3.2.1

Порядок миграции на сервере:

```bash
cd /root/supportBot
cp .env .env.pre-mcp-3.2.1
sed -i 's/^MCP_TAG=.*/MCP_TAG=v3.2.1/' .env
docker compose pull mcp-remnawave
docker compose up -d --wait mcp-remnawave
docker compose pull support-bot
docker compose up -d --wait support-bot
```

- Однократное обновление MCP очищает старую singleton-сессию.
- После деплоя обеих версий перезапуск бота `docker compose restart support-bot` безопасен и не перезапускает MCP.
- При работе на v3.2.0 аварийным восстановлением остаётся `docker compose up -d --force-recreate mcp-remnawave support-bot`, но для штатного деплоя оно больше не требуется.

## Go development standard

Go 1.27.3 is shared by the module, CI and Docker. CI uses Ubuntu 26.04,
verified SHA-pinned Actions, module consistency and verification, formatting,
vet, golangci-lint v2.15.0, unit/race tests with mock and in-process HTTP fixtures,
and a static production build. PR/manual validation checks the scratch runtime
without registry credentials. Weekly Dependabot covers Go, Docker and Actions,
grouping minor/patch updates separately from major updates. Publication preserves
the serialized dynamic Docker version picker and linux/amd64 image contract.
The manual deployment workflow is separate and is never invoked by validation.

Current standard: Go 1.27.3, Ubuntu 26.04, SHA-pinned Actions, module tidy/verify,
format/vet/golangci-lint v2.15.0, isolated unit/mock and race tests, production and
Docker builds. Weekly Dependabot covers Go, Docker and Actions; minor/patch groups
exclude majors. Real database, subprocess/service and FFmpeg integration tests
and test-only fixtures were removed by request. Production runtime dependencies,
health commands, persisted formats and operational utilities remain unchanged.
Historical integration results above describe the earlier test scope.

# CLAUDE.md

Краткая навигация по проекту для будущих сессий Claude Code.

## Проект

`bsetup-push` — совместимая замена push-сервера Bitrix (`bx-push-server` 3.1.0, Node.js) на Go.
Бинарник — `bsetup-pushd`. Это шина доставки коротких сообщений в браузер: клиент держит WebSocket или
long-polling на маршрут подписки, PHP-модуль `pull` публикует сообщения HTTP-запросом во внутренней
сети, доступ разграничивают HMAC-подписи на общем ключе.

**Цель — встать вместо оригинала без правки клиентов, а не повторить его построчно.** Всё, что видит
клиент, воспроизводится точно; всё, что он не видит, спроектировано заново. Граница проходит по
[`docs/architecture.md`](docs/architecture.md) §2 и зафиксирована в
[ADR-0001](docs/adr/0001-compatibility-boundary.md).

Три режима работы — это пресеты трёх независимых драйверов, а не ветки кода: `standalone` (sqlite,
локальная шина, ноль внешних сервисов), `single` (внешняя инфраструктура, один инстанс), `cluster`
(несколько инстансов).

Факты об оригинале собраны в [`docs/compatibility.md`](docs/compatibility.md) (внешний контракт до
байта) и [`docs/deployment.md`](docs/deployment.md) (устройство целевой среды); их источник — исходники
`bx-push-server` 3.1.0 и опыты на стенде с ним.

## Стек

- **Go** 1.27, патч закреплён: `toolchain go1.27.4` в `go.mod` и `GOTOOLCHAIN` в Makefile; сборка `CGO_ENABLED=0`, статический бинарь
- **HTTP**: стандартный `net/http`; у `[[listener]]` `WriteTimeout` не задаётся сознательно — он убьёт long-polling (у служебного слушателя он есть: long-polling там не живёт)
- **WebSocket**: `github.com/coder/websocket` ([ADR-0016](docs/adr/0016-websocket-library.md))
- **Wire**: `google.golang.org/protobuf`; кодогенерация — `make proto` (buf через `go run`, `protoc` в системе не нужен)
- **Конфиг**: TOML (`github.com/BurntSushi/toml`) — основной файл, фрагменты `conf.d` (`include`) и файлы арендаторов `tenants.d` (`[tenants] include`) — + переопределение через env с префиксом `BSPUSH_` (арендатор — по `id`: `BSPUSH_TENANT_<ID>_*`)
- **Хранилища**: `modernc.org/sqlite`, `github.com/redis/go-redis/v9`, `github.com/go-sql-driver/mysql`, `github.com/jackc/pgx/v5`
- **Логи**: `log/slog` (text в dev, JSON в проде)
- **Метрики**: `github.com/prometheus/client_golang`
- **Тесты**: `testing` + `github.com/stretchr/testify`

Обоснование каждой зависимости и отвергнутые альтернативы — в
[`docs/dependencies.md`](docs/dependencies.md). Новая строка в `go.mod` без записи туда же не
добавляется.

## Команды

Всё через Makefile — актуальная версия в [`Makefile`](./Makefile):

| Цель | Действие |
|------|----------|
| `make build` | Собрать `bin/bsetup-pushd` (статически, `CGO_ENABLED=0`) |
| `make run` | Локальный запуск на `configs/dev.toml` |
| `make test` | Тесты с `-race -count=1 -shuffle=on` |
| `make test/cover` | Тесты + HTML-отчёт покрытия |
| `make test/backends` | Тесты против живых redis/mysql/postgres, пакеты по одному (нужны DSN в окружении: `TEST_REDIS_DSN` и далее) |
| `make test/acceptance` | Стенд bitrix-env: nginx роли, `.deb` под systemd, PHP-форма, клиенты pull.js, перечитывание, остановка и апгрейд под трафиком (нужен Docker) |
| `make bench/linux` | Linux-замеры в контейнерах: соединения, рассылка, медленные, волна докачки, доставка sqlite/redis |
| `make test/load` | Нагрузочный сценарий WebSocket (NFR-23); `BSPUSH_LOAD_CONNS`, `BSPUSH_LOAD_TRANSPORT=tcp\|pipe` |
| `make test/nginx` | nginx из `deployment.md` §5 и конфиг роли bitrix-env перед сервером: `nginx -t`, граница доверия, клиенты (Docker) |
| `make vet` | `go vet ./...` |
| `make lint` | `golangci-lint run ./...` |
| `make tidy` | `go mod tidy -v` |
| `make audit` | `vet` + `lint` + `test` + `filesize` + `trace` + `links` + `mutate/check` + `tidy -diff` — обязательно перед коммитом |
| `make links` | Ссылки документации без сети: файлы, якоря, домены внешних адресов |
| `make test/quickstart` | Быстрый старт README как написан (порты 8080, 9010, 9090) |
| `make test/compose` | compose из `deployment.md` §3: `config`, `up`, `/healthz`, публикация и доставка (Docker) |
| `make trace` | Трассируемость: строка `docs/traceability.md` на каждый FR/NFR, названные тесты есть в `go test -list` |
| `make fuzz` | Поиск по каждой фазз-цели `FUZZTIME` (умолчание `30s`); находка — в `testdata/fuzz` пакета |
| `make vuln` | `govulncheck` (нужна сеть, в `audit` не входит; ночной прогон CI) |
| `make mutate` | Мутационная проверка: `MUTANTS=core\|transport\|sabotage`, `IDS="C06 R01"`; `make mutate/check` (в `audit`) — подмены всех наборов применимы к коду |
| `make build/harness` | Собрать харнессы `test/` (тег `harness`) |
| `make lint/workflows` | `actionlint` по `.github/workflows` |
| `make ci-local` | Повторить job'ы CI на временных контейнерах (`scripts/ci-local.sh`) |
| `make proto` | Сгенерировать Go-код из `api/proto` |
| `make licenses` | Пересобрать `THIRD_PARTY_LICENSES` (go-licenses; после любого изменения `go.mod`) |
| `make release` | Выпуск из тега `vX.Y.Z[-пре]` на чистом дереве (`RELEASE_TAG`, если тегов несколько): `dist/release/<версия>/` |
| `make test/deb` | Жизненный цикл `.deb` под systemd без сети на Debian 12 и 13 |
| `make lint/deb` | `lintian` по пакетам, замечание сверх подавленных — отказ |
| `make test/image` | Проверка образа запуском: версия, метки, лицензии, пробы, остановка |
| `make scan/image`, `make scan/oci` | trivy по образу и по каждой платформе архива OCI |
| `make scan/base`, `make scan/oci/base` | trivy по пакетам базы образа без порога по степени (ночной прогон, выпуск) |
| `make sbom`, `make test/sbom` | SBOM CycloneDX без хешей генератора; два прогона с разными `GOMODCACHE` совпадают |
| `make build/linux` | Кросс-собрать статические бинари `linux/amd64` и `linux/arm64` в `dist/` |
| `make package/deb` | Пакеты `.deb` для Debian 12 и 13, обе архитектуры (версия — `VERSION`) |
| `make package/docker` | Docker-образ `bsetup-pushd:local` платформы этой машины |
| `make package/oci` | Образ `linux/amd64,arm64` архивом OCI в `dist/` |

## Стиль кода

При проектировании и написании кода ориентироваться на:

- [Go Language Specification](https://go.dev/ref/spec)
- [Effective Go](https://go.dev/doc/effective_go)
- [Standard Go Project Layout (RU)](https://raw.githubusercontent.com/golang-standards/project-layout/refs/heads/master/README_ru.md)
- Alex Edwards — книги **«Let's Go»** и **«Let's Go Further»**
- [Alex Edwards Articles › tutorial](https://www.alexedwards.net/blog?tag=tutorial)

## Стиль тестов

При проектировании и написании тестов ориентироваться на Yegor Bugayenko — **«Angry Tests»**
([манифест принципов](https://raw.githubusercontent.com/yegor256/at/refs/heads/master/README.md)):
информативные `*f`-сообщения в ассершнах, `require.Eventually` вместо `time.Sleep`, тесты через
публичный API пакета.

Тестовые векторы (подписи, `mid`, кадры, заголовки) вынимаются из скриптов `smoke.py` и
`binary_mode.py` стенда оригинала в табличные тесты и golden-файлы. Живой стенд с Node-эталоном не
поднимаем.

## Архитектурные особенности

- **Единый бинарник** `cmd/bsetup-pushd` — подкоманды `serve | inspect | config | reload | version`;
  весь DI и лайфсайкл собираются в `internal/app`.
- **Три ортогональных порта** — `Store` (история и выдача `mid`), `Bus` (доставка между инстансами),
  `Presence` (метки присутствия и реестр процессов). Интерфейсы объявлены на стороне потребителя, в
  `internal/push`; реализации в `internal/backend/{memory,sqlite,redis,sqldb}` о потребителе не знают.
  Режим в конфиге лишь подставляет умолчания драйверов ([ADR-0003](docs/adr/0003-three-ports-and-modes.md)).
- **`internal/` плоский по слоям** — без `service/`, `repository/`, `handler/`. Единственная
  допустимая вложенность — семейство взаимозаменяемых реализаций одного интерфейса под
  `internal/backend/`, по образцу драйверов `database/sql`.
- **Доменный тип сообщения — сгенерированный protobuf-тип.** Формат провода и есть контракт; это
  убирает слой конверсий и целый класс ошибок вроде «`created` уехал из `fixed32` в `varint`»
  ([ADR-0013](docs/adr/0013-protobuf-as-domain-type.md)).
- **Состав `mid` изменён при сохранении формата** — первые 10 цифр это время создания сообщения, а не
  дата первого запуска кластера. Это делает возможной сборку мусора и чинит поломку докачки после
  очистки хранилища ([ADR-0002](docs/adr/0002-message-id.md)). Формат снаружи прежний: 26 десятичных
  цифр, 13 байт.
- **Мультиарендность с самого начала** — арендаторы из конфига и/или БД, изоляция логическая по
  `tenant_id` в ключах и первичных ключах. Арендаторы только явные: ни одного — отказ при старте;
  единственный включённый арендатор обслуживает любой запрос — кроме чужого Basic-логина при
  `basic`-арендаторе и чужого `clientId` облачного режима; префикс `/<id>/` сверяется с ним;
  отключённый единственный (таблица при `tenants.source` ∈ `{sql, both}`) — `4036` на всё, — и
  однопортальная установка мультиарендности не замечает
  ([ADR-0012](docs/adr/0012-multitenancy.md),
  [ADR-0067](docs/adr/0067-explicit-tenants-only.md), [ADR-0078](docs/adr/0078-tenant-path-prefix.md)).
- **Режим процесса и защита публикации.** `server.cloud_mode` — один на процесс (смена — перезапуск):
  обычный режим — у арендатора `publish_auth` (`network` или `basic`: логин `id`, пароль
  `publish_secret`), облачный — подпись `signature=` каждой публикации без регистрации и сервера
  лицензий. Отказ публикации (`4026`) портал не видит — он в метрике и записи `warn`
  ([ADR-0075](docs/adr/0075-publish-auth-per-tenant.md),
  [ADR-0076](docs/adr/0076-pull-shared-mode-without-registration.md)).
- **Реестр соединений шардирован** по приватному каналу (256 шардов под `RWMutex`); рассылка копирует
  список получателей под `RLock` и пишет вне блокировки.
- **На арендатора — один конвейер публикаций**: партия подряд идущих групп фиксируется одной
  операцией `Store.Commit` (выдача `mid` и запись), затем рассылается по сообщению; шина — своей
  горутиной арендатора в том же порядке; подписка встаёт в реестр раньше чтения истории, а с
  курсором — ещё и после конца текущей партии. Порядок `mid` = порядок истории = порядок рассылки
  ([ADR-0039](docs/adr/0039-write-before-broadcast.md), [ADR-0040](docs/adr/0040-batch-commit.md)).
- **На соединение — одна горутина-писатель** с очередью, ограниченной только байтами
  (`server.max_buffer_bytes`): так сохраняется порядок доставки, который в однопоточном Node
  получался бесплатно, и появляется backpressure. Переполнение буфера закрывает соединение — клиент
  переподключится и докачает по `mid` ([ADR-0005](docs/adr/0005-slow-client.md),
  [ADR-0043](docs/adr/0043-writer-buffer-in-bytes.md)).
- **Реестр осознанных отклонений** — `docs/adr/`. Любое расхождение с оригиналом обязано иметь ADR с
  отвергнутой альтернативой. Отклонения, важные пользователю, продублированы человеческим языком в
  [`docs/differences.md`](docs/differences.md).

## Принципы работы с кодом

- **Тонкие обработчики**: в `internal/transport` — только разбор запроса, вызов ядра, отображение
  ошибок и сериализация. Любая логика с `if`/`switch` по бизнес-правилам уезжает в `internal/push`.
- **Sentinel-ошибки отображаются одним централизованным хелпером**, а не повторяющимися `errors.Is` в
  каждом обработчике. Ошибка протокола — это тройка «код `40xx` → HTTP-статус → WS close-код».
- **`request_id` живёт в логгере, а не в каждом `LogAttrs`**: middleware кладёт логгер с атрибутом в
  контекст, обработчики достают его оттуда. Фоновые и доменные компоненты принимают логгер полем с
  фолбэком на `slog.Default()`; `slog.SetDefault` вызывается единожды в корне запуска.
- **Ни одного молчаливого отказа.** Там, где оригинал глотал ошибку, у нас лог уровня `error` или
  счётчик метрики, а лучше и то и другое. Там, где отказ неустраним, — явный отказ при старте вместо
  неработающей конфигурации.
- **Файлы уровня пакета держим компактными** (~250 строк); переросшие режутся по сущностям и
  протоколам, а не по слоям.
- **Не вводим новые зависимости без причины.** `go.mod` целенаправленно минимальный; обоснование —
  в `docs/dependencies.md`.
- **Не «улучшаем» молча.** Поведение оригинала, выглядящее багом, либо воспроизводится, либо меняется
  через ADR. Список того, что воспроизводится намеренно, — в `docs/architecture.md` и
  `docs/differences.md`.

## Go-скиллы при правке кода

Скиллы `samber/cc-skills-golang` закреплены на `d68d80a` и лежат вне репозитория:
`~/.claude/skill-library/cc-skills-golang@d68d80a/golang-<name>/SKILL.md`. Плагин не ставится,
скиллы не подгружаются автоматически. При правке пакета читаются общие правила и секция нужного
скилла из [`docs/go-skills.md`](docs/go-skills.md) — проектного чек-листа с переопределениями;
оригинал SKILL.md открывается лишь при сомнении в пункте. Режим — Review,
последовательно: Orchestration/Audit mode скиллов, fan-out субагентов и ultrathink не применяются.

| Пакет | Скиллы в режиме Review |
|---|---|
| `push`, `hub`, `channel` | concurrency, safety, context, error-handling |
| `transport`, `protocol` | concurrency, context, error-handling, security, data-structures |
| `backend/*` | database, data-structures, safety |
| `app`, `cmd`, `config`, `tenant`, `stats`, `logrepeat` | dependency-injection, structs-interfaces, design-patterns, context |
| везде | code-style, naming; lint держит `.golangci.yml` (`make lint`) |

Находка против `docs/compatibility.md`, ADR или этого файла не правится молча — она выносится на
решение заказчика и оформляется ADR.

## Документация

| Тема | Файл |
|---|---|
| Устройство: порты, режимы, потоки данных, конкурентность | [docs/architecture.md](docs/architecture.md) |
| Требования, проверяемые утверждения FR/NFR | [docs/requirements.md](docs/requirements.md) |
| Трассируемость требований → тесты | [docs/traceability.md](docs/traceability.md) |
| Внешний контракт до последнего байта | [docs/compatibility.md](docs/compatibility.md) |
| Отличия от оригинала — для пользователя | [docs/differences.md](docs/differences.md) |
| Справочник конфигурации | [docs/configuration.md](docs/configuration.md) |
| Разработка: команды, структура, тесты, кодогенерация | [docs/development.md](docs/development.md) |
| Развёртывание и интеграция с nginx и PHP, замена, обновление, неисправности | [docs/deployment.md](docs/deployment.md) |
| Реестр зависимостей с обоснованием | [docs/dependencies.md](docs/dependencies.md) |
| Принятые решения | [docs/adr/](docs/adr/README.md) |
| Проектный чек-лист Go-скиллов | [docs/go-skills.md](docs/go-skills.md) |

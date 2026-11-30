# Разработка

Документ — для тех, кто пишет код в `bsetup-push`: цикл разработки, раскладка репозитория, соглашения
кода и тестов. Архитектура и её обоснование — в [`architecture.md`](architecture.md), проверяемые
требования — в [`requirements.md`](requirements.md), внешний контракт до байта — в
[`compatibility.md`](compatibility.md), обоснование каждой рантайм-зависимости — в
[`dependencies.md`](dependencies.md), отклонения от оригинала с разбором альтернатив — в [`adr/`](adr/).

## 1. Требования к окружению

Единственное, что нужно поставить, — **Go 1.27** или новее. Патч закреплён: `go.mod` несёт
`go 1.27.0` и директиву `toolchain go1.27.4`, а `Makefile` экспортирует `GOTOOLCHAIN ?= go1.27.4`.
Так всё, что запускает `make`, идёт на одном патче, даже если в системе стоит Go другого патча:
первый запуск скачает go1.27.4 в кеш модулей. Директивы `toolchain` самой по себе для этого мало —
более новый локальный Go она не останавливает. `golangci-lint` собирается тем же закреплённым
тулчейном и обязан знать формат данных экспорта его стандартной библиотеки, поэтому версия линтера идёт
за тулчейном (v2.5.0 формата go1.27 не знал и не работал вовсе; `dependencies.md` §4.3, §5). Прямой
`go test` мимо `make` идёт на локальном Go; тесты обязаны быть зелёными и на нём.

Больше ничего: `golangci-lint`, `buf`, `govulncheck` и `actionlint` в систему не устанавливаются,
все запускаются через `go run` с версией, зашитой в `Makefile`:

```
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
BUF           := go run github.com/bufbuild/buf/cmd/buf@v1.47.2
GOVULNCHECK   := go run golang.org/x/vuln/cmd/govulncheck@v1.8.0
ACTIONLINT    := go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
```

Сверх того `python3` (только стандартная библиотека) нужен `make mutate` и `make audit` — в него
входит `make mutate/check` — и `make test/image`: таблицу арендаторов SQLite для образа он заводит
модулем `sqlite3`; `make ci-local` и стендам `test/acceptance/` — Docker.

Первый запуск `make lint` или `make proto` один раз тянет модуль инструмента в `GOMODCACHE` — для
этого нужна сеть; `make lint` (и `make audit` через него) ходит в сеть и дальше: `config verify`
каждый раз скачивает схему конфига с `golangci-lint.run` (§2). Требованию NFR-28 («установка пакета не требует доступа в сеть») это не
противоречит: NFR-28 — про установку поставляемого артефакта (DEB, Docker-образ, бинарь), а не про
цикл разработки; конечная сборка идёт из закоммиченного кода и ни `buf`, ни `golangci-lint` не трогает.

`protoc` в систему не ставится и не нужен — вся кодогенерация идёт через `buf` (§7). Живые `redis`,
`mysql`, `postgres` нужны только по желанию, для `make test/backends` (§5); весь остальной цикл —
`build`, `run`, `test`, `vet`, `lint`, `audit`, `proto` — работает на драйверах `memory` и `sqlite`
без единого внешнего сервиса. `modernc.org/sqlite` выбран не просто так: это чистый Go без cgo, что
и позволяет `CGO_ENABLED=0` держаться даже с драйвером sqlite в наборе (NFR-27).

`gofmt` и `goimports` включены как форматтеры `golangci-lint` — отдельно их вызывать не нужно,
`make lint` проверяет форматирование сам. `.editorconfig` задаёт табы для `*.go` и два пробела для
`*.{toml,yml,yaml,json,md,proto}` на случай редактора без интеграции с Go-форматтерами.

Строки кода — до 120 знаков (табуляция считается за один знак): длинный вызов, сигнатуру и литерал
переносит `golines`, форматтер включён в `.golangci.yml` (`max-len: 120`, `tab-len: 1`; комментарии,
теги структур и цепочки через точку он не трогает, сгенерированный `internal/protocol/pb/`
исключён), и `make lint` отказывает на строке, которую форматтер перенёс бы иначе. Приводит файл к
нужному виду `golangci-lint fmt ./путь/...` (так же через `go run …@v2.15.0`), руками переносить не
надо. Строка-литерал длиннее предела (текст отказа, SQL, строка таблицы) остаётся как есть: разрез
`"…"+"…"` ломает поиск текста по журналу. Директива `//nolint` обязана стоять на той строке, где
линтер видит замечание: у перенесённого вызова это первая строка (`f( //nolint:…`), а длинную
причину пишут обычным комментарием над строкой.

### Линтеры

`.golangci.yml` — конфиг схемы v2 (под пришпиленный `golangci-lint@v2.15.0`), таймаут запуска 5 минут,
тесты линтуются наравне с остальным кодом (`tests: true`), файлы за тегами `backends`, `harness`,
`load` — тоже (`run.build-tags`). Вывод не обрезается: `issues.max-issues-per-linter` и
`max-same-issues` равны `0` (умолчания v2 молча прятали попадания сверх трёх одинаковых).
`make lint` первой строкой проверяет схему самого конфига (`golangci-lint config verify`): невалидный
ключ иначе действовал бы молча.

| Категория | Линтеры |
|---|---|
| Включены | `errcheck` (+ `check-type-assertions`) · `govet` (`enable-all` без `fieldalignment`) · `ineffassign` · `staticcheck` · `unused` · `gocritic` · `revive` · `gosec` · `unparam` |
| Корректность и ресурсы | `errorlint` (с `errorf: false`) · `nilerr` · `copyloopvar` · `durationcheck` · `reassign` · `rowserrcheck` · `sqlclosecheck` · `fatcontext` · `bidichk` · `asciicheck` · `makezero` · `errchkjson` · `bodyclose` · `noctx` · `containedctx` · `exhaustive` (с `default-signifies-exhaustive`) |
| Логи и тесты | `sloglint` (с `attr-only`) · `loggercheck` · `usetesting` · `tparallel` · `testifylint` (с `require-f-funcs`, без `encoded-compare`) |
| Стиль | `unconvert` · `usestdlibvars` · `exptostd` · `mirror` · `whitespace` · `predeclared` · `errname` · `intrange` · `perfsprint` · `goconst` (с `min-occurrences: 4`) · `nolintlint` (с `allow-unused: false`, `require-explanation`, `require-specific`) · `protogetter` |
| Форматтеры | `gofmt` · `goimports` · `golines` (`max-len: 120`, `tab-len: 1`) |
| Отключены точечно у `revive` | `var-naming` · `package-comments` · `exported` |

Подавление — только `//nolint:<линтер> // причина` (на той же строке), со ссылкой на ADR, когда
причина в решении проекта; голая директива и директива без причины не принимаются.

Отвергнутые линтеры и настройки — чтобы их не предлагали заново без нового довода:

| Линтер или настройка | Почему не включён |
|---|---|
| `contextcheck` | его срабатывания — намеренные отвязки контекста: остановка, писатель соединения, конвейер арендатора, записи `logrepeat` вне запроса ([ADR-0039](adr/0039-write-before-broadcast.md), [ADR-0042](adr/0042-bounded-shutdown-and-signals.md), [ADR-0043](adr/0043-writer-buffer-in-bytes.md)) |
| `nilnil` | `nil, nil` в проекте значит «значения нет» (курсора, служебного слушателя) и записан в doc-комментарии: три исхода — значение, нет значения, отказ — иначе не различить |
| `forcetypeassert` | то же единственное попадание ловит `errcheck` с `check-type-assertions` |
| `recvcheck` | `config.Duration`: `UnmarshalText` по указателю, остальное по значению — идиома `TextUnmarshaler`, как у `time.Time`; `String` на указателе печатал бы в отказах валидатора `%!s(…)` |
| `thelper` | почти все попадания ложные: подтесты контрактных наборов `testX(t, factory)` и поля-функции таблиц |
| `paralleltest` | в проекте нет ни одного `t.Parallel()`: тесты делят `slog.Default` и стенды, включение — больше тысячи правок, а будущее страхует `tparallel` |
| `dupword` | попадания ложные: `end end` — валидный Lua в скриптах Redis |
| `misspell` | комментарии русские, английский словарь ничего не ловит |
| `gocritic` сверх умолчаний (`enabled-tags`) | сотня попаданий, большая часть — `hugeParam` у конструкторов, которые зовутся один раз |
| `modernize` | есть в закреплённом v2.15.0, не включён: включение — отдельное решение |
| `gofumpt` | форматирование проекта — `gofmt`, `goimports` и `golines`; дерево ради другого форматтера не переформатируется |
| `errcheck`: `check-blank` | в рабочем коде десятки намеренных `_ = x.Close()` на путях, где ошибку некуда деть |
| `errorlint`: `errorf` | образец `fmt.Errorf("%w: …: %v", Sentinel, cause)` намеренный: код отказа достаёт `protocol.CodeOf`, а потребителя `errors.Is` по причине нет |
| `testifylint`: `encoded-compare` | тела ответов и кадры — побайтный контракт: `JSONEq` не видит порядка ключей и пробелов, которые видит клиент |

Проектный чек-лист Go-скиллов с переопределениями под этот репозиторий — [`go-skills.md`](go-skills.md).

В golangci-lint v2 список `revive.rules` в `.golangci.yml` **заменяет** набор правил `revive` по
умолчанию, а не дополняет его — перечислить в нём только то, что нужно выключить, значило бы
включить ровно эти два-три правила и выключить всё остальное, ровно наоборот задуманному. Поэтому
в `.golangci.yml` выписан весь набор правил `revive` по умолчанию явно, а `var-naming`,
`package-comments` и `exported` помечены `disabled: true`. Отключение этих трёх — сознательное
решение: документация уходит через `docs/` и точечные doc-комменты там, где решение неочевидно
(§4), а не через массовые заглушки ради линтера.

Исключения по пути:

| Путь | Что отключено | Почему |
|---|---|---|
| `_test\.go` | `unparam` | хелперы тестов принимают параметры про запас — «всегда получает одно значение» там шум |
| `_test\.go` | `bodyclose`, `noctx` | `websocket.Dial` и Hijack не открывают тела, `http.Get` к `httptest`-серверу контекста не требует; в рабочем коде и харнессах оба линтера действуют |
| `_test\.go` | `gosec`, только `G101`, `G115`, `G204`, `G301`, `G304`, `G306` | временные каталоги (`t.TempDir`), свои бинари и фиктивные ключи; остальные коды (`G112`, `G202`, `G302` …) в тестах действуют |
| `internal/protocol/pb/` | `revive`, `gocritic`, `staticcheck`, `unused` | сгенерированный protobuf-код, подгонять его под линтер незачем |

## 2. Цели Makefile

`.DEFAULT_GOAL := help` — голый `make` печатает список целей (парсит собственные `## `-комментарии
Makefile через `awk`).

| Цель | Действие |
|---|---|
| `make help` | список целей с описаниями |
| `make build` | `mkdir -p bin`; `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X bsetup-push/internal/version.Version=$(VERSION)" -o bin/bsetup-pushd ./cmd/bsetup-pushd`; `VERSION` — тег `vX.Y.Z[-пре]` без «v» либо `git describe --tags --always --dirty`, без git — `dev` |
| `make build/linux` | кросс-сборка статических бинарей `linux/amd64` и `linux/arm64` в `dist/bsetup-pushd-linux-<арх>` (NFR-27) с `-buildvcs=false`: тот же файл уходит в пакеты, выпуск и совпадает с бинарём образа ([ADR-0047](adr/0047-release-from-tag.md)); на darwin/arm64 внешний тулчейн не нужен |
| `make run` | `go run ./cmd/bsetup-pushd serve -config configs/dev.toml` — локальный запуск, dev-режим (text-логи, `standalone`) |
| `make test` | `go test -race -count=1 -shuffle=on ./...` — порядок тестов внутри пакета случаен на каждом прогоне, и зависимость одного теста от состояния, оставленного другим, всплывает сразу; зерно печатается в выводе (`-test.shuffle N`) и повторяет порядок |
| `make test/cover` | `go test -race -coverprofile=cover.out ./...`, затем `go tool cover -html=cover.out` — без `-count=1`, то есть в отличие от `make test` покрытие может браться из кеша тестов |
| `make test/backends` | `go test -race -count=1 -tags backends ./...` — драйверы и их проводка против живых redis/mysql/postgres, нужны DSN в окружении (§5); пакеты идут параллельно, как и в `make test` |
| `make test/load` | два запуска `go test -count=1 -tags load -timeout 30m -v ./internal/transport/`: `TestWebSocketHoldsManyConnections` — нагрузочный сценарий WebSocket (NFR-23, куча, стеки и RSS на соединение), и отдельным процессом `TestSlowClientsKeepMemoryBounded` — тысяча медленных клиентов на `pipe` против предела `N × max_buffer_bytes × 1,2 + 64 МиБ` (NFR-26, ADR-0043), §5 |
| `make test/quickstart` | `bash test/quickstart/run.sh` — быстрый старт `README.md` исполняется так, как написан: блоки bash раздела склеиваются в один сценарий, `serve` уходит в фон до `/healthz`, проверяются `config`, доставка подписчику и `inspect`; нужны свободные порты 8080, 9010, 9090 (job `audit`, §11) |
| `make test/compose` | `bash test/compose/run.sh` — compose из `deployment.md` §3: `docker compose config`, сборка, `up`, `/healthz`, публикация и доставка подписчику (нужен Docker), §11 |
| `make test/redis-cluster` | `bash test/redis-cluster/run.sh` — драйвер `redis` на одноузловом Redis Cluster ([ADR-0082](adr/0082-redis-cluster.md)): контейнер `redis-server --cluster-enabled yes` со всеми слотами на одном узле (образ — из `test/redis-ha/compose.yaml`), узел объявляет `127.0.0.1` и проброшенный порт, и тесты драйвера `-run RedisCluster` с тегом `backends` и `-race` на этой машине; один узел ловит `CROSSSLOT` так же, как кластер из многих; контейнер снимается с томом при любом исходе; нужен Docker, §5 и §11 |
| `make test/redis-ha` | `bash test/redis-ha/run.sh` — драйвер `redis` на Redis Sentinel ([ADR-0081](adr/0081-redis-sentinel.md)) и Redis Cluster ([ADR-0082](adr/0082-redis-cluster.md)): стенд compose `test/redis-ha/compose.yaml` — мастер, реплика, три Sentinel, шесть узлов кластера (три мастера с репликами, кластер собирает `run.sh`) — и тесты драйвера с тегом `backends`, собранные под Linux, в контейнере сети стенда: контрактные наборы и переключение мастера `SENTINEL FAILOVER` и `CLUSTER FAILOVER`, `BSPUSH_REDIS_HA_FAILOVERS` раз подряд (умолчание 3); нужен Docker, §5 и §11 |
| `make test/sql-ha` | `bash test/sql-ha/run.sh` — PostgreSQL 16 primary/standby ([ADR-0083](adr/0083-postgresql-ha.md)): стенд compose `test/sql-ha/compose.yaml` — потоковая репликация и синхронное подтверждение на образе `postgres:16` с digest из §5.1 `dependencies.md` — и `test/sql-ha.TestPostgresHAFailover` на хосте с `-race`: выбор writer обеими формами многоадресного DSN, молчащий первый адрес, затем фенсинг primary, promotion standby и восстановление прежних пулов и живого процесса без пересоздания; нужен Docker Compose, §5 и §11 |
| `make test/nginx` | `bash test/nginx/run.sh` — nginx из `deployment.md` §5 и конфиг роли bitrix-env перед сервером в контейнере: `nginx -t`, граница доверия, клиенты (нужен Docker), §11 |
| `make bench/buslag` | `bash test/bench/buslag.sh` — задержка межинстансной шины в контейнерах одной сети: два инстанса `cluster` (бинарь рабочего дерева или `BSPUSH_BENCH_BINARY`) на общем Redis 7 и харнесс `test/stress/buslag`; каждый прогон — на свежих процессах и пустом Redis; `BSPUSH_BUSLAG_RUNS` — прогоны вида «издатели`x`сообщения»; контейнеры, их тома и сеть удаляет сама цель (нужен Docker) |
| `make bench/linux` | `bash test/bench/linux.sh` — Linux-замеры в контейнерах одной сети: сервер (бинарь рабочего дерева или `BSPUSH_BENCH_BINARY`) и нагрузка `test/bench/conns` — 10 000 простаивающих WebSocket и long-polling (RSS, куча, стеки по метрикам самого сервера), рассылка 10 000 подписчикам одного канала, 1000 медленных клиентов, волна 10 000 переподключений с докачкой (читающих и молчащих), доставка `test/bench/publish -c 50` на sqlite и redis (медиана пяти) и `make test/load`; `BSPUSH_BENCH_SCALE` — ряд линейности WebSocket (нужен Docker) |
| `make vet` | `go vet ./...` |
| `make lint` | `golangci-lint config verify`, затем `golangci-lint run ./...` через `go run`, конфиг `.golangci.yml`; нужна сеть: `config verify` при каждом запуске скачивает схему конфига с `golangci-lint.run` (локальной схемы v2.5 в модуле инструмента нет) |
| `make tidy` | `go mod tidy -v` |
| `make filesize` | `go run ./scripts/filesize` — проверка NFR-03 (§4): файл рабочего кода не длиннее 300 строк |
| `make docwidth` | `go run ./scripts/docwidth` — новые строки Markdown не длиннее 100 знаков: строки, добавленные или переписанные от точки ответвления от `main` (`git merge-base`, иначе `origin/main`, иначе только незакоммиченные — с записью об этом; база — `DOCWIDTH_BASE`), вместе с новыми файлами; таблицы, блоки кода, заголовки и строки без пробела (длинная ссылка, путь) не проверяются. Старые длинные строки отказа не дают. В CI с неглубоким клоном (`fetch-depth` по умолчанию) ни `main`, ни точки ответвления нет, и проверка сводится к незакоммиченным строкам, то есть ни к чему: ширину проверяет `make audit` автора до коммита |
| `make trace` | `go run ./scripts/trace` — у каждого FR и NFR из `requirements.md` есть строка таблицы трассируемости в [`traceability.md`](traceability.md), у строки — тест или иная проверка, и каждый названный тест существует по `go test -tags backends,load -list` (§5) |
| `make links` | `go run ./scripts/links` — ссылки документации без сети: у относительной ссылки есть файл или каталог, у ссылки с якорем — заголовок с таким якорем (как его строит GitHub), внешний адрес — URL http(s) на домен из списка в скрипте; блоки кода не проверяются (§5) |
| `make audit` | `vet` → `lint` → `test` → `filesize` → `docwidth` → `trace` → `links` → `mutate/check`, затем `go mod tidy -diff`; обязательное условие любого коммита (NFR-01); через `lint` нужен доступ к `golangci-lint.run` (схема конфига — см. строку `make lint`) |
| `make vuln` | `govulncheck ./...` через `go run` — известные уязвимости в достижимом коде, включая стандартную библиотеку закреплённого тулчейна; нужна сеть (база vuln.go.dev), поэтому в `audit` не входит и идёт ночным прогоном CI; в отличие от неё `make lint` и `make audit` сети нуждаются всегда — `config verify` ходит на `golangci-lint.run` |
| `make licenses` | `go install` закреплённого `go-licenses` в `bin/tools`, затем `go run ./scripts/licenses` — пересобрать `THIRD_PARTY_LICENSES` для `linux/amd64` и `linux/arm64`: лицензии, уведомления рядом с ними, ссылка на исходники MPL-2.0, лицензия стандартной библиотеки Go; лицензия вне разрешённых `dependencies.md` §7 — отказ. Нужна сеть; обязательна после любого изменения `go.mod` — иначе краснеет `TestThirdPartyLicensesCoverEveryModuleOfTheBuild` (§10) |
| `make lint/workflows` | `actionlint` через `go run` по `.github/workflows/` (§11) |
| `make build/harness` | `go build -tags harness ./test/...` — харнессы компилируются, чтобы не сгнить (§5) |
| `make fuzz` | `bash scripts/fuzz.sh` — поиск по каждой фазз-цели `internal/` в течение `FUZZTIME` (умолчание `30s`); цели находит `go test -list`, находка останавливает прогон (§5). В `audit` не входит; ночной прогон CI — `FUZZTIME=60s` |
| `make mutate` | `python3 -I scripts/mutate/mutate.py $(MUTANTS) $(IDS)` — мутационная проверка тестов на копии дерева (§5) |
| `make mutate/check` | `python3 -I scripts/mutate/mutate.py --check` — без прогона тестов: каждая подмена всех наборов находится в коде ровно один раз; правка кода, на который нацелен мутант, без его переноса — отказ `make audit`: иначе мутант молча выпадал бы из проверки |
| `make ci-local` | `bash scripts/ci-local.sh` — job'ы CI на этой машине, сервисы — временными контейнерами (§11) |
| `make proto` | `buf generate` через `go run` — кодогенерация из `api/proto`, `protoc` в системе не нужен (§7) |
| `make package/deb` | пакеты `.deb` для Debian 12 и 13, обе архитектуры, в `dist/` из бинарей `build/linux`; версия пакета выводится из `VERSION` (§10) |
| `make test/deb` | жизненный цикл пакета под systemd без сети на Debian 12 и 13 (`test/acceptance/deb-lifecycle.sh`): два пакета архитектуры этой машины — кандидат `0.0.1-rc.1` и выпуск `0.0.1` — и пакеты апгрейдов, пересобранные из выпуска в контейнере; установка, портал без ключа, песочница, перечитывание, порталы `basic`, порт `443` с дроп-ином и пара TLS без перезапуска, апгрейды без tty — с вопросом о conffile и без, с отвергнутой конфигурацией, отказом перезапуска, запретом `policy-rc.d` и отключённым юнитом, — удаление, purge, установка поверх оставшейся группы (§10) |
| `make test/acceptance` | стенд приёмки выпуска (`test/acceptance/stand/run.sh`): машина bitrix-env без живого портала — пакеты `ACCEPT_OLD` (`0.0.1-rc.1`) и `ACCEPT_NEW` (`0.0.1`) Debian 12 архитектуры этой машины, сервис под systemd по `deployment.md` §7 — ключ в `tenants.d/default.toml`, копия фрагмента bitrix-env на `WS_HOST` сети стенда, nginx роли push-server с upstream'ами на hostname, векторы `smoke.py` и `binary_mode.py`, обходы, мобильные порты, формы хита PHP, клиенты pull.js под трафиком, под ним — `systemctl reload` без обрывов подписки, мягкая остановка и апгрейд пакета (§10, §11) |
| `make lint/deb` | `package/deb`, затем `lintian --fail-on error,warning --pedantic` по пакетам текущей `VERSION` во временном контейнере без сети (`test/acceptance/lintian.sh`): замечание сверх подавленных файлом пакета — отказ (`deployment.md` §4.2) |
| `make package/docker` | образ `$(IMAGE)` (по умолчанию `bsetup-pushd:local`) платформы этой машины из `build/package/Dockerfile` (`docker buildx build --load`): `VERSION`, `REVISION`, `CREATED` и `SOURCE_DATE_EPOCH` — аргументами сборки, без аттестаций buildx |
| `make package/oci` | тот же образ под `linux/amd64` и `linux/arm64` одним архивом OCI `dist/bsetup-pushd-<версия>-oci.tar` (`--output type=oci,rewrite-timestamp=true`, имя `$(IMAGE_NAME):<версия>`): кросс-компиляция без эмуляции; архив одного коммита воспроизводим на холодном кеше сборки — `make release` собирает с `DOCKER_BUILD_FLAGS=--no-cache` ([ADR-0047](adr/0047-release-from-tag.md)) |
| `make test/image` | `bash test/acceptance/image.sh $(IMAGE) $(VERSION)` — версия, метки, пользователь, `STOPSIGNAL`, отсутствие `VOLUME`, лицензии и раскладка в образе, отказ без ключа портала, ключ переменной и из смонтированного файла, `docker kill -s HUP`, арендаторы из таблицы SQLite, слушатель TLS с парой каталогом и `docker kill -s HUP`, публикация `basic` с секретом из файла, облачный процесс с префиксом `/default/`, `/healthz` и `/readyz` снаружи, публикация на `9010` снаружи контейнера, мягкая остановка с кодом 0 (§10; нужны Docker и `python3` с модулем `sqlite3`; образ цель не собирает — сперва `make package/docker`) |
| `make scan/image` | trivy (образ по digest, в контейнере) по образу `$(IMAGE)` в Docker: HIGH и CRITICAL с исправлением — отказ; кеш базы — `.cache/trivy` (нужна сеть) |
| `make scan/oci` | то же по каждой платформе архива `$(OCI_ARCHIVE)`: макет OCI платформы готовит `go run ./scripts/oci layout` — trivy из многоплатформенного макета берёт первую платформу и `--platform` не слушает |
| `make scan/base`, `make scan/oci/base` | trivy по пакетам базы образа (`--pkg-types os`) **без порога по степени**: исправленная уязвимость любой степени — отказ. У DSA бывает степень UNKNOWN (DSA-6572-1, корни `ca-certificates`), и порог HIGH/CRITICAL её не видит; ночной прогон — образ, выпуск — архив (§11) |
| `make sbom` | `go install` закреплённого `cyclonedx-gomod` в `bin/tools`, SBOM CycloneDX по платформе (`-std -noserial -notimestamp`, без `-licenses`) и `go run ./scripts/sbom normalize` — без хешей генератора: SBOM одного тега одинаков на любой машине (§10) |
| `make test/sbom` | `bash test/sbom/run.sh` — `make sbom` дважды, с кешами машины и с пустыми `GOMODCACHE`/`GOCACHE`: хеши генератора разные, SBOM — одинаковые байт в байт (нужна сеть; job `audit`, §11) |
| `make release` | `bash scripts/release.sh` — выпуск из тега `vX.Y.Z[-пре]` на HEAD на чистом дереве (`RELEASE_TAG` — если тегов версии на HEAD несколько); без тега, с двумя тегами без `RELEASE_TAG`, с пререлизом с цифры и на грязном дереве (включая неотслеживаемые файлы) отказывает до сборки; полный набор с самопроверкой — в `dist/release/<версия>/` (§10, [ADR-0047](adr/0047-release-from-tag.md)) |
| `make lint/release` | lintian по пакетам выпуска `dist/release/$(VERSION)/*.deb` — тем самым файлам, что уходят в GitHub Release (job `release`) |
| `make clean` | `rm -rf bin cover.out dist` |

`make audit` гоняется локально перед коммитом; CI повторяет те же цели, а не изобретает свои (§11).

## 3. Структура репозитория

```
cmd/bsetup-pushd/          точка входа; подкоманды serve | inspect | config | reload | version
                            на стандартном flag с вложенными FlagSet на подкоманду
internal/
  app/                      DI-корень: сборка графа зависимостей в одной точке, таблицы
                             фабрик драйверов, лайфсайкл, сигналы, graceful shutdown
  config/                   TOML + env-override (BSPUSH_*), пресеты
                             режимов standalone|single|cluster, валидация, таблицы допустимых
                             значений драйверов
  version/                  версия из ldflags
  channel/                  Ref, разбор CHANNEL_ID, Verifier, пять схем HMAC
  tenant/                   арендаторы; интерфейс KeyResolver и его реализации над
                             [[tenant]] конфига и таблицей БД
  protocol/                 MessageID, легаси-текстовый кодек, кодек кадра protobuf
                             (без length-префикса), коды ошибок 4010–4036 и таблица
                             отображения «ошибка → код» (CodeOf)
    pb/                      сгенерированный protobuf-код (make proto), коммитится
  push/                     ядро: публикация, подписка, модель доверия, лимиты;
                             consumer-side интерфейсы Store, Bus, Presence
  hub/                      локальный реестр соединений (256 шардов), доставка,
                             трансляция публичных каналов в приватные
  transport/                Connection, polling, websocket, httprequest, роутер, CORS
  backend/                  реализации портов, семейство под общей крышей:
    memory/                  Store(memory), Presence(memory) и Bus(local) — тривиальный
                              no-op: в standalone пересылать между инстансами некому
    sqlite/                  Store(sqlite) через modernc.org/sqlite, без cgo
    redis/                   Store(redis) + Bus(redis) + Presence(redis) через go-redis/v9
    sqldb/                   Store и Presence поверх database/sql: driver=mysql через
                              go-sql-driver/mysql, driver=postgres через pgx/v5/stdlib;
                              у Presence диалект виден из dsn, поэтому его обслуживает и
                              путь к файлу SQLite (драйвер presence.driver = "sql")
  stats/                     счётчики процесса (живые соединения по транспортам) и запись
                              процесса в реестре процессов, которую читают восстановление
                              шины и inspect -processes; порт Presence видит через
                              собственный узкий интерфейс; метрики Prometheus
  logrepeat/                 прореживание повторяющихся записей журнала об отказах: одна
                              запись ключа на окно, число подавленных — в следующей;
                              общий механизм ядра, транспорта и драйвера redis
api/proto/                  .proto — исходники protobuf-схемы, дословно как у оригинала
configs/                    пресеты конфигурации: standalone.toml, single.toml,
                             cluster.toml, dev.toml (make run); образцы conf.d/bitrix-env.toml
                             (8 слушателей: 8010–8015 sub, 9010/9011 pub+rest) и
                             tenants.d/example.toml
build/package/               артефакты поставки и тесты к ним:
  systemd/                    юнит bsetup-pushd.service — ставится в /usr/lib/systemd/system
  config/                     основной файл /etc/bsetup-pushd/config.toml пакета (config.toml) и
                               образа (docker.toml), портал default образа без ключа
                               (docker-default.toml)
  logrotate/                  шаблон /etc/logrotate.d/bsetup-pushd (только файловый sink)
  Dockerfile                  сборка на $BUILDPLATFORM + distroless/static-debian13:nonroot
  deb/                        control.in, conffiles, postinst, prerm, postrm, copyright.head
                               (заголовок DEP-5), lintian-overrides; build.sh — аргументы,
                               версия и запечатывание dpkg-deb, stage.sh — раскладка дерева
  *_test.go                   пакет packaging: тесты состава поставки, без dpkg и без сети
THIRD_PARTY_LICENSES         лицензии вкомпилированного в бинарь (make licenses)
docs/                        architecture.md, requirements.md, compatibility.md,
                             configuration.md, deployment.md, dependencies.md,
                             development.md (этот файл), differences.md, traceability.md,
                             go-skills.md, adr/
scripts/
  filesize/                  проверка NFR-03 (make filesize, входит в audit)
  docwidth/                  ширина новых строк Markdown (make docwidth, входит в audit)
  trace/                     трассируемость требований: docs/traceability.md и go test -list (make trace)
  links/                     ссылки документации без сети (make links)
  mutate/                    прогонщик мутантов и наборы sets/{core,transport,sabotage}.py
  sbom/                      нормализация и самопроверка SBOM выпуска (make sbom, make release)
  licenses/                  сборка THIRD_PARTY_LICENSES из отчёта go-licenses (make licenses)
  oci/                       чтение архива OCI: метки и бинарь платформ, макет одной платформы
  release.sh                 выпуск из тега (make release)
  fuzz.sh                    поиск по всем фазз-целям (make fuzz)
  ci-local.sh                повтор job'ов .github/workflows на этой машине
test/                        харнессы и стенды — не тесты Go, а программы и сценарии:
  stress/lp, stress/ws,       стресс доставки long-polling и WebSocket (тег harness); xkey — батч
  stress/xkey, stress/burst,  PHP-формы «K сообщений в канал A, одно в B» против подписок на A/B;
  stress/buslag               burst — запрос из N сообщений одному подписчику WebSocket; buslag —
                              задержка и потери шины между двумя инстансами кластера
  bench/publish               нагрузка POST /pub/ (тег harness)
  bench/conns, bench/linux.sh память соединений, рассылка, медленные клиенты, волна докачки на живом
                               процессе по его метрикам; Linux-замеры в контейнерах (make bench/linux)
  bench/buslag.sh             задержка шины двух инстансов cluster в контейнерах (make bench/buslag)
  acceptance/                 жизненный цикл .deb под systemd (deb-lifecycle.sh,
                               systemd.Dockerfile), lintian (lintian.sh, lintian.Dockerfile),
                               проверка образа (image.sh), сценарии отказа хранилища (e2e.sh),
                               чек-лист приёмки выпуска (CHECKLIST.md), стенд bitrix-env (stand/)
                               и его клиенты — PHP-форма и pull.js (bitrix/, тег harness)
  nginx/                      nginx из deployment.md §5 и роли bitrix-env перед сервером (run.sh, scenarios.sh)
  compose/                    compose из deployment.md §3: config, up, /healthz, публикация (run.sh)
.github/workflows/           ci.yml (audit, nginx, compose, redis-ha, sql-ha, backends, deb, image,
                             acceptance), nightly.yml (vuln, fuzz), release.yml (выпуск по тегу v*)
Makefile                     цели §2
go.mod                       module bsetup-push, go 1.27.0, toolchain go1.27.4
.golangci.yml                конфиг golangci-lint v2 (§1)
```

Под `internal/backend/` рядом с контрактными наборами живёт `storestress` — нагрузочные проверки
порта Store поверх живых драйверов, целиком за тегом `backends`; под `internal/config/testdata/`
— `hostile/`, враждебные конфигурации: у каждой — ожидаемый отказ или предупреждение
(`TestHostileConfigurations`).

`internal/` плоский по слоям — без `service/`, `repository/`, `handler/`. Вложенность допустима для
семейства взаимозаменяемых реализаций одного интерфейса под общей крышей, как у `internal/backend/`,
по образцу драйверов `database/sql`, и для сгенерированного кода `internal/protocol/pb/`.

Таблица драйверов из architecture.md §3 не 1-в-1 с каталогами `internal/backend/`: имя драйвера в
конфиге (`store.driver`, `bus.driver`, `presence.driver`) — это ключ таблицы фабрик в `internal/app`,
а не имя пакета. `mysql` и `postgres` — два разных ключа, обе реализации живут в одном пакете
`sqldb/`, различаясь диалектом SQL внутри; у порта Presence ключ, наоборот, один на все диалекты —
`sql`, а диалект определяется по `dsn` (configuration.md §5). Разброс по портам:

| Пакет | Store | Bus | Presence |
|---|---|---|---|
| `memory/` | ✓ (`memory`) | ✓ (`local`, no-op) | ✓ (`memory`) |
| `sqlite/` | ✓ (`sqlite`) | — | — |
| `redis/` | ✓ (`redis`) | ✓ (`redis`) | ✓ (`redis`) |
| `sqldb/` | ✓ (`mysql`, `postgres`) | — | ✓ (`sql`: mysql, postgres, sqlite) |

Историю сообщений на файле SQLite ведёт `sqlite/`, а не `sqldb/`: второе описание одной и той же
схемы разъехалось бы при первой правке. По той же причине таблица арендаторов на SQLite принадлежит
`sqlite/`, а на MySQL и PostgreSQL — `sqldb/`; запрос к ней один на все диалекты и живёт в
`internal/tenant`.

## 4. Правила кода

**Ошибки — `%w` с коротким контекстом.** `fmt.Errorf("<что делали>: %w", err)`, без пересказа
аргументов и уж тем более без включения в текст секретов (ключей подписи, DSN) — они не должны
попасть в лог даже через цепочку `%w` (NFR-22). Контекст — одно короткое предложение о том, какая
операция сорвалась, а не полный путь вызова: это уже даёт `errors.Is`/`errors.As` на вызывающей
стороне и не дублирует то, что и так видно из стека вызовов теста. Отказ разбора строки
подключения — постоянный текст без `%w`: и `*url.Error`, и ошибки разборщиков драйверов цитируют
строку или её фрагменты (у пароля с `/` его начало попадает в `invalid port ":…" after host`), а
надёжно отредактировать строку, которая не разобралась, нельзя. Сюда же относится строка, которую
`url.Parse` принял, но `@` в ней оказался вне учётных данных (пароль, начатый `/`, `?` или `#`): её
драйвер отвергает до своего разборщика. Правило «`@` вне учётных данных» одно —
`config.AtOutsideUserinfo`, — и им пользуются и `RedactDSN`, и драйверы `redis` и `sqldb`. Постоянный
текст свой у каждой формы строки (у URL — подсказка про экранирование, у ключ=значение PostgreSQL —
про кавычки); строка, которую pgx разобрал, но чей параметр отверг (`sslmode`, `connect_timeout`),
получает причину pgx, взятую из копии его отказа с пустой строкой подключения.

**Sentinel-ошибки — рядом с типом, который их возвращает, отображение — централизованно.**
`internal/channel`, `internal/tenant`, `internal/push` объявляют `var Err... = errors.New(...)` там,
где ошибка рождается: например `channel.ErrBadFormat` и `channel.ErrBadSignature` под кодом `4010`,
`tenant.ErrUnknown` под `4036`, `tenant.ErrMissingID` под `4025`, `push.ErrTooManyChannels` под
`4018`. Полная таблица кодов `4010`–`4036` — в `compatibility.md`; в коде ей соответствует одна
таблица отображения ошибка → код → HTTP-статус в `internal/protocol` (пакет и так владеет «кодами
ошибок» по раскладке §3). `internal/transport` вызывает эту таблицу один раз в общей точке выхода
хендлера, а не повторяет `errors.Is` в каждом обработчике маршрута — это как раз то единственное, что
NFR-12 разрешает транспортному слою делать с ошибками («отображение ошибок» наравне с разбором
запроса, вызовом ядра и сериализацией).

**Логи — `log/slog`, типизированные атрибуты, `request_id` в контексте.** Атрибуты — через
`slog.String`, `slog.Int64`, `slog.Duration` и так далее, а не форматирование значения прямо в текст
сообщения: это единообразно ложится и в text-, и в JSON-обработчик (§10 architecture.md). Две
дисциплины по типу компонента:

- транспортный слой запросозависим — middleware кладёт `request_id` в логгер через `slog.With` и
  контекст один раз на входе в обработчик; дальше по стеку логгер достаётся из контекста, а не
  передаётся отдельным параметром и не пересобирается на каждом вызове;
- фоновые и доменные компоненты без запроса — GC протухшего индекса канала, цикл переподключения
  `Bus`, обход `Presence` на предмет мёртвых процессов, рассылка `SERVER_RESTART` при остановке — не
  видят `request_id`; логгер приходит им полем при конструировании в `internal/app` (DI-корень) с
  `slog.Default()` как запасным вариантом только в тестах.

**Метрики — тем же правилом.** Реестр Prometheus живёт в `internal/stats`, а события в него подают
потребители через собственные узкие интерфейсы `Metrics`: в `internal/push` (публикации, доставки,
задержки хранилища, отказы драйверов), `internal/hub` (переполнение буфера писателя) и
`internal/transport` (соединения по транспортам, отказы определения арендатора, протокол v5,
неканонический request-target, отказы WebSocket). Ни один из них клиент Prometheus не импортирует. Значения меток при этом выписаны
дважды — в `stats` и у потребителя, — потому что общий пакет констант замкнул бы импорт в цикл
(`stats` импортирует `push`); совпадение множеств проверяет тест
`TestMetricLabelValuesAgreeAcrossPackages` в `internal/app`, единственном пакете, который видит все
три.

**Интерфейсы — на стороне потребителя.** `Store`, `Bus`, `Presence` объявлены в `internal/push`;
реализации в `internal/backend/*` удовлетворяют им структурно и импортируют `internal/push` только
ради типов данных и sentinel-ошибок, логики ядра не зная (architecture.md §3). Тот же принцип — у
`KeyResolver`: интерфейс и реализации над источниками конфига и БД лежат в `internal/tenant`,
`internal/channel.Verifier` получает готовый `KeyResolver` на вход и не знает, откуда взялся ключ
(NFR-11). Смена источника ключей или добавление нового драйвера хранилища не трогает потребителя
интерфейса — только его конкретную инстанциацию в DI-корне.

**DI — в одной функции корня.** Весь граф зависимостей строится в `internal/app`, а не разбросан по
конструкторам в `cmd/bsetup-pushd` и доменных пакетах: `cmd/bsetup-pushd` читает флаги подкоманды и
вызывает ровно одну точку входа `internal/app`, дальше руками ничего не собирает. Это та же точка,
где по имени драйвера из конфига выбирается конкретная реализация `Store`/`Bus`/`Presence`/`KeyResolver`
(таблицы фабрик, §8) и настраивается лайфсайкл — сигналы, graceful shutdown, порядок остановки портов.

Точек входа две: `app.Run` для `serve` и `app.Inspect` для `inspect`. Вторая берёт драйверы из тех
же таблиц фабрик и тот же реестр арендаторов, но поднимает только читающую часть — шину не открывает
вовсе, а хранилище и присутствие только по надобности запроса и только на чтение
([ADR-0029](adr/0029-inspect-through-runtime-ports.md), [ADR-0041](adr/0041-inspect-opens-stores-read-only.md)). Подкоманда `config` в `internal/app` не
заходит: она разбирает конфигурацию и печатает её итог, ничего не открывая. Подкоманда `reload` —
команда `ExecReload` юнита — проверяет конфигурацию, как `config`, и зовёт `app.HandOff`: снимок
переменных `BSPUSH_` ложится в `RUNTIME_DIRECTORY`, а `SIGHUP` уходит процессу `MAINPID`; формат
передачи — пишущая и читающая стороны — живёт в одном файле `internal/app/handoff.go`
([ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)). Окружение, кроме `config.Load`, читает
только `cmd/bsetup-pushd`: снимок `BSPUSH_` для перечитывания (`app.Reload`) и переменные systemd
`RUNTIME_DIRECTORY` и `MAINPID`.

**Файлы — в пределах ~250 строк** (NFR-03). Переросшие режутся по сущностям, не по слоям: например
`internal/transport` — не `request.go` + `response.go` на весь пакет, а по маршруту, который
обслуживает файл (`handler_pub.go`, `handler_sub.go`, `handler_rest.go`, `handler_ws.go`), каждый
со своей моделью доверия и форматом ответа.

Соглашение проверяет `scripts/filesize` в составе `make audit`: `.go`-файл рабочего кода длиннее
300 строк — отказ. Запас до трёхсот оставлен под комментарии, объясняющие решение (NFR-06).
Тесты не проверяются — табличный тест растёт строками таблицы, а не сущностями; сгенерированный
код (заголовок `// Code generated … DO NOT EDIT.`) и `testdata/` — тоже. Исключения из предела
перечисляются в самой программе, и список только убывает: запись о файле, вернувшемся в предел или
исчезнувшем, — тоже отказ, поэтому разрезанный файл уходит из списка тем же коммитом. Правило сверх
проверки: файл длиннее 270 строк режется при первой правке, не дожидаясь трёхсот.

### Комментарии в коде

**Комментарии объясняют «почему», а не «что»** (NFR-06). Комментарий пишется и остаётся, если
несёт хотя бы одно: инвариант, который нужно сохранить; причину порядка операций или выбора;
поведение оригинала, которое код воспроизводит или меняет (ссылка на ADR или `файл.js:строка`);
внешнее ограничение (протокол, драйвер, `net/http`); контракт API, которого не видно из имени
(смысл `nil`, владение срезом, кто вызывает). Неочевидное решение без такого комментария — находка.
Комментарий называет причину решения; следствие, видное из кода, он не пересказывает. Пересказ
следующих строк и doc-комментарий, повторяющий имя, удаляются. `revive` doc-комментария на каждом
экспортированном имени не требует: правила `exported` и `package-comments` выключены (§1).

**Точность.** Имена из кода и конфигурации, названные в комментарии, существуют под этим именем:
идентификаторы, файлы, тесты, ключи, метрики. Запись по ссылке на ADR, FR или NFR утверждает то
же, что комментарий. Умолчание ключа и предел из константы не повторяются числом: комментарий
называет ключ или константу. Коды отказа `40xx`, HTTP-статусы, коды закрытия WebSocket, форматы и
длины на проводе (26 цифр и 13 байт `mid`, 16 байт и 32 hex-символа канала; FR-26,
`compatibility.md` §2.1, §3.1) пишутся числом: это язык контракта.

**У причины один дом.** Причина стоит у кода, который обеспечивает решение. Сквозная причина
записана в одном месте, остальные ссылаются на него идентификатором или номером ADR. Пересказ ADR
сокращается до 1–3 строк со ссылкой на запись.

**Без истории.** Комментарий описывает код в нынешнем виде. «Раньше», «теперь», «после правки»,
«вынесено из X» и статистика воспроизведения дефекта уходят в сообщение коммита или в «Поправки»
ADR.

**Формулировка.** Одна мысль на предложение. Вставка через тире — оборот между двумя тире. В
предложении не больше одной вставки; тире-связка (`// Имя — …`, «X — Y») вставкой не считается.
Усилитель — слово, без которого смысл не меняется: «именно», «ровно» не о количестве, «вовсе»,
«сознательно», «это и есть», «по сути»; усилители удаляются. Не употребляются «является» и
«данный». Оборот «не X, а Y» уместен, только когда X ожидает читатель. Тон нейтральный, время
настоящее, строка комментария Go — около 80 знаков.

**Термины:**

- «процесс» — запущенный `bsetup-pushd`; «инстанс» — он же среди процессов кластера; «узел» — он же
  для балансировщика (`/readyz`, ADR-0027);
- «сервер» — сервер Redis или СУБД, `http.Server` слушателя, сервер лицензий Битрикс; процесс
  `bsetup-pushd` сервером не называется, «push-сервер» — роль в схеме Битрикс;
- «реестр соединений» — `hub` в памяти процесса; «присутствие» — порт `Presence`: метки присутствия
  каналов и реестр процессов; «реестр арендаторов» — `tenant.Registry`. Оборот «реестр
  присутствия» не употребляется.

**Doc-комментарий начинается с имени.** У пакета — `// Package имя — …` или
`// Package имя глагол…`. У типа, поля, константы и переменной — `// Имя — …`. У функции —
`// Имя глагол…` или `// Имя — что отдаёт`. Комментарий над `func Test…`, в том числе
регрессионного, — сценарий и ожидаемый исход в настоящем времени.

**Ссылки.** На документ проекта — `docs/x.md §N`, на решение и требование — номер (`ADR-0039`,
`FR-51`). Исходник оригинала — `файл.js:строка`, как в `compatibility.md`. Исходник Битрикс —
путь от корня модуля и строка; версия модуля — один раз на файл Go, при первой ссылке
(`pull 26.100, lib/config.php:197`).

**Не правятся** директивы `//go:build`, `//go:generate`, `//nolint:<линтер>` и заголовок
`// Code generated … DO NOT EDIT.`; у `//nolint:<линтер> // причина` правится только причина.

## 5. Правила тестов

**Стиль Angry Tests.** Ассершны — с информативными `*f`-сообщениями (`require.Equalf(t, want, got,
"Commit(%q): курсор должен быть монотонен", tenant)`, а не голый `require.Equal`), чтобы упавший тест
называл причину падения без похода в код теста. Ожидание асинхронного эффекта — `require.Eventually`,
а не `time.Sleep`: в этом проекте асинхронных эффектов хватает — закрытие соединения при переполнении
буфера писателя, вытеснение самой старой связи при превышении `max_conn_per_channel`, протухание
метки присутствия по истечении `online_ttl`, срабатывание GC по `channel_ttl`. Где тест ставит
горутину в нужное место, а не ждёт эффекта, — `testing/synctest`: `synctest.Wait()` дожидается, пока
все горутины пузыря встанут на блокирующих операциях (первое применение — сборщик живого за время
чтения истории, `internal/push/catchup_test.go`); у стенда на живом TCP так нельзя — горутины в
`netpoll` стоящими не считаются. Тесты бьют по
публичному API пакета, а не лезут во внутреннее состояние через непроверяемые побочные пути — даже
если тест физически лежит в том же пакете.

**Тесты — рядом с реализацией, в том же пакете.** `push_test.go` объявляет `package push`, а не
`package push_test`: тест использует внутренние вспомогательные конструкторы там, где это упрощает
сборку сценария, но вызывает — по духу Angry Tests — только экспортированные функции и методы типа,
который проверяет.

**`-race` обязателен** (NFR-02) — уже часть цели `test` в Makefile, отдельно включать не нужно, но и
обходить флагом мимо `make test` не следует: гонки в `internal/hub` (шардированный реестр, запись в
сокет вне блокировки) и в горутине-писателе на соединение — ровно то, что `-race` ловит, а
однопоточный оригинал никогда не проявлял.

**Контрактный набор тестов общий для всех драйверов одного порта** (NFR-10). Для каждого из трёх
портов — пакет-хелпер с функцией прогона контракта поверх фабрики: `internal/backend/storetest`
(`storetest.Run(t, newStore)`), `internal/backend/bustest`, `internal/backend/presencetest`. Пакет
не может называться `storetest_test` — его импортируют тесты других пакетов (`internal/backend/memory`,
`.../sqlite`, `.../redis`, `.../sqldb`), а `_test`-пакеты за пределы своего пакета не экспортируются;
тот же приём, что у `net/http/httptest`. Каждый `<driver>_test.go` вызывает общий прогон с своей
фабрикой и добавляет только то, что специфично для конкретного драйвера (например, поведение `sqlite`
при повреждённом файле базы).

**Драйверы с внешними сервисами пропускаются через `t.Skip` при отсутствии DSN.** Двойной барьер: файлы
с тестами `redis`/`mysql`/`postgres` несут `//go:build backends` — без этого тега они не участвуют ни
в `go vet ./...`, ни в `make test`, обычный цикл разработки не требует сети и живых сервисов вовсе.
Внутри `make test/backends` (уже собранного с `-tags backends`) каждый тест дополнительно проверяет
свою переменную окружения (`TEST_REDIS_DSN`, `TEST_MYSQL_DSN`, `TEST_POSTGRES_DSN` — отдельный
namespace от `BSPUSH_*`, это не переопределение конфига, а адрес тестового инстанса) и вызывает
`t.Skip`, если она не задана. Так `make test/backends` можно гонять частично, когда под рукой не все
три сервиса сразу — например, в CI с матрицей по бэкендам, где каждая job поднимает один сервис.
`memory` и `sqlite` в эту категорию не попадают — оба работают без внешнего процесса и тестируются в
обычном `make test`.

Тег покрывает не только `internal/backend/`: сквозная проводка драйвера из конфигурации живёт в
`internal/app` (`run_redis_test.go`) и требует того же живого сервиса, поэтому цель гоняет весь
модуль (`./...`), а не один каталог. Обычный `make test` при этом остаётся без сети: файлы за тегом
в него не попадают.

Пакеты в `make test/backends` идут параллельно, отдельными процессами на одних и тех же
инстансах. Это держат два механизма: схему заводит миграция под блокировкой (ADR-0034) —
одновременный первый DDL на пустом PostgreSQL иначе падал бы на `pg_type_typname_nsp_index`, — а
имя пространства данных теста несёт случайную метку прогона: `bspush_t_<метка>_<номер>`, так что
процессы не делят баз и схем, а остаток упавшего прогона следующему не мешает.

Адреса тестовых инстансов:

| Переменная | Пример | Что нужно от инстанса |
|---|---|---|
| `TEST_REDIS_DSN` | `redis://127.0.0.1:6379/0` | обычный Redis 7; тесты разводятся префиксом ключей |
| `TEST_REDIS_LRU_DSN` | `redis://127.0.0.1:6380/0` | **отдельный** Redis с `maxmemory-policy allkeys-lru`: его ждут отказ хранилища (`TestStoreRefusesEvictingMaxmemoryPolicy`) и предупреждение шины (`TestBusWarnsAboutEvictingPolicyOnceAndWorks`). Переключать политику общего инстанса нельзя — с ним одновременно работают соседние тесты. Без переменной эти тесты пропускаются; в CI инстанс поднят (§11) |
| `TEST_REDIS_SENTINEL_DSN` | `redis+sentinel://:data-secret@sentinel-1:26379/0?master_name=bspush&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=watch-secret` | **стенд** Redis Sentinel — мастер, реплика и три Sentinel: его поднимает `make test/redis-ha` и задаёт адрес сам. Тесты `TestSentinel*` переключают мастера, поэтому на общем Redis `make test/backends` не идут: без переменной они пропускаются. Адрес мастера Sentinel называет IP сети стенда, и тесты идут в контейнере той же сети |
| `TEST_REDIS_CLUSTER_DSN` | `redis+cluster://127.0.0.1:55012` | Redis Cluster: одноузловой со всеми слотами — его поднимает `make test/redis-cluster` (job **backends**) и задаёт адрес сам; кластер из трёх мастеров с репликами — `make test/redis-ha`, адрес `redis+cluster://:data-secret@cluster-1:6379?addr=cluster-2:6379&addr=cluster-3:6379`. Контрактные наборы идут на обоих; тесты переключения `TestRedisClusterFailover…` на кластере без реплик пропускаются, а на стенде переключают его мастеров, — на общий кластер их не направлять |
| `TEST_MYSQL_DSN` | `root:rootpw@tcp(127.0.0.1:3306)/bspush` | MySQL 8.4 или Percona 8.0 под пользователем с правом заводить базы и пользователей; **имя базы в адресе обязательно**: часть тестов (`internal/app`, `cmd/bsetup-pushd`) работает прямо в ней, остальные заводят свою базу на каждый прогон контракта |
| `TEST_POSTGRES_DSN` | `postgres://bspush:pw@127.0.0.1:5432/bspush?sslmode=disable` | PostgreSQL 16 под владельцем базы: тесты заводят схему на прогон и роли для проверки прав |
| `TEST_POSTGRES_HA_PRIMARY_DSN` | `postgres://bspush:pw@127.0.0.1:5433/bspush?sslmode=disable&connect_timeout=1` | **стенд** PostgreSQL primary/standby: его поднимает `make test/sql-ha` и задаёт адрес сам (порт публикуется случайным). Одиночный адрес без `target_session_attrs`: им тест проверяет синхронность и состояние репликации. Все три `TEST_POSTGRES_HA_*` задаются вместе — частичный набор это отказ, а не skip, чтобы недонастроенная цель не стала зелёной |
| `TEST_POSTGRES_HA_STANDBY_DSN` | `postgres://bspush:pw@127.0.0.1:5434/bspush?sslmode=disable&connect_timeout=1` | адрес повышаемой реплики стенда; после остановки primary тест его повышает и сбрасывает `synchronous_standby_names` |
| `TEST_POSTGRES_HA_PROJECT` | `bspush-sql-ha-<время>-<pid>` | имя проекта compose стенда: тест фенсит старый primary командой `docker compose -p <проект> … kill` и чужие контейнеры не трогает |

**Тест-свидетельство дефекта** живёт рядом с кодом, как обычный тест, и пишется до исправления: он
утверждает правильное поведение и увиден красным на неисправленном коде — свидетельство, не
падающее без исправления, не доказывает ничего («Как здесь работают» ниже).

**Фазз-цели** (`fuzz_test.go` в `internal/channel`, `protocol`, `push`, `config`, `transport`) в
обычном `go test` прогоняются на затравках `f.Add` и корпусе `testdata/fuzz/<цель>/` пакета, как
табличные тесты; корпус — векторы стенда и найденные проверками края (кадры хита PHP, пустой
`oneof`, плотная вложенность, NBSP, нулевой курсор). Поиск — `make fuzz` (каждая цель
`FUZZTIME`, умолчание 30 с) или одна цель: `go test -run '^$' -fuzz '^FuzzName$' -fuzztime 30s
./internal/<пакет>`; ночной job `fuzz` гоняет каждую цель минуту. Находка останавливает прогон, а
её входные данные `go test` кладёт в `testdata/fuzz/<цель>/`: дефект исправляется, файл остаётся
затравкой в том же коммите (или расхождение закрывается ADR). Дифференциальные цели сверяют
транспорт с эталоном оригинала, выписанным в тесте по спецификациям ECMAScript и WHATWG URL
независимо от производственного разбора.

**Трассируемость** — `make trace` (входит в `make audit`): таблица трассируемости в
[`traceability.md`](traceability.md) держит строку на каждое требование `requirements.md` с
тестами, которые его доказывают, или с проверкой иначе чем тестом (make-цель, харнесс, ревью). Тест
пишется с пакетом — `internal/app.TestX`: одноимённый тест другого пакета (у контрактных наборов их
по драйверу) не выдаёт себя за удалённый. Скрипт сверяет таблицу с требованиями и спрашивает
существование каждого теста у `go test -list` его пакета со всеми тегами тестов — переименованный
тест, оставшийся в таблице, валит `make audit`. Новое требование входит в `requirements.md` вместе
со строкой таблицы.

**Мутационная проверка** — `make mutate MUTANTS=core IDS="C06 C07"`: прогонщик копирует дерево
во временный каталог, применяет каждую подмену из набора (`scripts/mutate/sets/`) и гоняет тесты
её пакета. Исходы — убит, выжил, не применён (подмена разошлась с кодом), не собирается; код выхода
нулевой, только если все отобранные мутанты убиты. Выживший мутант — дыра в тестах: её закрывает
тест, который этого мутанта убивает; эквивалентный мутант перенацеливается («Как здесь работают»).

**Харнессы** (`test/stress/`, `test/bench/`) — программы `package main` за тегом `harness`: их
запускают против живого процесса (`make run`), а не в `go test`. `make build/harness` и job audit
в CI их компилируют, чтобы они не сгнили между прогонами. Стресс доставки — `go run -tags harness
./test/stress/lp -clients 4 -ws 4 -pubs 8 -per 125 -rounds 1`: клиенты long-polling по правилу
pull.js и подписчики WebSocket на одном канале, итог — потери и инверсии `mid` по каждому клиенту,
ненулевой — код выхода 1. С `-channels 2` клиенты подписаны на два канала, а издатели публикуют в
них по очереди: выборка истории по ключам у SQL и Redis идёт без общей транзакции, и это основной
путь, на котором ищутся потери, — он идёт на полном темпе издателей (`-wsreconnect 0`, `-jitter` по
умолчанию). Отдельная серия `-channels 2
-wsreconnect 400ms -jitter 50` проверяет WebSocket, рвущий соединение в случайный момент и
подключающийся снова с курсором; пониженный темп нужен только ей: накопленное за жизнь соединения
обязано оставаться ниже предела докачки (100 на канал, FR-30), иначе старшее срезал бы сам
протокол. Батч PHP-формы — `go run -tags harness ./test/stress/xkey -lp 8 -ws 2 -pubs 8 -batches 400
-k 1 -gap 1ms` и `-k 20 -pubs 4 -batches 200 -gap 5ms`: издатель кладёт в один `RequestBatch` K
сообщений в канал A и одно в B, клиенты подписаны на оба. Партия конвейера видна в истории раньше,
чем разослана, а sqlite и SQL читают ключи подписки отдельными запросами — `test/stress/lp`,
публикующий по одному сообщению в запросе, этого окна не видит. Итог — потери класса «гонка»,
инверсии и повторы по каждому клиенту (у подписчика WebSocket — любые потери), ненулевой — код
выхода 1. Потери long-polling на пределе докачки (100 событий канала и 200 всего, FR-30) — свойство
протокола: под нагрузкой режим `-k 20` упирается в него, и харнесс считает их отдельно, по `mid` из
доставок других клиентов — подписчиков WebSocket и long-polling (с `-ws 0` — только long-polling):
ответ, срезанный пределом, перешагнул потерянное, — и код выхода они не портят. С `-pubbase`
издатели идут на другой инстанс кластера. Всплеск одному соединению — `go run -tags harness
./test/stress/burst -n 100 -rounds 20 [-expiry 0]`: запрос из ста сообщений одному подписчику
WebSocket, итог — сколько раундов кончились закрытием и сколько сообщений дошло. Шина кластера —
`go run -tags harness ./test/stress/buslag -pub http://P1 -sub http://P2 -pubs 8 -per 3000`:
издатели на первом инстансе, подписчики WebSocket на обоих, итог — получил ли второй всё и с какой
задержкой относительно первого. Пропускная способность — `go run -tags harness ./test/bench/publish
-c 50 -d 10s`: метрика — сообщения, доставленные подписчикам в секунду, а не принятые запросы
(подтверждение уходит до исполнения, ADR-0004); база сравнения — бинарь коммита `21710d0`,
собранный из `git archive` вне рабочего дерева, на той же машине, медиана пяти прогонов.
Клиенты стенда bitrix-env (`test/acceptance/bitrix`) умеют и облачный режим модуля `pull`:
`bitrix php|traffic -key <ключ> -cloud <clientId> -server https://хост:порт -prefix <id> -algo sha256`
— публикация с `clientId` и подписью `signature=` алгоритмом `-algo`, подписчики WebSocket и
long-polling — напрямую к TLS-слушателю на `/<id>/subws/`. Это форма запросов модуля по исходникам
pull 26.100, а не доказательство совместимости с PHP
([ADR-0076](adr/0076-pull-shared-mode-without-registration.md)).

**Нагрузочный сценарий WebSocket вынесен за тег сборки `load`** — по той же причине, что и тесты
драйверов: он держит десятки тысяч соединений, и в обычный `make test` ему делать нечего. Настройки —
переменными окружения:

| Переменная | Умолчание | Смысл |
|---|---|---|
| `BSPUSH_LOAD_CONNS` | `10000` | сколько одновременных соединений поднять |
| `BSPUSH_LOAD_TRANSPORT` | `tcp` | `tcp` — настоящие сокеты петли; `pipe` — соединения в памяти процесса (`net.Pipe`) |
| `BSPUSH_LOAD_SLOW` | `1000` | сколько медленных клиентов поднимает `TestSlowClientsKeepMemoryBounded` (транспорт у него всегда `pipe`) |
| `BSPUSH_LOAD_BUFFER` | `131072` | `max_buffer_bytes` этого сценария, байт |

Транспорт `tcp` честнее — он проходит весь путь через ядро, — но упирается в два предела ОС, и оба
не про сервер, а про то, что клиент живёт в том же процессе. Первый: диапазон эфемерных портов
(на darwin — `net.inet.ip.portrange.first`…`last`, по умолчанию 49152–65535, то есть около 16 тысяч
исходящих соединений на процесс независимо от числа слушателей). Второй: `kern.maxfilesperproc`
(на типовом darwin — 92160 дескрипторов, а соединение стоит двух, клиентского и серверного). Оба
поднимаются `sysctl` от root; без этого `tcp` годится примерно до десяти тысяч соединений — ровно
столько, сколько требует NFR-23.

Транспорт `pipe` этих пределов не имеет вовсе: дескрипторы не тратятся, и сценарий упирается только в
память. Он проходит тот же путь — `http.Server`, апгрейд, сессия, реестр, — минуя лишь сокет ядра,
поэтому измеряет цену самого соединения на стороне сервера. Клиент в обоих режимах написан вручную
(рукопожатие текстом, никакого `websocket.Dial`): клиент библиотеки держит на соединение пару буферов
`bufio` и собственный `http.Transport`, и на сотне тысяч соединений измерялась бы его цена, а не
серверная.

Период ping в сценарии поднят до часа: облегчённый клиент на ping не отвечает, и на прогоне длиннее
двух периодов сервер начал бы законно рвать соединения (FR-16). Сам heartbeat проверяется отдельными
случаями в `internal/transport/handler_ws_test.go`.

### Как здесь работают

Соглашения, которых не проверяет ни линтер, ни `make audit`, но которые держатся при каждой правке.

**Документация — часть изменения.** Разошедшийся с кодом документ хуже отсутствующего: правка
поведения закрывается вместе с документом, а где документ цитирует поставляемый файл, совпадение
держит тест.

**Сначала тест, потом увиденное падение по правильной причине, потом минимальная реализация.** Тест,
прошедший сразу, не доказывает ничего, пока реализацию не обезвредили диверсией и не увидели
красный. Правила диверсии:

- диверсия, ломающая сборку, — не диверсия: красный компилятор доказывает, что код не собрался, а
  не что тест умеет падать; подмена делается так, чтобы сборка осталась целой (без осиротевших
  переменных и импортов). То же у shell: синтаксическая ошибка в скрипте красит всё подряд;
- откат — из снимка файла, а не обратной заменой: замена на пустую строку обратно не отменяется, и
  неоткаченная диверсия молча портит следующие прогоны;
- «диверсия не применилась» — отдельный исход, не зелёный и не красный: скрипт диверсии сравнивает
  файл со снимком (`perl` интерполирует `$переменные` и внутри `\Q…\E`, и подмена по шаблону с `$`
  молча не срабатывает);
- защиту из нескольких независимых мер ломают по одной и все вместе: диверсия одной меры остаётся
  зелёной, если вторая справляется одна, — это не дыра, но узнать это можно только диверсией обеих;
- харнесс, зелёный и на исправленном, и на старом артефакте, не доказывает ничего — его прогоняют и
  против старого.

**Тест-свидетельство дефекта пишется до исправления**, и его падение на неисправленном коде увидено.
Если исправление уже есть, хотя бы прототипом, свидетельство проверяется и против него: тест, написанный
под текущий код, легко виснет на исправленном (исправление сериализует публикации, а издатель теста
стоит на задвижке хранилища и держит всех — поэтому издатели в таких тестах идут своими горутинами).

**Флак — дефект, а не невезение.** Плавающий тест разбирают до причины: сначала детерминированный
тест, ставящий горутину в нужное место, потом исправление. Тест, судящий по реальному времени, —
будущий флак: порог в миллисекундах под нагрузкой однажды не уложится, а на часах пузыря
`testing/synctest` тот же тест детерминирован и при диверсии показывает точное виртуальное время.
Тайминг, который в пузырь не увести, проверяется отношением, а не абсолютом: паузы переподключения —
сравнением между собой, пауза остановки — моментами событий против самого `shutdown_delay`.

**Эквивалентный мутант — неверно поставленный вопрос, а не дыра.** Мутант, не меняющий наблюдаемого
поведения (лишний признак, мёртвая ветка, тождественная подмена), тестом не убить: он
перенацеливается на соседнее решение, а причина пишется в наборе рядом с ним.

**Утверждение проверяется по источнику.** Утверждение об оригинале сверяется с его исходниками, а
не принимается на веру; собственное утверждение о механике оригинала тоже требует цитаты. Семантику
Node (`URLSearchParams`, `parseInt`, что разборщик HTTP принимает в методе и request-target) сверяют
на локальном Node 22 и записывают векторами в тесты; push-сервер оригинала при этом не поднимается
(§6).

**Ассершны и отказы:**

- утверждение по подстроке не должно совпадать с соседним текстом: отказ с подсказкой `-tenants`
  проходил `Contains("-tenant")` и при снятом требовании флага;
- отказ проверяется и кодом выхода, и текстом: «упало где-то дальше» — не то же, что «отказано с
  объяснением»;
- с исполняемой части скрипта и с печатаемого им текста спрос разный: проверки «этого нет в
  `postinst`» смотрят на код без комментариев и тел heredoc — инструкция администратору законно
  называет `systemctl enable`;
- сгенерированный protobuf не проверяют сгенерированной же схемой: байты провода разбираются вручную
  (`protowire`), иначе тест подтверждает генератор, а не контракт;
- проверка на живом стенде ставится на маршрут, который эту проверку делает: подпись канала на
  доверенном `/pub/` не проверяется вовсе, и «успех» там ничего не доказывает.

**Тестовые дублёры и окружение теста:**

- тестовые конфигурации задают `observability.address = "127.0.0.1:0"`: умолчание `127.0.0.1:9090`
  стравливает два процесса одного прогона. «Команда не занимает адрес» доказывается удержанием
  адреса: тест держит слушатель на адресе из конфигурации, и попытка его занять дала бы отказ;
- блокирующий тестовый дублёр отпускается в `t.Cleanup`, зарегистрированном после
  `t.Cleanup(srv.Close)`, — уборка идёт в обратном порядке, и дублёр отпускается раньше, чем сервер
  станет ждать застрявший на нём обработчик. Уборка за собой (ключи, тестовые базы) идёт на своём
  контексте: контекст теста отменяется раньше `t.Cleanup`;
- замок на `net.Conn.Write` держит писателя ниже проверяемого механизма: срок записи тогда виден по
  обрыву соединения со стороны клиента, а не по завершению сессии;
- закрытие драйвера в тесте («закрытый клиент недоступен») — на отдельном экземпляре, а не на том,
  что уберёт `t.Cleanup`: иначе он закрывается дважды и уборка падает;
- недоступное хранилище SQLite — каталог, поданный вместо файла, а не несуществующий путь: файл и
  каталог рядом драйвер создаёт сам;
- общее присутствие двух процессов без живого сервиса — `presence.driver = "sql"` с путём к
  файлу SQLite;
- апгрейд, отказ рукопожатия и TLS проверяются на живом слушателе: `httptest.NewRecorder` не
  реализует `Hijack` и TLS не терминирует;
- в кластерных тестах перед публикацией ждут якоря подписки соседей в потоке шины, а не время:
  `Core.Consume` подписывается в своей горутине, а запись, ушедшая в поток раньше якоря соседа, ему
  не придёт — подписка начинается с якоря;
- разрыв связи с Redis в тестах драйвера даёт посредник `proxy_test.go`; часть контракта шины,
  которой нужен разрыв, — `bustest.RunBreaks`, необязательная для фабрики, у которой разрыва нет;
- `FLUSHDB` в тестах драйвера не зовут: соседние пакеты идут параллельно на том же сервере, и
  стёрлись бы их ключи; поток стирают `DEL` своего ключа.

**Живые сервисы и стенды:**

- `make audit` тестов за тегом `backends` не гоняет: изменение, задевающее то, что переносят
  драйверы, закрывается только после `make test/backends` на живых сервисах;
- база тестового контейнера помнит версию схемы: таблица, добавленная в уже применённый шаг
  миграции, на ней не появится, и тесты, работающие прямо в базе из `TEST_*_DSN` (`internal/app`,
  `cmd/bsetup-pushd`), падают на её отсутствии — базу контейнера пересоздают, а не чинят тест;
- вставка через `docker exec … mysql -e "INSERT …"` — с `--default-character-set=utf8mb4`: без него
  клиент кладёт в таблицу mojibake, и ключ подписи из неё не сходится — это артефакт стенда, а не
  дефект драйвера;
- забытый локальный сервер на `127.0.0.1:9090` красит тесты `internal/app` («Run не сообщил о
  запуске»): они поднимают служебный слушатель на адресе пресета. После ручных прогонов — `pgrep`, а
  не память;
- Docker Desktop: каталог, удалённый и созданный заново по тому же пути, следующий контейнер видит
  пустым — монтируемые каталоги уникальны на прогон (`mktemp -d`); `/var/folders` macOS в
  виртуальную машину Docker не проброшен, и смонтированное оттуда приезжает пустым — каталоги для
  монтирования готовятся внутри репозитория.

**Замеры:**

- память меряют на живом процессе по его метрикам (`test/bench/conns`: `process_resident_memory_bytes`,
  `pprof` после GC), а не по куче теста: `make test/load` держит клиентов и сервер в одном процессе и
  докачки не видит вовсе;
- удержание доказывается слабой ссылкой: `weak.Make` на отданное и `runtime.GC()` в
  `require.Eventually` — достижимое после отправки держит кто-то лишний; в отличие от сравнения
  памяти процесса, это детерминированно;
- окно недоступности считается по самому медленному звену, а не по `/readyz`: после перезапуска
  сервиса воркер nginx ещё `fail_timeout` не ходит в upstream, отказавший при остановке, — проба
  через nginx уже проходит, а публикация отвечает `502`.

**Воспроизводимость и инструменты:**

- воспроизводимость проверяется холодной сборкой и сменой машины генератора, а не только вторым
  прогоном: тёплый кеш хранит слой с mtime той сборки, что его положила, а другой `GOMODCACHE` меняет
  хеши инструмента, собранного `go install` (§10). Харнесс сначала убеждается, что сборки
  действительно разные, — иначе совпадение ничего не доказывает;
- временный `GOMODCACHE` харнессов — вне дерева: кеш модулей под деревом проекта и его удаление будят
  синхронизацию модулей GoLand, и та переписывает `go.sum`;
- в bash переменная вплотную к не-ASCII пишется `${…}`: `"$revision»"` bash читает как имя с первым
  байтом «», и под `set -u` скрипт падает «unbound variable»;
- `gopls` в репозитории не закреплён, а v0.20.0 не разбирает `new(выражение)` и отказывает в
  `gopls rename` по всему пакету `push` из-за двух таких вызовов в `internal/push/delivery_test.go`:
  на время переименования их заменяют литералом замыкания и возвращают;
- зависимость входит в `go.mod` в изменении, которое её впервые импортирует, а не заранее, — вместе
  с записью в `dependencies.md` (§7 там).

## 6. Откуда берутся тестовые векторы

Живой стенд с Node-эталоном (`bx-push-server` в `docker-compose`) в `bsetup-push` не поднимается и не
запускается — ни как часть тестов, ни вручную. Источник конкретных чисел — не выполнение стенда, а уже
написанные и один раз прогнанные против него скрипты стенда оригинала `smoke.py` и `binary_mode.py`.
Значения, которые эти скрипты
проверяют присваиванием (`check(name, ok, detail)`), переносятся руками в табличные Go-тесты и,
там, где значение — бинарный блок, в golden-файлы под `testdata/` рядом с тестом.

Примеры прямого переноса:

| Что проверяет скрипт | Куда ложится в `bsetup-push` |
|---|---|
| Рецепт канала теста: `privateId = md5(seed)`, `publicId = md5(hex(privateId))`, подпись — `HMAC-SHA1` от `"priv:pub"` на сырых байтах ключа (не hex-декодированных) | табличный тест `internal/channel`: фиксированные `seed`/`priv`/`pub`/`sig` как строки-константы, проверка `Verifier` даёт тот же `sig` |
| Тело ошибки ровно `4010: Wrong Channel Id.` на разбор мусорного `CHANNEL_ID` | `internal/protocol`: таблица код → текст, тест на точный байт-в-байт текст, не только код |
| Таймаут long-polling без курсора: `304`, окно `38–43` с вокруг заявленных 40 | `internal/transport`: тест таймаута с тем же допуском, а не точным совпадением до миллисекунды |
| Кадр бинарного режима: `ResponseBatch.responses` (тег 1) → `Response.outgoingMessages` (тег 1) → `OutgoingMessagesResponse.messages` (тег 1) → `OutgoingMessage{id=1 bytes(13), body=2 string, expiry=3 varint, created=4 fixed32, sender=5 message}`, `Sender.type = BACKEND(2)` | `internal/protocol/pb`: golden-файл сырых байт в `testdata/`, тест декодирует и сверяет номера полей и `wire type`, отдельно — что `created` остался `fixed32` (FR-24) |
| `id` в бинарном кадре — 26 hex-символов, все десятичные цифры, 13 байт | `internal/protocol`: тест кодека `MessageID` на то же ограничение алфавита |

Скрипты сами не переносятся в `bsetup-push` и не запускаются в CI — они написаны под `urllib` и ручной
разбор wire-формата ровно потому, что в момент их написания не было доступного Go-эталона; их вывод
уже зафиксирован (в самих скриптах — как проверяемые буквальные значения) и является источником
истины для golden-данных наравне с `compatibility.md`. Если `compatibility.md` и текст скрипта
расходятся — приоритет у `compatibility.md`, а расхождение — повод завести ADR или поправить
скрипт-источник стенда, а не тихо выбрать одно из двух в тесте.

## 7. Кодогенерация protobuf

`.proto`-файлы лежат в `api/proto/` и повторяют схему оригинала дословно, включая `fixed32` у
`created` и отсутствие length-префикса у сообщения на проводе (FR-24). Генерация — `make proto`
(`buf generate` через `go run`, §1), выходной Go-код ложится в `internal/protocol/pb/` — это то же
самое место, что `.golangci.yml` явно исключает из проверки `revive`/`gocritic`/`staticcheck`/`unused`.

Сгенерированный код **коммитится в репозиторий**. Так `make build` и `make test` не требуют ни сети,
ни `buf`, ни `protoc` — они работают с уже лежащим в дереве `.go`-файлом; `buf` нужен только тому, кто
меняет `.proto` и явно перегенерирует. Расхождение `.proto` и закоммиченного `pb/` — повод для
`make proto` перед коммитом, а не для ручной правки сгенерированного файла: сгенерированный код не
редактируется руками именно потому, что следующий `make proto` перезапишет правку без предупреждения.

## 8. Как добавить новый драйвер бэкенда

1. Новый пакет в `internal/backend/<name>/`, реализующий один или несколько из `push.Store`,
   `push.Bus`, `push.Presence` — структурно: объявлять соответствие не нужно, достаточно совпадения
   сигнатур. `internal/push` драйвер импортирует только ради типов данных из них (`Draft`,
   `Envelope`, `ProcessStats`) и sentinel-ошибок (`ErrUncertain`).
2. Запись в таблице фабрик `internal/app` — по одной строке на порт, который драйвер закрывает, с
   ключом, совпадающим с именем драйвера в конфиге (`store.driver`, `bus.driver`, `presence.driver`).
3. Запись в таблице допустимых значений `internal/config` — тот же ключ, иначе валидатор конфига
   отклонит имя драйвера ещё до того, как дело дойдёт до `internal/app`.
4. Ключи таблицы фабрик и таблицы допустимых значений обязаны совпадать (NFR-09) — инвариант
   проверяется тестом `TestBackendTablesConsistent` в `internal/app`, сравнивающим отсортированные
   списки ключей обеих таблиц по каждому из трёх портов; тест красный, если добавлена запись в одну
   таблицу и забыта в другой.
5. Новый драйвер обязан пройти контрактный набор своего порта (`storetest`/`bustest`/`presencetest`,
   §5) — это единственный способ доказать, что он взаимозаменяем с уже существующими без ручной
   сверки поведения. Метод `Ping` в контрактный набор не входит, но входит в интерфейсы портов на
   стороне `internal/app`: без него драйвер просто не соберётся, а `/readyz` не считал бы его
   исправным молча ([ADR-0027](adr/0027-readiness-follows-store.md)).
6. Если драйвер тянет внешний сервис — тесты идут под `//go:build backends` и `t.Skip` по DSN (§5),
   чтобы обычный `make test` не начал требовать сеть.
7. Новая рантайм-зависимость — запись в `dependencies.md` (NFR-04); если драйвер меняет наблюдаемое
   клиентом поведение (а не только внутреннее устройство) — новый ADR (NFR-05), в остальных случаях
   ADR не нужен: смена драйвера хранилища по определению не задевает внешний контракт (§2.2
   architecture.md).
8. Если драйвер должен встать умолчанием одного из пресетов режима (`standalone`/`single`/`cluster`) —
   правка таблицы пресетов в `internal/config`; без этого драйвер всё равно выбираем точечно, пресет
   лишь подставляет значение по умолчанию (architecture.md §3.1).

Заложенные, но не реализуемые сейчас точки того же рода — `Bus` поверх брокера очередей (интерфейс
уже позволяет, брокеры на первом этапе сознательно не берём) и `KeyResolver` над внешним источником
ключей (architecture.md §11) — добавляются тем же путём, когда до них дойдёт очередь.

## 9. Источники стиля

При проектировании и написании кода и тестов — ориентир, а не список для цитирования в комментариях:

- [Go Language Specification](https://go.dev/ref/spec)
- [Effective Go](https://go.dev/doc/effective_go)
- [Standard Go Project Layout (RU)](https://raw.githubusercontent.com/golang-standards/project-layout/refs/heads/master/README_ru.md) ·
  [(EN)](https://raw.githubusercontent.com/golang-standards/project-layout/refs/heads/master/README.md) —
  источник принципа «`internal/` плоский по слоям, вложенность — только для семейств реализаций одного интерфейса» (§3)
- Alex Edwards, **«Let's Go»** и **«Let's Go Further»** — источник дисциплины тонкого транспортного
  слоя (NFR-12) и структуры конфигурации/DI
- Yegor Bugayenko, [**«Angry Tests»**](https://raw.githubusercontent.com/yegor256/at/refs/heads/master/README.md) —
  манифест принципов, на котором построен §5

## 10. Артефакты поставки

Всё, что уезжает на целевую машину, лежит в `build/package/` (§3): юнит systemd, основные файлы
пакета и образа (`config/`), conffile `logrotate/`, `Dockerfile` и каталог `deb/` с исходниками
пакета, а в корне — `THIRD_PARTY_LICENSES`; образцы `conf.d` и `tenants.d` — в `configs/`.
Предметных Go-пакетов поставка не заводит — зато заводит тесты.

**Дерево пакета собирается без dpkg.** `build/package/deb/build.sh` разделён на подкоманды:
`stage` раскладывает дерево обычными файловыми операциями (`stage.sh`), `deb` запечатывает его
`dpkg-deb` закреплённого образа Debian, `debversion` печатает версию пакета
([ADR-0030](adr/0030-deb-from-staged-tree.md), [ADR-0047](adr/0047-release-from-tag.md)). Тесты
зовут только `stage`, поэтому состав пакета, права, `DEBIAN/control`, список `conffiles`, суммы
`md5sums` и тексты maintainer-скриптов проверяются обычным `go test` на любой машине — без dpkg,
Docker и сети. Тесты живут в том же каталоге пакетом `packaging`, в котором нет ни одного
не-тестового файла: проверять здесь нечего, кроме файлов поставки.

**Что именно пришпилено тестами** (`build/package/*_test.go`):

| Тест | Что удерживает |
|---|---|
| `systemd_test.go`, `systemd_sandbox_test.go` | пути и подкоманды в `ExecStart`/`ExecStartPre`/`ExecReload`, `RuntimeDirectory` `0700` для передачи окружения, непривилегированный пользователь, `ProtectSystem=strict` с `ReadWritePaths`, `LimitNOFILE` выше планки NFR-23, `StartLimit*`, которые успевают сработать, `TimeoutStopSec` против бюджета остановки, `GOMEMLIMIT` только парой с `MemoryMax`, песочница ключ за ключом; ключ юнита без смыслового теста — красный |
| `deb_test.go`, `deb_repro_test.go` | состав дерева целиком (лишний файл — красный тест), режимы, версия dpkg из версии продукта, архитектура в `control` и ELF бинаря, единственная зависимость `passwd`, `conffiles` = содержимое `/etc`, `md5sums`, copyright в DEP-5; mtime и дата changelog — `SOURCE_DATE_EPOCH`, независимость от umask, `Installed-Size` по размерам файлов |
| `conffile_test.go`, `layout_test.go` | ключи conffile — закрытый список с причиной у каждого; conffile с порталом `tenants.d` — режим standalone с парой на loopback, `include` и `[tenants] include` (через `config.LoadFS` на раскладке `/etc/bsetup-pushd`); два conffile'а заморожены суммами |
| `deb_scripts_test.go`, `deb_postinst_test.go`, `deb_removal_test.go` | ветки `case` maintainer-скриптов: группа отдельно от пользователя, права и владелец `/var/lib` и `/var/log`, `postinst` не правит conffile и берёт ключ из `/dev/urandom`, `systemctl` и `deb-systemd-invoke` — только при живом systemd, автозапуск — `deb-systemd-helper` (маска при удалении, снятие при вычистке), `postrm` чистит данные, `conf.d` и `tenants.d` только на `purge` |
| `deb_postinst_run_test.go`, `deb_postinst_tenant_test.go`, `deb_postinst_systemd_test.go`, `deb_postinst_upgrade_test.go`, `deb_postinst_retry_test.go` | `postinst configure` и `postrm` исполняются на подменном корне с подменными `chown`, `chmod`, `useradd`, `install`, `od`, `systemctl`, `systemd-run`, `deb-systemd-helper`, `deb-systemd-invoke` и `policy-rc.d`: основной файл отдан группе сервиса, `conf.d` и `tenants.d` — `2750`, портал `default` с 64 знаками hex — только при первой установке и без чужих файлов, включение и старт по правилам `dh_installsystemd`, отказ старта — отказ установки; апгрейд работающего сервиса проверяет конфигурацию командой `ExecStartPre` под пользователем и окружением юнита до `try-restart` (stdin закрыт, stdout — в никуда, `--collect`), отказ проверки и перезапуска — отказ настройки, повтор после отказа — `reset-failed` и `start`, отключённый юнит и запрет `policy-rc.d` (только 101) названы, метки снимает любая удачная настройка и не по ссылкам; вычистка снимает каталоги и состояние юнита |
| `samples_test.go` | образец `conf.d/bitrix-env.toml` поверх conffile — восемь слушателей с парой пакета, копия с `WS_HOST` — только предупреждения о частоте публикации вне loopback (NFR-35); образец портала без ключа и без способа защиты публикации отвергается |
| `lintian_test.go` | подавления lintian — закрытый список тегов, у каждого причина и указатель на файл |
| `licenses_test.go` | каждый модуль `go list -deps` сборки `linux/amd64` и `linux/arm64` — в `THIRD_PARTY_LICENSES` с той же версией и ничего лишнего, тексты у каждой записи, ссылка на исходники MPL-2.0, лицензия стандартной библиотеки Go |
| `docker_test.go`, `docker_runtime_test.go` | `$BUILDPLATFORM` и кросс-компиляция, базы по digest (тег golang = toolchain), флаги как у `build/linux`, метки OCI, `STOPSIGNAL`, нет `VOLUME` и `RUN` в финальном слое, лицензии, те же пути, что в пакете, раскладка `conf.d` и `tenants.d`, слушатели образа; без ключа портала образ отказывает, с переменной или файлом ключа — стартует, при `tenants.source = "sql"` — и без ключа |
| `release_test.go`, `release_flow_test.go` | `make release` отказывает без тега, с двумя тегами, на кривом теге, на грязном дереве и в `git worktree` — до сборки; версия выпуска — тег без «v»; самопроверка набора (пакеты, образ, SBOM) на подменных `make`, `go` и `docker` останавливает выпуск без `SHA256SUMS` |
| `docs_test.go`, `docs_nginx_test.go` | `deployment.md` цитирует юнит, `logrotate`, `Dockerfile`, conffile и портал образа дословно, таблица §4 не обещает того, чего в пакете нет, upstream'ы §5 — слушатели conffile |
| `workflows_test.go` | workflow CI: `persist-credentials: false` у каждого checkout, образы сервисов по digest и в `dependencies.md`, ночной скан пакетов базы образа без порога по степени, в выпуске — то же по архиву, порядок выкладки «черновик → образ версии → публикация → latest» |
| `cmd/bsetup-pushd/packaging_test.go` | командная строка `ExecStartPre` — настоящая подкоманда CLI на раскладке пакета, а образ без ключа портала и пакет без файлов порталов отвергаются (ADR-0006, ADR-0073) |

**Чего тесты не заменяют.** Установку пакета, `systemctl`, перечитывание, апгрейд и `purge`
проверяет живой systemd на Debian 12 и 13, образ — запуск, конфиги nginx и compose — сами nginx и
Docker Compose. Это цели в контейнерах; каждая проверка в них печатает `OK` или `FAIL`, прогон
кончается числом `FAIL`, любой `FAIL` — ненулевой код выхода. Уязвимости образа — trivy
(`make scan/image`, `make scan/oci`). Цели — job'ы CI (§11) и повторяются `scripts/ci-local.sh`.

| Цель | Что проверяет |
|---|---|
| `make test/deb` | `test/acceptance/deb-lifecycle.sh` под systemd с `--network none` — половина проверки, NFR-28 требует установки без сети; в образе стенда нет `procps`: `kill` и `ps` ни скриптам пакета, ни юниту не нужны. **Установка:** сервис включён и запущен, `tenants.d/default.toml` — `0640 root:bsetup-pushd` с ключом в 64 знака hex, `conf.d` и `tenants.d` — `2750`, `/etc/default/bsetup-pushd` нет, `/readyz` отвечает, ключ портала подписывает подписку; портал без ключа упирается в `StartLimitBurst`; песочница — `systemd-analyze security` и пробы. **Перечитывание** (`systemctl reload`, `MainPID` прежний): второй портал без `publish_auth` — `reload` и проверка конфигурации повторной установкой (`dpkg -i`, пакет `iF`) отказывают, называя портал, работает прежний процесс с прежним набором (FR-62); `basic` у обоих — портал добавлен без перезапуска, `dpkg --configure -a` перезапускает на проверенном наборе. **Порталы `basic`** (FR-59, FR-60): публикация — с логином и паролем своего портала, порталы разрешаются по `Host` и `clientId`; логин B с `clientId` A — `4036`, без учётных данных, без пароля и с чужим паролем — `4026`; отдельно у GET `/bitrix/pub/` проверены чужой пароль — `4026` и принятие верного пароля; логин B с `Host` A — публикация у B, у A её нет. **Порт `443`** (NFR-36, FR-63): `ip_unprivileged_port_start` контейнера (Docker ставит `0`) возвращён к умолчанию ядра — `1024`; без дроп-ина перезапуск отказывает, журнал называет дроп-ин `CAP_NET_BIND_SERVICE`; с дроп-ином из `deployment.md` §2.3 — старт, у процесса ровно это право; пара в `/etc/bsetup-pushd/tls/` (`0750` и `0640 root:bsetup-pushd`, временные имена и `mv`) — после `systemctl reload` новое рукопожатие с SNI и без получает новый серийный номер при прежнем `MainPID`, а long-polling по TLS с префиксом `/default/`, удержанный до замены, получает публикацию; хук certbot из §2.3 с `RENEWED_LINEAGE` — ещё одна пара без перезапуска; дроп-ин, фрагмент и `tls/` затем снимаются. Битый файл — `reload` отказывает, прежний набор обслуживает; `BSPUSH_TENANT_DEFAULT_KEY` в созданном `/etc/default/bsetup-pushd` — подписывает новый ключ, прежний получает `4010`. **Апгрейды без tty** — на пакетах, пересобранных из нового с другой версией: нетронутый conffile, изменённый пакетом, заменяется молча; conffile, правленный администратором и изменённый пакетом, — вопрос dpkg без флагов, `--force-confold` правку сохраняет; конфигурацию отвергает новый бинарь (переменная в `/etc/default`) — dpkg отказывает, пакет `iF`, работает прежний процесс, `dpkg --configure -a` после правки перезапускает; перезапуск отказывает (`Environment=` дроп-ина, которого проверка не видит) — отказ dpkg и метка перезапуска, `--configure -a` сразу после правки поднимает сервис; `policy-rc.d` с кодом 101 — апгрейд проходит без перезапуска, вывод велит `systemctl restart`; отключённый администратором юнит остаётся отключённым. **Удаление** маскирует юнит, повторная установка запускает сервис; **purge** снимает `/etc/bsetup-pushd` и состояние юнита, а `/etc/default/bsetup-pushd` и файлы администратора в `/etc/bsetup-pushd/tls/` оставляет; установка поверх оставшейся группы |
| `make lint/deb` | lintian `--pedantic` по четырём пакетам `VERSION`: замечание сверх подавленных — отказ |
| `make test/image` | `test/acceptance/image.sh`: версия, метки, пользователь `65532`, `STOPSIGNAL`, лицензии, пустой `conf.d` и портал `default` без ключа; без ключа контейнер не стартует, и отказ называет `tenants.d/default.toml` и обе переменные ключа; смонтированный конфиг образ не трогает; `BSPUSH_TENANT_DEFAULT_KEY_FILE` из смонтированного каталога секрета — старт и подпись, `docker kill -s HUP` перечитывает файл ключа без перезапуска — новый ключ подписывает, прежний получает `4010`; `BSPUSH_TENANTS_SOURCE=sql` с таблицей SQLite — старт без ключа файла и подпись ключом строки; оба арендатора смонтированного `cluster.toml` объявляют `publish_auth`; слушатель TLS 8443 с парой каталогом — `docker kill -s HUP` меняет серийный номер, который рукопожатие видит с хоста, без перезапуска; `basic` с `BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE` — публикация с паролем доходит до подписки по TLS, без пароля и с чужим — `4026`; облачный процесс (`BSPUSH_SERVER_CLOUD_MODE=true`, `client_id` — хеш лицензии) — подписанная публикация `/default/pub/` — `200` и доставка подписке `/default/subws/` с `clientId`, неподписанная и с чужой подписью — `4026`; с `BSPUSH_TENANT_DEFAULT_KEY` — пробы, публикация снаружи, подпись, мягкая остановка |
| `make test/acceptance` | стенд bitrix-env (`test/acceptance/stand/`, раздел Б `test/acceptance/CHECKLIST.md`): пакет по `deployment.md` §7, nginx роли, векторы оригинала, обходы, формы хита PHP; клиенты pull.js под трафиком — `systemctl reload` без единого обрыва подписки и с доставкой в окне перечитывания, мягкая остановка и апгрейд пакета без потерь (§11) |
| `make test/nginx` | nginx `deployment.md` §5 и конфиг роли bitrix-env перед раскладкой пакета — у bitrix-env с фрагментом `conf.d/bitrix-env.toml`: `nginx -t`, граница доверия, обходы, клиенты; портал `basic` — публикация на 8895 с логином и паролем — `200`, без них и с чужим паролем — `4026`, с неизвестным логином — `4036`, тело сверх `max_payload` — `413` и без пароля; nginx без `Host` дописывает префикс `/default/` в `proxy_pass` — подписка и апгрейд доходят до арендатора префикса (ADR-0078) |
| `make test/compose` | оба файла compose `deployment.md` §3: `config`, отказ без ключа, `up`, пробы, публикация и доставка докачкой и живьём |
| `make test/quickstart` | быстрый старт README так, как написан, — на хосте, без Docker |

**Выпуск** — `make release` (`scripts/release.sh`) на теге `vX.Y.Z[-пре]` и чистом дереве:

```bash
git tag -a v1.0.0-rc.1 -m v1.0.0-rc.1
make release                          # dist/release/1.0.0-rc.1/: бинари, 4 .deb, SBOM,
                                      # THIRD_PARTY_LICENSES, архив OCI, SHA256SUMS
git tag -a v1.0.0 -m v1.0.0           # приёмка без правок — тот же коммит
RELEASE_TAG=v1.0.0 make release       # тегов версии на HEAD два — тег называется явно
```

Тег — semver без метаданных сборки, пререлиз — с буквы (`-rc.1`, `-beta.2`): пререлиз с цифры
(`v1.0.0-1`) дал бы версию dpkg старше выпуска, и скрипт его отвергает. Без тега на HEAD, с двумя
тегами версии без `RELEASE_TAG`, с `RELEASE_TAG` не на HEAD и на грязном дереве — отказ до сборки.
Скрипт собирает `build/linux`, `package/deb`, `sbom` и `package/oci` с `VERSION` тега,
`SOURCE_DATE_EPOCH` коммита и образом без кеша сборки (слой из кеша несёт mtime той сборки, что
его положила), складывает набор в `dist/release/<версия>/` с именами без «`~`» и проверяет его:
`version` бинаря этой архитектуры, версию dpkg и бинарь каждого пакета, ровно платформы
`linux/amd64` и `linux/arm64` образа, у каждой — метку версии, ревизию коммита тега и бинарь
выпуска (`scripts/oci inspect`). Любой отказ проверки — выпуск без `SHA256SUMS` и код выхода не
ноль; упавшая команда называет свою строку. Двойная сборка одного тега даёт одинаковый
`SHA256SUMS` ([ADR-0047](adr/0047-release-from-tag.md)). `THIRD_PARTY_LICENSES` в выпуск идёт из
репозитория: его полноту держит `make audit`, а пересобирает `make licenses`. Самопроверку держат
тесты `build/package/release_flow_test.go` на подменных `make`, `go` и `docker`.

**SBOM и лицензии.** SBOM выпуска (`make sbom`) воспроизводим вне машины сборки: `cyclonedx-gomod`
пишет в `metadata.tools` хеши собственного бинаря, а тот собирается `go install` под ОС сборщика с
путями его кеша модулей, поэтому цель после генерации убирает их (`scripts/sbom normalize`), не
трогая больше ни байта; самопроверка выпуска сверяет версию основного компонента SBOM с тегом и его
платформу (`scripts/sbom inspect`). Держит это `make test/sbom` — два прогона с разными
`GOMODCACHE` ([ADR-0047](adr/0047-release-from-tag.md), поправка). Лицензий в SBOM нет: генератор
определяет их эвристически и у трёх модулей ошибался, а основному компоненту приписывал Apache-2.0
вместо MIT. **Авторитетный перечень лицензий выпуска — `THIRD_PARTY_LICENSES`**: его собирает `make
licenses`, полноту против `go list -deps` обеих платформ держит
`build/package.TestThirdPartyLicensesCoverEveryModuleOfTheBuild`, и он лежит в выпуске, пакете и
образе.

Выпуск собирается в обычном клоне, а не в связанном рабочем дереве `git worktree`: SBOM пишет
`cyclonedx-gomod`, который читает репозиторий сам (go-git) и в рабочем дереве с `.git`-файлом вместо
каталога отказывает «failed to determine version of main module: git: object not found» — уже после
бинарей и пакетов. Поэтому `scripts/release.sh` сравнивает `git rev-parse --git-dir` с
`--git-common-dir` и в связанном рабочем дереве отказывает до сборки
(`build/package.TestReleaseRefusesLinkedWorktree`). Архив OCI выпуска `make scan/oci` сканирует из
каталога, расшаренного с Docker: trivy монтирует кеш и макет, а временный каталог macOS в
виртуальную машину Docker не проброшен.

**Выкладка** — `git push` на GitHub: пушится ветка, а затем один тег — явным именем; тег запускает
`release.yml`:

```bash
git push origin main
git push origin v1.0.0
```

Не `git push --tags` и не `--follow-tags`: GitHub не создаёт событий push, если одним push пришло
больше трёх тегов, и `release.yml` не запустился бы вовсе, а при трёх и меньше каждый пришедший тег
запустил бы свой выпуск. Теги кандидатов `vX.Y.Z-rc.*` остаются локальными и не пушатся: каждый
запустил бы `release.yml` — pre-release на GitHub и образ в ghcr.io — со своей редакцией workflow, а
кандидат — внутренняя приёмка, его набор собирается локально (`test/acceptance/CHECKLIST.md`, раздел
Д).

Предварительные условия в организации GitHub `bsetup` — их не проверить локально, и первый выпуск
упадёт на них, а не на коде:

- **права `GITHUB_TOKEN`.** Job `release` просит `contents: write` и `packages: write`; если
  организация ограничила права workflow (Settings → Actions → General → Workflow permissions) ниже
  запрошенных, `gh release create` и `skopeo copy` отказывают `403`;
- **создание пакетов из Actions.** Первую выкладку `ghcr.io/bsetup/push` делает `GITHUB_TOKEN`
  workflow, и пакет создаётся, только если политика организации (Settings → Packages, «Package
  creation») разрешает участникам создавать пакеты нужной видимости;
- **видимость пакета.** Новый пакет организации создаётся с видимостью по умолчанию — обычно
  приватным, — и `docker pull ghcr.io/bsetup/push:<версия>` без входа отвечает `unauthorized`, пока
  видимость не переключена на `public` в настройках пакета. Связь пакета с репозиторием даёт метка
  `org.opencontainers.image.source` образа; права репозитория на пакет — в «Manage Actions access»
  пакета, если организация их не наследует.

Порядок шагов `release.yml` построен так, чтобы упавший job не оставлял опубликованного неполного
выпуска (§11); перезапуск job'а идемпотентен.

## 11. CI и его повтор на этой машине

`.github/workflows/ci.yml` — девять job'ов на `ubuntu-24.04` с Go 1.27.4 (тот же патч, что в
`go.mod` и Makefile): **audit** — `make audit`, `make build/harness`, `make test/quickstart`,
`make test/sbom`, `make lint/workflows`; **nginx** — `make test/nginx`; **compose** —
`make test/compose`; **redis-ha** — `make test/redis-ha`; **sql-ha** — `make test/sql-ha`;
**deb** — `make lint/deb` и `make test/deb`; **image** — `make package/docker`, `make test/image`,
`make scan/image`, `make package/oci`, `make scan/oci` (builder `docker-container` заводит
`docker/setup-buildx-action`: экспорт OCI нескольких платформ драйверу `docker` без хранилища
containerd недоступен); **acceptance** — `make test/acceptance`, стенд bitrix-env; **backends** —
`make test/backends` с service-контейнерами `redis:7`, второго `redis:7` с политикой `allkeys-lru`
(её выставляет проверка готовности: команду запуска service-контейнеру не задать), `mysql:8.4`,
`postgres:16` и адресами `TEST_*_DSN`, затем `make test/redis-cluster` — одноузловой Redis Cluster
контейнером самой цели. Образы сервисов закреплены по digest — те же ссылки названы в
`dependencies.md` §5.1 (`build/package.TestServiceImagesArePinnedByDigest`).
`.github/workflows/nightly.yml` — по расписанию то, что зависит от баз, пополняемых без нашего
участия: `make vuln`; job `image` — `make package/docker` и `make scan/base`, trivy по пакетам базы
образа **без порога по степени** (исправленное любой степени — красный прогон: у DSA-6572-1,
отозванных корней `ca-certificates`, степень UNKNOWN, и гейт `scan/image` с порогом HIGH/CRITICAL её
не видел); и job `fuzz` — `make fuzz FUZZTIME=60s`. В гейт каждого коммита (`image` в `ci.yml`) скан
базы без порога не входит сознательно: база обновляется сама по себе, и вчерашний DSA красил бы
любую правку, к образу не относящуюся, — ночной прогон говорит о нём в течение суток, а выпуск без
него не выходит. `.github/workflows/release.yml` — по тегу `v*` с `RELEASE_TAG` — именем этого тега:
`make audit`, `make release`, `make lint/release` (lintian по самим `.deb` выпуска), `make scan/oci`
и `make scan/oci/base` по архиву выпуска, затем выкладка. Порядок выкладки: GitHub Release —
черновиком с набором `dist/release/<версия>/`; образ в `ghcr.io/<репозиторий>` под тегом версии —
тем же архивом OCI (`skopeo copy --all`, вход — `skopeo login --password-stdin`, токен не попадает в
командную строку); публикация черновика; тег `latest` образа — последним и только не для пререлиза
(`build/package.TestReleasePublishesTheImageAfterTheDraft`). Упавший до публикации job оставляет
черновик, невидимый пользователям, и красный job — не выпуск и не образ версии без выпуска; упавший
после образа — образ версии при черновике, который допубликует перезапуск. Перезапуск идемпотентен:
черновик или выпуск этого тега уже есть — файлы заменяются (`--clobber`; `gh release view` находит и
черновик), образ той же версии перезаписывается теми же байтами — BuildKit builder'а закреплён по
digest (`moby/buildkit:v0.33.1`), а порядок и сжатие слоёв пишет он
([ADR-0047](adr/0047-release-from-tag.md)), — публикация опубликованного — без изменений.
`actions/checkout` во всех трёх workflow — с `persist-credentials: false`: токен не лежит в
`.git/config` на время сборки, git с правами после checkout не нужен ни одному job'у
(`build/package.TestCheckoutKeepsNoCredentials`); `setup-go` выпуска — без кеша. Действия закреплены
по SHA коммита с версией в комментарии. Путь выкладки проверяется локально без реестра:
`skopeo copy --all oci-archive:<архив>:<версия> dir:<каталог>` в контейнере без сети.

Workflow-файлы проверяются и на этой машине, без GitHub: `make lint/workflows` (`actionlint`) и
`scripts/ci-local.sh`, повторяющий job'ы:

```bash
scripts/ci-local.sh                    # все job'ы ci.yml: audit, nginx, compose, redis-ha, sql-ha, backends, deb, image, acceptance
scripts/ci-local.sh backends           # одна job
scripts/ci-local.sh nightly:vuln       # job из nightly.yml (и nightly:image, nightly:fuzz)
BSPUSH_CI_PREFIX=bspush-mine scripts/ci-local.sh backends
```

Скрипт не держит второй копии описания job'ов: шаги (`run:`), образы сервисов, их окружение,
порты, проверки готовности (`--health-cmd`) и `TEST_*_DSN` он читает из самого workflow-файла.
Сервисы поднимаются временными контейнерами `${BSPUSH_CI_PREFIX:-bspush-ci}-<сервис>` на
`127.0.0.1` со случайным портом — адрес в `TEST_*_DSN` подменяется на выданный по порту хоста из
workflow (у двух Redis порт контейнера один и тот же) — и удаляются при любом исходе. Шаги `uses:` (checkout, setup-go) пропускаются: дерево уже здесь, а тулчейн
закрепляет Makefile. Разбор YAML рассчитан ровно на формат наших файлов (отступы 2, 4, 6, 8); job
с иным отступом не найдётся, и скрипт откажет явно; строка с `run:` не в форме «отступ 8, `run:
команда`» (многострочный `run: |`, `- run:` без `name`), переменная окружения не в форме «ключ:
значение», порт сервиса не в форме «хост:контейнер» и job без единого шага `run:` — тоже отказ, а не
молча пропущенный шаг (`build/package.TestCILocalRefusesWhatItCannotParse`).

Job **nginx** сервисов не объявляет: `test/nginx/run.sh` сам поднимает один контейнер
`${BSPUSH_NGINX_PREFIX:-bspush-nginx}-edge` (`nginx:1.26-alpine`, `--network none`) с nginx и
`bsetup-pushd` в раскладке пакета — conffile и портал `default` в `tenants.d` — и удаляет его при
любом исходе. Сценариев два. **docs** — конфиг раздела 5 `deployment.md` перед конфигурацией пакета
как есть: блоки ```` ```nginx ```` извлекаются из документа по первой
строке-комментарию, а не держатся копией, — правка документа меняет и проверяемый конфиг, а
исчезнувший блок — явный отказ; `nginx -t` их принимает, pull.js и PHP через домен портала,
мобильные 8893/8894 и внутренний 8895 доходят до сервера, обходы `..` nginx нормализует сам (путь
в `proxy_pass`), `X-Forwarded-For` несёт адрес клиента (запрос с `127.0.0.2`), тело сверх
`max_payload` отвергает сервер, а не nginx.
**bitrix-env** — конфиг роли `push-server` bitrix-env (`test/nginx/bitrix-env*.conf`, сервер портала
на 80 — с серверными `proxy_set_header` `s1.conf`) перед сервером, перезапущенным с фрагментом
`configs/conf.d/bitrix-env.toml` в `conf.d`: regex-`location` без пути в `proxy_pass` передают
сырой путь, и обходы (`/bitrix/pub/../rest/`, `%2e%2e`, `//`) обязан отвергнуть сам сервер — `400` с
его CORS-заголовком и пустым телом ([ADR-0033](adr/0033-canonical-request-target.md));
`X-Forwarded-For` клиента с подложным адресом: `/bitrix/rest/` на 80 наследует заголовок `s1.conf` —
сервер видит настоящий адрес, а `/bitrix/subws/` и 8893 передают заголовок клиента как есть
(`deployment.md` §7). `BSPUSH_NGINX_BINARY` подставляет готовый бинарь вместо сборки — так тот же
сценарий показывает обход на старом коде. Без Docker правила §5 сверяет
`build/package.TestDeploymentNginxBlocksKeepTheTrustBoundary` в `make audit`.

Job **compose** сервисов не объявляет: `test/compose/run.sh` извлекает файлы compose из раздела 3
`deployment.md` по их первой строке и для каждого поднимает проект
`${BSPUSH_COMPOSE_PROJECT:-bspush-compose}-<сценарий>`: `docker compose config` (и отказ без
`BSPUSH_TENANT_DEFAULT_KEY`), сборка образа из секции `build`, `up --wait`, `/healthz` и `/readyz` на
`127.0.0.1:9090`, публикация на `127.0.0.1:9010` и её доставка подписчику на `8080` — докачкой по
курсору и живьём, ожидающему long-poll (его соединение ждётся по метрике `bsetup_push_connections`,
а не по часам). Проект снимается `down -v` при любом исходе. Образ сценарий собирает под своим тегом
`bsetup-pushd:<проект>` — `image: bsetup-pushd:local` документа в извлечённом файле подменяется, чтобы
не перезаписать образ разработчика, — и удаляет его после себя. Занятый порт 8080, 9010 или 9090 —
отказ до первого контейнера.

Job **redis-ha** сервисов не объявляет: `test/redis-ha/run.sh` собирает тесты пакета
`internal/backend/redis` с тегом `backends` под Linux архитектуры Docker (`go test -c`, без `-race`
— следствие схемы: бинарь тестов идёт в образе `redis`, а детектору гонок нужен cgo; подключение
проверки политики к одному узлу идёт под `-race` в `make test/backends`), поднимает проект compose
`${BSPUSH_REDIS_HA_PROJECT:-bspush-redis-ha}` из `test/redis-ha/compose.yaml` — мастер, реплика и
три Sentinel и шесть узлов кластера на образе `redis:7` с тем же digest, что у job **backends**,
пароль Redis и пароль Sentinel разные, — собирает из узлов кластер (`redis-cli --cluster create`,
три мастера с репликами, `cluster-node-timeout` 3 с: мастер голосует за реплики одного мастера не
чаще раза в два срока узла, а тесты переключают один мастер подряд) и запускает тесты в контейнере
его сети с `TEST_REDIS_SENTINEL_DSN` и `TEST_REDIS_CLUSTER_DSN`: сначала контрактные наборы, затем
тесты переключения `BSPUSH_REDIS_HA_FAILOVERS` раз подряд. Мастера Sentinel и узлы кластера
называют IP сети стенда, с хоста (на macOS — снаружи виртуальной машины Docker Desktop)
недоступные, поэтому тесты идут внутри сети. Проект снимается `down -v` при любом исходе.

Job **sql-ha** сервисов не объявляет: `test/sql-ha/run.sh` собирает штатной целью `make build`
бинарь serve живого процесса и компилирует `test/sql-ha` с тегом `backends` и `-race` в
host-native бинарь (PostgreSQL не объявляет клиенту внутренние адреса, контейнер тестов не нужен),
поднимает проект compose `${BSPUSH_SQL_HA_PROJECT:-bspush-sql-ha-<время>-<pid>}` из
`test/sql-ha/compose.yaml` — primary и standby на образе `postgres:16` с тем же digest, что у job
**backends**, — включает синхронную репликацию после `state=streaming` и экспортирует
`TEST_POSTGRES_HA_PRIMARY_DSN`, `TEST_POSTGRES_HA_STANDBY_DSN` (одиночные адреса опубликованных
портов, `connect_timeout=1`) и `TEST_POSTGRES_HA_PROJECT`. Тест идёт отдельной группой процессов
вместе с запущенным им serve; `INT`/`TERM` раннера переводятся в 130/143, уборка гасит группу,
снимает проект `down -v` и удаляет work-каталог. Зелёным прогон считается только по строке
`--- PASS: TestPostgresHAFailover`: пропуск — отказ. Проект снимается при любом исходе.

Job **backends** после `make test/backends` идёт `make test/redis-cluster`: service-контейнеру
GitHub Actions команду запуска (`--cluster-enabled yes`) задать нельзя, и одноузловой кластер
поднимает и снимает сама цель.

Job **acceptance** сервисов не объявляет: `test/acceptance/stand/run.sh` поднимает проект compose
`${BSPUSH_CI_PREFIX:-bspush-acceptance}-stand` из трёх контейнеров на внутренней сети без выхода
наружу — `push` (debian:12 под systemd, образ `bspush-systemd:debian12` жизненного цикла пакета),
`nginx` (`nginx:1.26-alpine`) и `client` (`bspush-stand-client:debian12`: `python3` и `curl`) — и
снимает его `down -v` при любом исходе. Порядок — раздел «Б» `test/acceptance/CHECKLIST.md`: пакет
`ACCEPT_OLD` ставится без сети, запускается установкой и заводится по `deployment.md` §7 (ключ
стенда — в `tenants.d/default.toml`, копия фрагмента bitrix-env в `conf.d` с `WS_HOST` — адресом
контейнера в сети стенда, — затем `restart`); конфиг nginx — фикстура
`test/nginx/bitrix-env*.conf`, upstream'ы которой переводятся с `127.0.0.1` на hostname
`push.bitrix.test` (как `rtc_upstream` роли), внутри `nginx.conf` по образцу `nginx.conf.bx`;
векторы `smoke.py` и `binary_mode.py` стенда оригинала (`stand/vectors/`, копии) идут с теми же
именами `nginx` и `push-sub`; обходы `..` на домене портала, 8893 и 8894; формы хита PHP и клиенты
pull.js — харнесс `test/acceptance/bitrix` (тег `harness`, статический бинарь в клиенте):
`bitrix php` — [100+50] и [60+60] одним `Request`, текстовый путь по `nginx_command_per_hit`,
`getOnlineChannels`; `bitrix traffic` — 24 клиента (long-polling и WebSocket, текст и `binaryMode`,
домен портала, 8893, 8894 с TLS) с курсором `session.mid`, переподключением через 15 с по
`SERVER_RESTART` и задержками `getConnectionAttemptDelay`, издатели — формы хита PHP; под этим
трафиком — `systemctl reload`, `systemctl stop`/`start` и `dpkg -i` пакета `ACCEPT_NEW`. Итог —
принятое (`200`) дошло до каждого адресата, `mid` не шёл назад, повторов нет, каждый подписчик
WebSocket увидел `SERVER_RESTART` каждого перезапуска, а в окне перечитывания (файл
`/tmp/traffic.reload` клиента, флаг `-reload` харнесса) доставка шла и ни одна подписка не
оборвалась. Харнесс проверен и против старого кода: на коммите `21710d0` он показывает
потери long-polling и отказы хита [100+50] — дефекты, исправленные после этого коммита.

Job'ы **deb** и **image** сервисов тоже не объявляют: контейнеры поднимают сами цели —
`${BSPUSH_CI_PREFIX:-bspush-ci}-lintian` и `-trivy` (оба с `--rm`), `-deb-seal-<pid>` у
запечатывания пакета, `${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb` у жизненного цикла и `-image*`
у проверки образа; харнессы удаляют их вместе с томами в `trap` при любом исходе. Каталог секрета
проверки образа — временный в `.cache/` репозитория: временный каталог macOS Docker Desktop не
монтирует. Шаг
`setup-buildx-action` локально пропускается вместе с остальными `uses:`: Docker Desktop с
хранилищем образов containerd экспортирует OCI нескольких платформ и штатным builder'ом. Образы
стендов (`bspush-systemd:debian12`, `bspush-systemd:debian13`, `bspush-lintian:debian13`)
собираются заново при каждом прогоне — из кеша, если `Dockerfile` не менялся.

## 12. Ветки и коммиты

Работа идёт в своей ветке от `main`; в `main` она попадает слиянием `git merge --no-ff`, локально и
по просьбе заказчика. Push, теги и публикация — только по его явному разрешению.

**Сообщение коммита** — по-русски, без префиксов `feat:` и `fix:`, по образцу `git log -5 main`:

- заголовок — фраза без точки, до ~72 знаков; чаще «Область: суть» (`Сертификат: перечитывание пары
  TLS по SIGHUP`), при нужде со ссылкой в конце (`… (ADR-0071, NFR-31)`); меток планов и реестров
  («шаг N», номеров находок) в нём нет;
- после пустой строки — тело, перенесённое по ~72 знака: что изменено и почему, с номерами ADR и
  FR, именами тестов и мутантов; независимые правки — списком `- ` с отступом продолжения в два
  пробела;
- последний абзац тела — `Проверено: <команды и исход>`: что запущено и чем кончилось
  (`Проверено: make audit; make mutate MUTANTS=core IDS=L19 — убит.`); не запущенное так и названо;
- после пустой строки — трейлер `Co-Authored-By: Claude <модель> <noreply@anthropic.com>` агента,
  который писал изменение.

**Слияние** — содержательный заголовок о том, что даёт ветка, а не «Merge branch …» (`Защита
публикации, облачный режим без регистрации, префикс пути, прямой TLS`); тело — один-три абзаца,
начиная со «Слияние ветки <имя>: …», с перечнем вошедшего, абзацем `Проверено: …` и тем же
трейлером.

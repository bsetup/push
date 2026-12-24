# Репозиторий, protobuf и драйверы

Где искать код и как расширять сервер, не меняя потребителей порта. [К разработке](README.md).

- [Структура репозитория](#3-структура-репозитория)
- [Кодогенерация protobuf](#7-кодогенерация-protobuf)
- [Новый драйвер бэкенда](#8-как-добавить-новый-драйвер-бэкенда)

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
site/                        сборочная настройка сайта документации
  content/docs/              публичные architecture/, compatibility/, configuration/,
                             deployment/ и differences/
docs/                        внутренние development/, requirements/ (включая трассируемость),
                             dependencies/, go-skills.md и adr/; исторические указатели
scripts/
  filesize/                  проверка NFR-03 (make filesize, входит в audit)
  docwidth/                  ширина новых строк Markdown (make docwidth, входит в audit)
  trace/                     трассируемость требований: docs/requirements/traceability.md и go test -list (make trace)
  links/                     ссылки документации без сети (make links)
  mutate/                    прогонщик мутантов и наборы sets/{core,transport,sabotage}.py
  sbom/                      нормализация и самопроверка SBOM выпуска (make sbom, make release)
  licenses/                  сборка THIRD_PARTY_LICENSES из отчёта go-licenses (make licenses)
  oci/                       чтение архива OCI: метки и бинарь платформ, макет одной платформы
  release.sh                 выпуск из тега (make release)
  publish-release.sh         состояние и публичная выкладка GitHub Release и образа GHCR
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
  nginx/                      deployment/nginx.md и конфиг роли bitrix-env (run.sh, scenarios.sh)
  compose/                    deployment/docker.md: config, up, /healthz, публикация (run.sh)
.github/workflows/           ci.yml (audit, nginx, compose, redis-ha, sql-ha, backends, deb, image,
                             acceptance), nightly.yml (vuln, fuzz), release.yml (выпуск по тегу v*)
Makefile                     цели §2
go.mod                       module bsetup-push, go 1.27.0, toolchain go1.27.5
.golangci.yml                конфиг golangci-lint v2 (§1)
```

Под `internal/backend/` рядом с контрактными наборами живёт `storestress` — нагрузочные проверки
порта Store поверх живых драйверов, целиком за тегом `backends`; под `internal/config/testdata/`
— `hostile/`, враждебные конфигурации: у каждой — ожидаемый отказ или предупреждение
(`TestHostileConfigurations`).

`internal/` плоский по слоям — без `service/`, `repository/`, `handler/`. Вложенность допустима для
семейства взаимозаменяемых реализаций одного интерфейса под общей крышей, как у `internal/backend/`,
по образцу драйверов `database/sql`, и для сгенерированного кода `internal/protocol/pb/`.

Таблица драйверов из раздела [«Три порта»](../../site/content/docs/architecture/state.md#три-порта)
не 1-в-1 с каталогами `internal/backend/`: имя драйвера в
конфиге (`store.driver`, `bus.driver`, `presence.driver`) — это ключ таблицы фабрик в
`internal/app`,
а не имя пакета. `mysql` и `postgres` — два разных ключа, обе реализации живут в одном пакете
`sqldb/`, различаясь диалектом SQL внутри; у порта Presence ключ, наоборот, один на все диалекты —
`sql`, а диалект определяется по
[`dsn`](../../site/content/docs/configuration/dsn.md#sql-presence-и-tenantsdsn).
Разброс:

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

## 7. Кодогенерация protobuf

`.proto`-файлы лежат в `api/proto/` и повторяют схему оригинала дословно, включая `fixed32` у
`created` и отсутствие length-префикса у сообщения на проводе (FR-24). Генерация — `make proto`
(`buf generate` через `go run`, [§1](README.md#1-требования-к-окружению)), выходной Go-код ложится в
`internal/protocol/pb/` — это то же
самое место, что `.golangci.yml` явно исключает из проверки
`revive`/`gocritic`/`staticcheck`/`unused`.

Сгенерированный код **коммитится в репозиторий**. Так `make build` и `make test` не требуют ни сети,
ни `buf`, ни `protoc` — они работают с уже лежащим в дереве `.go`-файлом; `buf` нужен только тому,
кто
меняет `.proto` и явно перегенерирует. Расхождение `.proto` и закоммиченного `pb/` — повод для
`make proto` перед коммитом, а не для ручной правки сгенерированного файла: сгенерированный код не
редактируется руками именно потому, что следующий `make proto` перезапишет правку без
предупреждения.

## 8. Как добавить новый драйвер бэкенда

1. Новый пакет в `internal/backend/<name>/`, реализующий один или несколько из `push.Store`,
   `push.Bus`, `push.Presence` — структурно: объявлять соответствие не нужно, достаточно совпадения
   сигнатур. `internal/push` драйвер импортирует только ради типов данных из них (`Draft`,
   `Envelope`, `ProcessStats`) и sentinel-ошибок (`ErrUncertain`).
2. Запись в таблице фабрик `internal/app` — по одной строке на порт, который драйвер закрывает, с
   ключом, совпадающим с именем драйвера в конфиге (`store.driver`, `bus.driver`,
   `presence.driver`).
3. Запись в таблице допустимых значений `internal/config` — тот же ключ, иначе валидатор конфига
   отклонит имя драйвера ещё до того, как дело дойдёт до `internal/app`.
4. Ключи таблицы фабрик и таблицы допустимых значений обязаны совпадать (NFR-09) — инвариант
   проверяется тестом `TestFactoryTablesMatchConfigDriverNames` в `internal/app`, сравнивающим
   списки ключей обеих таблиц по каждому из трёх портов; тест красный, если добавлена запись в одну
   таблицу и забыта в другой.
5. Новый драйвер обязан пройти контрактный набор своего порта (`storetest`/`bustest`/`presencetest`,
   [§5](testing.md#5-правила-тестов)) — это единственный способ доказать, что он взаимозаменяем с
   уже существующими без ручной
   сверки поведения. Метод `Ping` в контрактный набор не входит, но входит в интерфейсы портов на
   стороне `internal/app`: без него драйвер просто не соберётся, а `/readyz` не считал бы его
   исправным молча ([ADR-0027](../adr/0027-readiness-follows-store.md)).
6. Если драйвер тянет внешний сервис — тесты идут под `//go:build backends` и `t.Skip` по DSN
   ([§5](testing.md#5-правила-тестов)),
   чтобы обычный `make test` не начал требовать сеть.
7. Новая рантайм-зависимость — запись в [реестре библиотек](../dependencies/runtime.md) (NFR-04).
   Если драйвер меняет наблюдаемое клиентом поведение, нужен новый ADR (NFR-05). Смена одной
   только схемы хранения не задевает
   [внешний контракт](../../site/content/docs/architecture/README.md#граница-совместимости).
8. Если драйвер должен встать умолчанием одного из пресетов режима (`standalone`/`single`/`cluster`)
   —
   правка таблицы пресетов в `internal/config`; без этого драйвер всё равно выбираем точечно, пресет
   лишь подставляет значение по умолчанию
   ([режимы как пресеты](../../site/content/docs/architecture/state.md#режимы-как-пресеты)).

Что проект сознательно не поддерживает, перечислено в [границе работ](../requirements/scope.md).

### Внутренние ограничения

**Рассылка одного `mid`.** `hub.Broadcast` и `Bus.Publish` несут тело сообщения каждому
получателю. Рассылать только `mid` и дочитывать тело из `Store` на стороне соединения сократило бы
трафик между инстансами на широковещательных публикациях ценой лишнего чтения хранилища. Отложено
до замеров на реальной нагрузке ([ADR-0024](../adr/0024-bus-envelope-format.md)).

**Признак приватной части канала.** `channel.Ref` несёт признак наличия только у публичной части
(`HasPublic`), а приватную проверяют по `Private.IsZero()`, поэтому канал из одних нулей неотличим
от «приватной части нет». Практически это недостижимо — идентификаторы каналов порождаются как md5;
признак `HasPrivate` задел бы `hub`, `Store`, `push` и кодек конверта шины.

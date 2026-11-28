# Go-скиллы: проектный чек-лист

Документ — для того, кто правит Go-код `bsetup-push` с опорой на скиллы `samber/cc-skills-golang`:
что проект решил иначе, чем скилл, что к проекту неприменимо и где ошибка обходится дороже всего.
Это выжимка под проект, а не копия: оригиналы закреплены на коммите `d68d80a` (лицензия MIT,
© 2026 Samuel Berthe) и лежат вне репозитория —
`~/.claude/skill-library/cc-skills-golang@d68d80a/golang-<name>/SKILL.md`, рядом `references/`.
Плагин скиллов не ставится: автозагрузка грузила бы их в каждую сессию. Какие скиллы к какому
пакету — таблица в [`CLAUDE.md`](../CLAUDE.md).

В секции скилла: «Применимо в проекте» — где правило касается проекта и где ошибка дороже всего
(само правило — в SKILL.md); «Переопределено проектом» — решение проекта сильнее скилла, с
причиной; «Не применимо» — части скилла, которым в проекте нет предмета.

## Общие правила

- **Режим — Review, последовательно.** Orchestration и Audit mode, fan-out субагентов, ultrathink,
  worktree на каждую правку не применяются. SKILL.md открывается при сомнении в пункте — нужный
  раздел; `references/` — только если раздел на них ссылается и без них не понять.
- **Приоритет источников:** [compatibility.md] > ADR и [differences.md] > `CLAUDE.md` и
  [development.md] > скилл. Правило скилла против старшего источника не применяется; находка против
  `compatibility.md`, ADR или `CLAUDE.md` не правится молча — она выносится на решение заказчика и
  оформляется ADR. Так же, и только так, меняются видимое клиенту поведение и умолчания; отличие,
  заметное пользователю, дублируется в `differences.md`.
- **Не трогать:** `internal/protocol/pb/*.pb.go`, `api/proto`, `testdata/`, golden-файлы. Makefile
  и CI — отдельным решением, не попутно. Новая строка `go.mod` — только с записью в
  [dependencies.md] (NFR-04).
- **Каждая правка рабочего кода доказывается тестом,** который краснеет без неё (правила диверсии —
  [development.md] §5, «Как здесь работают»); doc-комментарии и документация — без доказательства.
  Правка горячей зоны, которую нечем доказать (выигрыш в выделениях без замера, перестановка без
  наблюдаемого эффекта), не делается.
- **Горячие зоны:** конвейер публикаций арендатора, `Store.Commit` и выдача `mid`, порядок
  рассылки, писатель соединения, интерфейсы портов в `internal/push`, экспортированный API, которым
  пользуются другие пакеты. Находка в них правится только с отдельной рецензией. Файлы, где дороже
  всего ошибка по правилу скилла, — «горячие» в его секции.
- **Мутанты** `scripts/mutate/sets/{core,transport,sabotage}.py` цитируют строки кода дословно
  (условия, тексты ошибок). Перед правкой строки — `grep -nF '<фрагмент>' scripts/mutate/sets/*.py`;
  подмена правится тем же изменением, затем `make mutate/check`.
- **Тесты** — testify с `*f`-сообщениями, `require.Eventually` или `testing/synctest` вместо
  `time.Sleep`, через публичный API пакета ([development.md] §5), с `-race` (NFR-02). Драйверы
  `backend/*` — ещё и `make test/backends`; свои контейнеры и тома после прогона удаляются.
- **Размер файла** — около 250 строк (NFR-03, жёстче скилла); рабочий код длиннее 300 строк —
  отказ `make filesize`; файл длиннее 270 строк режется при первой правке — по сущностям.
- **Отклонённое правило — причиной в коде**, если на это место наткнётся линтер или следующий
  читатель: `//nolint:<линтер> // причина`, `// безопасность: …` или строка doc-комментария.
- Правка закрывается зелёным `make audit`.

## golang-concurrency

**Применимо в проекте**
- У каждой долгоживущей горутины — владелец, способ остановки и ожидание. Горячие: `push/line.go`
  (`drive`), `push/courier.go` (`carry`), сборщик `push/catchup.go`, читатель и писатель WebSocket
  (`transport/handler_ws.go`, `ws_writer.go`), подписка шины (`redis/bus_read.go`, `memory/bus.go`),
  `app/serve.go`, `app/shutdown.go`. Блокирующая отправка в них — в `select` с `ctx.Done()`.
- Ни одной горутины на сообщение или получателя: их число растёт только с соединениями (под
  лимитами) и арендаторами.
- Под мьютексом — ни ввода-вывода, ни записи в сокет (NFR-24), порядок захвата единый. Горячие:
  шарды `hub`, `push/core.go`, `push/line.go`, `push/peers.go`.
- Отправленное не мутируется: `*protocol.Outgoing` — один кадр на всех получателей рассылки; так
  же `*pb.*` в ответах и в потоке шины.

**Переопределено проектом**
- `sync.Map` → шардированный `RWMutex` с map: рассылка копирует список получателей под `RLock` и
  пишет вне блокировки (NFR-24). Не заменять.
- `go.uber.org/goleak`, `errgroup`, `singleflight` → только с записью в `dependencies.md` (NFR-04);
  `golang.org/x/sync` в `go.mod` лишь косвенный. Конвейер и писатель — свои ([ADR-0039],
  [ADR-0040]).
- «Буфер маскирует backpressure», «отправлять копии» → очередь писателя ограничена байтами
  `server.max_buffer_bytes`, переполнение закрывает соединение ([ADR-0005], [ADR-0043]); общий
  кадр на рассылку намерен — одна сериализация на всех. На буферизованный канал не переводить.
- Профиль `goroutineleak` (Go 1.27) — инструмент эксплуатанта (`/debug/pprof/goroutineleak` на
  служебном слушателе, pprof выключен по умолчанию); в тесты и CI не вводится.

**Не применимо:** `samber/ro`, конвейеры-итераторы из `references/pipelines.md`.

## golang-safety

**Применимо в проекте**
- Типизированный nil-указатель не уходит в интерфейс (`error`, порт, `http.Handler`). Горячие:
  `app/factories.go`, конструкторы драйверов.
- Дописываемый чужой срез — `s[:len(s):len(s)]` или `slices.Clone`. Горячие: `push/catchup.go`
  (дописывает в результат `Store.Since`), партии `push/line.go`, буферы кадров `protocol`.
- Наружу — копия внутреннего среза или map: `hub.Conn.Refs()` (уходит в `Presence.Touch` и
  `Store.LastID`), снимок `tenant.Registry`, memory-хранилище.
- Сужение целых — проверка диапазона или `//nolint:gosec // G115: …` с причиной. Горячие:
  `protocol/messageid.go`, `protocol/issue.go`, `push/publish.go`, `memory/commit.go`.
- Значение конфигурации для `time.NewTicker`, `Reset`, `make(chan, n)` или деления проверено
  валидатором на `> 0` (`config/validate_limits.go`): `NewTicker` паникует на `≤ 0`.
- Очередь на срезе обнуляет вынутые элементы (`queue` в `hub/conn.go` и `push/line.go`);
  транзакция порции сборщика — в замыкании, а не `defer` в цикле (`sqlite/gc.go`,
  `sqldb/gc_batch.go`); protobuf, который может быть nil, читается через `Get*()`.

**Переопределено проектом**
- «Всегда защитная копия» → передача владения срезом, записанная в doc-комментарии порта или
  метода, копии не требует; без такой записи — копия.
- `//nolint:gosec // G115` «секунды `mid` помещаются в `uint32` до 2106 года» — решение схемы
  (`fixed32 created`, [ADR-0013]), а не дефект.
- `return nil, nil` как «значения нет» — норма, где это записано в doc-комментарии: `cursorOf` в
  `transport` (курсор, курсора нет, курсор не по грамматике) и `listenObservability` в `app`.
  Линтер `nilnil` не включён.
- `float64` через `==` в `wsVersionAccepted` (`transport/handshake.go`) — контракт: оригинал
  сравнивает версию строгим равенством числа JS ([compatibility.md] §1.2).

**Не применимо:** `unsafe` и cgo (в коде нет), `math/big` для денег.

## golang-context

**Применимо в проекте**
- Один контекст по цепочке запроса: `r.Context()` → ядро → драйвер. Горячие: обработчики
  `handler_sub*`, `handler_rest`, `handler_ws` → `push/subscribe.go`, `push/catchup.go`.
- Контекст в структуре — только контекст жизни долгоживущего объекта, с `//nolint:containedctx` и
  причиной: `ctx` в `hub/conn.go`, `writes` в `transport/handler_ws.go` ([ADR-0043]), `halt` в
  `push/core.go` ([ADR-0080]).
- `context.Background()` — в точках входа (`cmd`, `app.Run`, `app.Inspect`, тесты) и в отвязках
  ниже; переживающая отмену работа — на `context.WithoutCancel` (освобождение блокировки миграции
  в `sqldb/migrate.go`); nil-контекст от библиотеки заменяется (`backend/redis/logger.go`).
- Долгие циклы и повторы ждут через `select` с `ctx.Done()`: сборщики драйверов, переподключение
  шины Redis, опрос блокировки миграции, `push/retry.go`. Повтор отправителя в шину ждёт паузу в
  `select` с `halt.Done()` — контекстом жизни отправителей ядра, который отменяет срок остановки;
  на нём же идёт попытка (`push/courier_retry.go`, [ADR-0080]).

**Переопределено проектом**
- «`Background` глубже точки входа рвёт цепочку» → намеренные отвязки; на `r.Context()` их не
  «чинить», линтер `contextcheck` поэтому не включён:
  - операция конвейера публикаций (`opContext` в `push/line.go`): отмена ожидающего не отменяет
    исполнение, срок — свой у каждой операции ([ADR-0004], [ADR-0039]);
  - ожидание публикации и работа доверенных маршрутов в паузе остановки (`handler_pub.go`,
    `handler_rest.go`, `workContext` в `inflight.go`): издатель уходит сразу за ответом, а
    остановка ждёт начатые публикации;
  - WebSocket: чтение кадра (`ws_reader.go` — отмена посреди кадра рвёт соединение без `1001`) и
    записи писателя (`ws_writer.go`); курсор опроса на остановке (`handler_sub_timeout.go`);
  - жизнь соединения в реестре (`hub/membership.go`);
  - фоновые циклы, контекст запросов (отменяется после паузы `shutdown_delay`, а не сигналом),
    сроки остановки и закрытие собранного при отказе старта (`app/run.go`, `app/shutdown.go`,
    `closeWithin` в `app/serve.go`; [ADR-0007], [ADR-0042]);
  - записи `logrepeat` фоновых компонентов (`push`, `hub`, `app/errorlog.go`): событие конвейера
    или реестра, а не запроса, и обработчики `slog` проекта контекст не читают.
- «В значениях — только метаданные» → в контексте запроса — логгер с `request_id`
  ([development.md] §4) и то, что роутер разобрал один раз: подпротокол апгрейда
  (`transport/ws_accept.go`) и `id` срезанного префикса арендатора (`transport/prefix.go`,
  [ADR-0078]); зависимостей и данных ядра в нём нет.

**Не применимо:** OpenTelemetry и трейсинг между сервисами, исходящие HTTP-клиенты.

## golang-error-handling

**Применимо в проекте**
- `_ =` — только с причиной: горячие `w.Write` в `transport/respond.go` и `target.go`, `Close` на
  путях отказа старта. Errcheck `check-blank` не включён: намеренных `_ = x.Close()` много.
- Независимые ошибки закрытия — `errors.Join` (`app/shutdown.go`, `app/serve.go`,
  `app/tenants.go`).
- Отказ либо в журнал, либо наверх. Горячие: `push/issue.go` (`push.ErrNotExecuted` — ядро уже
  записало отказ и метрику, вызывающий не повторяет), `failCode` (`transport/fail.go`), драйверы.
- Отказ с кодом — `protocol.Coded`; в `40xx` отображает только `protocol.CodeOf` (NFR-12),
  транспорт не дублирует его своими `errors.Is`. Клиенту — только коды и тексты контракта
  ([compatibility.md] §5): `500` — с пустым телом, `/readyz` — без текста драйвера.
- Паника драйвера на границе горутины конвейера превращается `recover` в ошибку (`push/issue.go`,
  `push/courier_retry.go`); у каждой долгоживущей горутины — решение о панике.
- Журнал — `slog` с типизированными атрибутами (`sloglint` с `attr-only`), сообщение постоянное.
  Уровни: `error` — отказ сервера, `warn` — деградация, `debug` — отказ клиента; повторяющееся —
  через `logrepeat`. Отказ, который оригинал глотал, — запись `error` и/или счётчик (NFR-13,
  [ADR-0049]).

**Переопределено проектом**
- «`%w` внутри, `%v` на границе» → образец `fmt.Errorf("%w: …: %v", Sentinel, cause)`:
  оборачивается sentinel, причина — текстом, чтобы `CodeOf` видел один код, а цепочка драйвера не
  утекала (`push/subscribe.go`, `catchup.go`, `validate.go`, `channel/parse.go`,
  `transport/handler_rest.go`, `ws_reader.go`). `errorlint` включён с `errorf: false`; двойным
  `%w` не «чинить».
- Контекст обёртки — короткий, без пересказа аргументов и без секретов даже через `%w`; отказ
  разбора строки подключения — постоянный текст без `%w`: разборщики цитируют пароль
  ([development.md] §4, NFR-22).
- Тексты sentinel-ошибок — по-русски, причина без префикса пакета `"pkg: …"`; код отказа — в
  `protocol.Coded`, а не в тексте (`push/errors.go`).
- Намеренный «не отказ» — не дефект: клиент, ушедший до ответа, — запись `debug`
  (`transport/handler_rest.go`); размер файла sqlite не узнать — он считается большим, `nilerr`
  подавлен с причиной (`sqlite/check.go`). Журнал запросов ведёт nginx.

**Не применимо:** `samber/oops` и стек в ошибке, `samber/slog-*`, tint, обработчики sentry и APM —
новые зависимости ([dependencies.md] §6–7).

## golang-security

**Применимо в проекте**
- До находки — проследить данные до входа (`sub` клиента, PHP на доверенном маршруте, заголовки
  nginx, шина, строки БД), проверки выше и границу доверия ([compatibility.md] §4, NFR-21). Защита
  выше снижает тяжесть, но не снимает находку; осознанный пропуск — `// безопасность: …` в коде.
- Подписи — `hmac.Equal` (`channel/verify.go`, [ADR-0050], гвард
  `TestSignatureComparisonIsConstantTime`); случайность — `crypto/rand`, `math/rand` в рабочем коде
  запрещён. SQL — см. golang-database.
- Секреты — ни в журнале на любом уровне, ни в тексте ошибки (NFR-22); печать — через
  `tenant.Secret` и `config.RedactDSN`. Значения клиента в журнале — атрибутом и с обрезкой длины
  (`clientId` и `Host` в `tenant`, путь и target в `transport`).
- Ресурсы клиента ограничены до разбора: размер и срок тела, число сообщений и каналов, бюджет
  разбора protobuf в `protocol/wire.go` ([ADR-0043], [ADR-0045]); у `[[listener]]` заданы
  `ReadHeaderTimeout`, `IdleTimeout`, `MaxHeaderBytes`. Новый разборщик внешнего ввода приходит с
  фазз-целью (`make fuzz`).
- `X-Forwarded-For` и `X-Real-IP` — только от `security.trusted_proxies`, сопоставление сетью
  ([ADR-0015], NFR-20, `transport/clientip.go`). Переполнение из ввода (срок жизни, курсор `mid`,
  счётчик арендатора) проверяется до применения ([ADR-0020]).
- Пути файлов — только от оператора, `//nolint:gosec // G304` с причиной; файл журнала — `0o600`,
  каталог SQLite — `0o750`; путь запроса канонизируется до выбора маршрута ([ADR-0033]).

**Переопределено проектом**
- HMAC-SHA1 по умолчанию — алгоритм протокола (FR-04, [compatibility.md] §3.2); sha256/384/512 —
  конфигурацией, `//nolint:gosec // G505` обоснован.
- `Access-Control-Allow-Origin: *` без HSTS, CSP, `X-Frame-Options`, `nosniff` — набор заголовков
  контрактен ([compatibility.md] §2.3, [ADR-0052]); TLS и заголовки безопасности — у nginx
  ([deployment.md] §5).
- Проверка `Origin` у WebSocket выключена: cookie и сессии нет, доступ разграничивают подписи
  ([compatibility.md] §8.1); `101` до проверки подписи и отказ `4010` кадром закрытия — контракт.
- Ограничение частоты по умолчанию выключено ([ADR-0018]); `test_key` действует для всех
  арендаторов ([ADR-0028]); вытеснение соединений владельцем подписи пары канала воспроизведено
  намеренно ([compatibility.md] §9.1).
- `/pub/` арендатора `network` без аутентификации: его закрывает сеть — слушатели публикации и
  служебный по умолчанию на loopback, подписки — публичен по назначению (NFR-21). Арендатор `basic`
  требует пароль Basic, сравнение — SHA-256 обоих значений и `subtle.ConstantTimeCompare`
  ([ADR-0075]); `Authorization` читается только на доверенном маршруте. `WriteTimeout` у
  `[[listener]]` не задаётся — он убил бы long-polling.
- Поле `text` легаси-кадра — тело как есть, значением, а не JSON-строкой ([ADR-0017]); замены в нём
  — только решётка маркера, U+2028/U+2029 и LF/CR, без которых кадр режет клиент ([ADR-0062]).
- Адрес клиента за nginx роли bitrix-env выбирает клиент — граница эксплуатанта ([deployment.md]),
  а не правка кода. gosec — внутри golangci-lint, govulncheck — `make vuln` (сеть, вне `audit`).

**Не применимо:** cookie и сессии, хеши паролей, AES-GCM, `html/template` и XSS, SSRF и open
redirect (исходящих HTTP нет), загрузки файлов и zip-бомбы, `os.Root`, аналитика и GDPR.

## golang-data-structures

**Применимо в проекте**
- Предвыделение — где размер известен или оценим: `hub/broadcast.go`, партии `push`, кодирование
  `protocol`, чтение драйверов. Размер, заданный клиентом, ёмкостью не становится: `refs` в
  `channel/parse.go` растёт без предвыделения намеренно.
- Фиксированный размер — массив-значение: `channel.ID [16]byte`, `protocol.MessageID [13]byte`
  сравнимы и годятся в ключ map. При известном размере — ёмкость точного размера
  (`protocol/legacy.go`) или `Grow` (`protocol/infos.go`).
- map не сжимается: долгоживущая map с ключами клиентов или арендаторов ограничена и чистится.
  Горячие: `push/ratelimit.go`, `hub/alias.go`, шарды `hub`, `logrepeat`, memory-хранилище.

**Переопределено проектом**
- Сторонние коллекции (gods, golang-set, deque) не берём (NFR-04, [dependencies.md] §6–7).
- Очередь писателя ограничена байтами, а не числом элементов ([ADR-0005], [ADR-0043]).
- Store в памяти — драйвер разработки и тестов: карты после сборки мусора не сжимаются, сборщик
  идёт одним проходом под замком; так и записано в doc-комментарии пакета, пересборка карт не
  делается.
- Проверка тела `json.Valid([]byte(тело))` на Go 1.27 копирует тело один раз — принято
  ([ADR-0063], страж `TestBodyCheckCopiesBodyAtMostOnce`).

**Не применимо:** `unsafe.Pointer` и `weak.Pointer` (появление — решение с ADR), оптимизация
раскладки без профиля (`fieldalignment` выключен).

## golang-database

**Применимо в проекте**
- Динамика SQL — только из констант диалекта и белых списков, склейка — лишь их и списков `?`, с
  `//nolint:gosec // G202: …`; `bind()` переводит `?` в `$n` без подстановки значений. Горячие:
  `sqldb/dialect.go`, `commit.go`, `marks.go`, `read.go`, `processes.go`; `sqlite/read.go`.
- Срок выражения — контекст операции (`op_timeout`, сроки порции сборщика и миграции);
  подготовленные операторы закрываются явно (`sqlclosecheck`).
- Партия — `mid` и запись одной транзакцией (`sqldb/commit.go`, [ADR-0040]). Подтверждённый
  конфликтный откат SQL допускает повтор всей партии в одном сроке операции; иной отказ `COMMIT`
  — `push.ErrUncertain` ([ADR-0084](adr/0084-sql-transaction-retry.md)). У PostgreSQL умолчание —
  `read committed`; при явно заданном более строгом уровне успех ограниченного повтора не обещан.
- Читаешь, чтобы изменить, — в одной транзакции (`UPDATE … RETURNING`, у MySQL — `UPDATE`, затем
  `SELECT`); изоляция сборщика sqldb — явно `LevelReadCommitted`. Пул задан целиком, включая
  `SetConnMaxLifetime` (`sqldb/connect.go`); у sqlite — один писатель.
- Сборщик — порциями ([ADR-0036]); списки `IN (?…)` ограничены лимитами запроса (предел
  параметров MySQL и PostgreSQL — 65535).
- Тесты драйвера — общий контрактный набор (`storetest`, `bustest`, `presencetest`; NFR-10) и
  живые сервисы за тегом `backends` с `TEST_*_DSN`, без моков SQL.

**Переопределено проектом**
- sqlx и API pgx → `database/sql` с ручным `Scan`, PostgreSQL — через `pgx/v5/stdlib`
  ([dependencies.md] §2.4–2.5).
- Внешний инструмент миграций → миграции в коде при старте под блокировкой, `schema_version`
  ([ADR-0034]); изменение схемы — новым шагом миграции с ADR, применённые шаги не правятся.
- Отказ фиксации у sqlite — обычная ошибка, не `ErrUncertain`: файл локальный, исход определён,
  повтор партии безопасен.
- Redis — не SQL: по смыслу берутся сроки, атомарность (скрипт Lua, `TxPipeline`), пачки
  конвейером ([ADR-0053]), `redis.Nil`, проброс отмены. Повтор go-redis отключён только у скрипта
  партии ([ADR-0059]). `ConnMaxLifetime` пулу go-redis не задаётся: переключение мастера
  библиотека отрабатывает сама.

**Не применимо:** ORM, `sqlx.In`, `StructScan`, теги `db:"…"`, `pgx.CollectRows`,
`SELECT … FOR UPDATE` для очередей задач, сериализуемая изоляция «для финансов».

## golang-dependency-injection

**Применимо в проекте**
- Весь граф — в `internal/app` (`app.Run`, `app.Inspect`); `cmd/bsetup-pushd` читает флаги и зовёт
  одну точку входа; реализация порта выбирается таблицей фабрик ([development.md] §4, §8).
  `driverDeps` из `internal/app` не выходит; окружение читает `config.Load`, а кроме него — только
  `cmd/bsetup-pushd`: снимок `BSPUSH_` для перечитывания и `RUNTIME_DIRECTORY`, `MAINPID` подкоманды
  `reload` ([ADR-0070]); `NOTIFY_SOCKET` `app.Run` берёт из того же окружения процесса
  (`Reload.Environ`, [ADR-0071]).
- Логгер — полем при конструировании с фолбэком `slog.Default()`; `slog.SetDefault` — один раз, в
  `app.Run` (`inspect` его не зовёт).
- Подмена в тестах — на границе интерфейса (шпионы, наборы `storetest`, `bustest`,
  `presencetest`), а не присваиванием глобалам.
- Открытое закрывается на всех путях отказа старта; остановка — в порядке, обратном запуску
  ([ADR-0007], [ADR-0042]; `app/serve.go`, `shutdown.go`, `tenants.go`).

**Переопределено проектом**
- wire, dig, fx, `samber/do` → ручная сборка в `internal/app` (NFR-04).
- «Спросить архитектуру» (Design mode, clean, hexagonal, DDD) → архитектура зафиксирована:
  плоский `internal/`, три порта ([ADR-0003]); не спрашивать.
- «Ленивая инициализация», «fail fast» → граф строится при старте целиком: неработоспособная
  конфигурация — отказ сразу ([ADR-0006]); недоступный сервис старт не останавливает, драйвер
  собирается без связи ([ADR-0035]).
- Пакетные таблицы только для чтения — норма, а не изменяемый глобал: перечни `config/names.go`,
  таблицы фабрик, границы гистограмм `stats`, `regexp` уровня пакета.
- Единственный `init()` — в `backend/redis/logger.go`: логгер go-redis глобален самой библиотекой,
  `init` кладёт готовое значение без ввода-вывода. Убирать — только если подмена в тестах
  сохраняется.
- `tenant.KeyResolver` объявлен рядом с реализацией, хотя потребитель — `transport`: граница
  названа в NFR-11 и [development.md] §3–4.

**Не применимо:** DI-контейнеры, скоупы и их клонирование, миграция на DI-библиотеку.

## golang-structs-interfaces

**Применимо в проекте**
- Интерфейс — у потребителя (`push`, `tenant`, `hub`, `transport`, `stats`); в `internal/backend`
  — только хелперы наборов тестов и локальные `querier`/`conn` ([ADR-0003]). Вторичные
  зависимости — узкие интерфейсы: `Metrics` у каждого потребителя, `pinger`.
- Поля, уходящие в TOML, — с тегами `toml`; `omitempty` или `omitzero` — осознанно.

**Переопределено проектом**
- «Интерфейсы на 1–3 метода» → порты `Store`, `Bus`, `Presence` — ролевые интерфейсы с общим
  контрактным набором тестов ([ADR-0003], NFR-10); не дробить.
- «Возвращать структуры» → таблицы фабрик `internal/app/factories.go` отдают интерфейс порта по
  имени драйвера — это и есть проверка реализации (NFR-09). Конструкторы `New*` отдают `*T`.
- Доменный тип — сгенерированный `*pb.*` ([ADR-0013]): своими структурами не оборачивается.
- `config.Duration`: `UnmarshalText` на указателе, `String` и `MarshalText` на значении — идиома
  `encoding.TextMarshaler`, как у `time.Time`. Линтер `recvcheck` не включён.

**Не применимо:** вопросы пользователю при проектировании типов, DI-контейнеры.

## golang-design-patterns

**Применимо в проекте**
- Конструктор проверяет зависимости, возвращает ошибку и подставляет умолчания нулевым полям
  `Options`; тип с небезопасным нулевым значением создаётся только им.
- Каждый внешний вызов — со сроком: операции портов (`op_timeout`), подключение, запись в
  WebSocket. Горячие: `backend/*`, `transport/ws_frame.go`.
- Ограничено всё: очереди (байты писателя, конвейер арендатора, поток шины), пулы, map по ключам
  клиента, тела, соединения на канал. Большое — порциями: докачка, сборщик, `inspect`.
- Повтор проверяет `ctx` между попытками и ждёт с нарастанием: `push/retry.go`, переподключение
  Redis, `sqldb/migrate.go`. `string`↔`[]byte` — в одном типе до границы (`protocol/legacy.go`).
- Остановка: `SERVER_RESTART` → пауза → закрытие `1001` → ожидание в общем сроке; второй SIGTERM
  завершает ([ADR-0007], [ADR-0042]; `app/shutdown.go`).
- Идентификаторы в API ядра — типы, а не строки: `channel.ID`, `protocol.MessageID`,
  `tenant.Tenant`. Валидация — на границе (конфигурация при старте, запрос — `push/validate.go`).

**Переопределено проектом**
- Функциональные опции → структура `Options` (`push`, `hub`, `transport`, `sqlite`) — сложившийся
  образец; не переписывать.
- Архитектура и fail fast — см. golang-dependency-injection; «домен без фреймворков» → доменный
  тип — сгенерированный protobuf ([ADR-0013]).
- Таблица арендаторов из БД читается целиком, без `LIMIT`: предел молча отрезал бы арендаторов
  (NFR-13); срок чтения ограничен.

**Не применимо:** builder, `//go:embed` (статики нет), гайды clean, hexagonal и DDD.

## golang-code-style

**Применимо в проекте**
- Строка кода — до 120 знаков: `golines` (`max-len: 120`, табуляция — один знак) держит
  `make lint`; комментарии он не переносит — их правят словами.
- `reflect` — только где без него никак (`config/inherit.go`). Отступление от правила — с
  комментарием-причиной по-русски.
- Комментарий объясняет «почему», а не «что» (NFR-06); критерии — [development.md] §4,
  «[Комментарии в коде]».

**Переопределено проектом**
- gofumpt и wsl → форматтеры `gofmt`, `goimports`, `golines`; дерево ради правила не
  переформатировать. `samber/lo` → `slices`, `maps` или свой цикл (NFR-04).
- «Срезы и map никогда не nil» → nil-срез допустим, если не уходит в JSON (там он даёт `null`
  вместо `[]`) и не пишется по индексу.
- Blank import только в main и тестах → регистрация `modernc.org/sqlite` в
  `internal/backend/sqlite/sqlite.go` (раскладка драйверов, [development.md] §8).
- «Больше четырёх аргументов — по одному на строку» → только в новых и правленых строках;
  параметры в структуры не перегруппировываются — это меняет сигнатуры портов и горячих путей.
- Строка-литерал длиннее предела не режется: `"…"+"…"` ломает поиск текста по журналу и
  копирование вектора. Строка табличного теста остаётся одной строкой.
- «Экспортировать минимум» → наборы остаются экспортированными и без внешних пользователей: коды
  `protocol.Code*` (таблица контракта), sentinel `push.Err*`, перечни `config` из
  [configuration.md], `config.RedactDSN`, `hub.ReasonRemoved`.

**Не применимо:** параллельные субагенты обзора стиля, ссылки на скиллы вне этого набора.

## golang-naming

**Применимо в проекте**
- Аббревиатуры целиком (`ID`, `URL`, `HTTP`, `DSN`, `TTL`, `WS`, `JSON`, `TLS`, `UID`) — кроме
  сгенерированного `pb` (`GetId`) и имён контракта (`clientId`, `privateId`).
- Без заикания: `push.PushX`, `tenant.TenantSource` — нет; главный тип `hub.Hub` — допустим.
- Конструктор — `New` при единственном главном типе пакета (`transport`, `push`, `hub`,
  `logrepeat`), `NewTypeName` — при нескольких (драйверы, `stats`, `tenant`). Константы
  перечисления — с префиксом типа (`ReasonActive`, `RatePub`).
- Одно понятие — одно имя (tenant, conn, ref, mid — словарь [architecture.md]). Устоявшиеся
  короткие имена в коротких функциях — норма: `o` для `Options`, `u` для `*url.URL`, `q` для SQL.

**Переопределено проектом**
- Подтесты — русскими описательными фразами (Angry Tests, [development.md] §5); поля таблиц —
  `want` и `got`. Sentinel — русский текст причины без префикса `"pkg: …"`
  (см. golang-error-handling).
- `Unknown` на нуле `iota` → нулевое значение — безопасное: `push.Untrusted` (fail-closed),
  `hub.ReasonActive`. Механически не вводить; числовые `protocol.Code` — контракт
  ([compatibility.md] §5).
- revive `var-naming`, `exported`, `package-comments` выключены сознательно ([development.md] §1);
  булевы поля под `is*` массово не переименовывать.
- Любое переименование — gopls или LSP rename (не sed), затем `make mutate/check`.

**Не применимо:** опции `With*` (функциональных опций нет), суффиксы `WithContext` и `In`.

## golang-lint

**Применимо в проекте**
- `.golangci.yml` — источник истины, каждое изменение — с комментарием-причиной по-русски; набор
  линтеров и исключения — [development.md] §1 («Линтеры»). `make lint` первой строкой зовёт
  `config verify`: настройка вне схемы пина иначе молча не действует.
- В v2 перечисленный `revive.rules` заменяет умолчания: добавляя правило, сохранять весь список.
- `//nolint:<линтер> // причина` — со ссылкой на ADR, когда причина в решении проекта; голая
  директива и директива без причины запрещены (`nolintlint`). gosec, bodyclose, sqlclosecheck без
  сильной причины не подавляются; исключения `_test.go` — только перечисленные в конфиге.
- Новый линтер — этапом: прогон `--enable-only <линтер>` закреплённым бинарём (временный конфиг —
  вне дерева) → правка находок → включение.

**Переопределено проектом**
- `@latest` → пин golangci-lint v2.15.0 с `GOTOOLCHAIN=go1.27.4` (`GOLANGCI_LINT` в Makefile):
  версия линтера идёт за тулчейном ([dependencies.md] §4.3).
- Не включены после замера, вернуть — только отдельным решением: `contextcheck` (намеренные
  отвязки), `nilnil` (`nil, nil` = «значения нет»), `forcetypeassert` (дублирует errcheck
  `check-type-assertions`), `recvcheck` (`config.Duration`), `thelper` (ложные на подтестах
  наборов), `paralleltest` (ни одного `t.Parallel()`: тесты делят `slog.Default` и стенды),
  `dupword` (`end end` в Lua), `misspell` (комментарии русские), `varnamelen`, revive
  `argument-limit`, `unused-receiver` и
  прочие вкусовые правила, gocritic `enabled-tags`, errcheck `check-blank`, testifylint
  `encoded-compare` (тела и кадры — побайтный контракт, `JSONEq` ослабил бы проверки).
- gofumpt, wsl, godot, пороги funlen, gocyclo и nestif → не вводить: переформатирование дерева,
  русские комментарии, NFR-03 вместо funlen. `modernize` есть в пине, но не включён — отдельное
  решение. `unparam` и govet `shadow` — сверх эталона скилла, оставить.

**Не применимо:** golangci-lint-action и CI-обвязка из скилла, субагенты чистки легаси.

[ADR-0003]: adr/0003-three-ports-and-modes.md
[ADR-0004]: adr/0004-unconfirmed-publish.md
[ADR-0005]: adr/0005-slow-client.md
[ADR-0006]: adr/0006-require-signing-key.md
[ADR-0007]: adr/0007-graceful-shutdown.md
[ADR-0013]: adr/0013-protobuf-as-domain-type.md
[ADR-0015]: adr/0015-debug-allowlist-cidr.md
[ADR-0017]: adr/0017-legacy-text-raw-body.md
[ADR-0018]: adr/0018-rate-limiting.md
[ADR-0020]: adr/0020-counter-exhaustion.md
[ADR-0028]: adr/0028-diagnostic-key-is-a-signing-key.md
[ADR-0033]: adr/0033-canonical-request-target.md
[ADR-0034]: adr/0034-schema-version-and-migrations.md
[ADR-0035]: adr/0035-unreachable-service-at-startup.md
[ADR-0036]: adr/0036-sql-gc-without-locking-publishers.md
[ADR-0039]: adr/0039-write-before-broadcast.md
[ADR-0040]: adr/0040-batch-commit.md
[ADR-0042]: adr/0042-bounded-shutdown-and-signals.md
[ADR-0043]: adr/0043-writer-buffer-in-bytes.md
[ADR-0045]: adr/0045-bounded-client-resources.md
[ADR-0049]: adr/0049-failures-visible-where-original-was-silent.md
[ADR-0050]: adr/0050-constant-time-signature-comparison.md
[ADR-0052]: adr/0052-response-differences-invisible-to-parsers.md
[ADR-0053]: adr/0053-bus-publishes-batches.md
[ADR-0059]: adr/0059-commit-script-without-library-retry.md
[ADR-0062]: adr/0062-legacy-frame-escapes-client-splitters.md
[ADR-0063]: adr/0063-body-check-copy-on-go-1-27.md
[ADR-0070]: adr/0070-reload-rereads-files-and-tenant-env.md
[ADR-0071]: adr/0071-readiness-without-dependency.md
[ADR-0075]: adr/0075-publish-auth-per-tenant.md
[ADR-0078]: adr/0078-tenant-path-prefix.md
[ADR-0080]: adr/0080-bus-with-storage.md
[architecture.md]: architecture.md
[compatibility.md]: compatibility.md
[configuration.md]: configuration.md
[dependencies.md]: dependencies.md
[deployment.md]: deployment.md
[development.md]: development.md
[differences.md]: differences.md
[Комментарии в коде]: development.md#комментарии-в-коде

# Конфигурация

Справочник схемы TOML и переменных окружения `bsetup-pushd`. Три порта (Store, Bus, Presence),
режимы standalone/single/cluster и мультиарендность описаны в [`architecture.md`](architecture.md),
пределы и коды ошибок — в [`requirements.md`](requirements.md); здесь — только форма конфига и то, как
его читать. Готовые пресеты лежат в [`configs/`](../configs/): `standalone.toml`, `single.toml`,
`cluster.toml`, `bitrix-env.toml`, `dev.toml`.

Файл передаётся флагом `-config` любой подкоманде: `bsetup-pushd serve -config prod.toml` запускает
сервер, `bsetup-pushd config -config prod.toml` проверяет конфигурацию и печатает итоговый набор
драйверов без запуска (FR-49) — этой подкомандой стоит проверять файл перед каждым дописанным сюда
изменением. Основной файл может включать фрагменты, которые переопределяют его настройки
(`include`, см. [«Файлы конфигурации»](#файлы-конфигурации)). Импорт конфигурации оригинального
push-сервера не делается: перенос значений из `.settings.php` — ручной, схема соответствия в §8.

## Обзор секций

| Секция | Обязательна | Кардинальность | Назначение |
|---|---|---|---|
| `[server]` | да | 1 | режим и рантайм-параметры процесса |
| `[[listener]]` | нет² | массив | сетевые адреса и включённые на них маршруты |
| `[paths]` | нет | 1 | литеральные пути маршрутов; умолчания уже bitrix-совместимы |
| `[security]` | нет | 1 | алгоритм подписи по умолчанию, доверенные сети, диагностика |
| `[tenants]` | нет | 1 | источник арендаторов из БД (в дополнение к `[[tenant]]`) |
| `[[tenant]]` | да¹ | массив | арендаторы — порталы с ключами подписи |
| `[store]` | нет³ | 1 | драйвер и DSN хранилища истории и выдачи `mid` |
| `[bus]` | нет³ | 1 | драйвер и DSN межинстансной шины |
| `[presence]` | нет³ | 1 | драйвер и DSN присутствия и реестра процессов |
| `[limits]` | нет | 1 | лимиты FR-33 и ограничение частоты запросов |
| `[log]` | нет | 1 | уровень, формат и файл логов |
| `[observability]` | нет | 1 | адрес метрик, `/healthz`, `/readyz`, pprof |

¹ Арендаторы только явные: без единого `[[tenant]]` при `tenants.source = "config"` сервер не
стартует (FR-42, ADR-0067). Однопортальной установке достаточно одного арендатора — `id = "default"`
и ключ портала, его можно задать и переменной `BSPUSH_TENANT_DEFAULT_KEY`; при источнике из БД
(`tenants.source` ∈ `{sql, both}`) арендаторов даёт таблица. См. §5 и §7.

² Если ни в одном файле конфигурации нет `[[listener]]`, действует умолчание: подписка (`sub`) на
`0.0.0.0:8080`, публикация и `rest` (`pub`, `rest`) на `127.0.0.1:9010` (см. §5).

³ Секция как TOML-таблица необязательна — у каждого ключа внутри есть собственное умолчание (см.
§5). Но если действующий драйвер — явно заданный или подставленный пресетом `server.mode` — требует
непустого `dsn` (`sqlite`/`mysql`/`postgres`/`redis` у Store, `redis` у Bus, `redis`/`sql` у
Presence), пустой `dsn` останавливает старт (см. §7).

## Общие соглашения

Длительности (`*_ttl`, `*_timeout`, `*_delay`, `*_interval`) — строки в формате `time.ParseDuration`
(`"24h"`, `"120s"`, `"400ms"`). Размеры — целые числа байт. Сети — строки в нотации CIDR (`"10.0.0.0/8"`,
`"::1/128"`), сопоставляются как сети, а не подстроки (NFR-20). Списки скаляров — обычные TOML-массивы
в файле и строки через запятую без пробелов в переменной окружения (§6).

Часть значений, которые в оригинале настраиваемы, у `bsetup-pushd` — фиксированные константы внешнего
контракта (`architecture.md`, §2.1) и в конфиг сознательно не выведены: таймаут long-polling без
курсора — 40 секунд; интервал WebSocket-ping — 120 секунд; окно коалесцирования исходящих
WebSocket-сообщений — 400 мс; пол для кодов закрытия WebSocket — 1000; докачка возвращает не более 100
сообщений на канал и не более 200 суммарно (FR-30); `WriteTimeout` у `http.Server`
не задаётся никогда — фиксированное значение убило бы long-polling (`architecture.md`, §8). Если
значение здесь не встречается — значит, оно одно из этих, и переменной под него нет.

### Файлы конфигурации

Конфигурация собирается из основного файла — его называет `-config` — и фрагментов, которые он
включает ключом верхнего уровня `include` (FR-55, [ADR-0068](adr/0068-config-files.md)). Раскладка —
как у php-fpm в Debian: основной файл задаёт общую основу и не правится, а фрагменты `conf.d/*.toml`
переопределяют то, что нужно поменять:

```toml
# фрагмент основного файла: включить фрагменты conf.d
include = ["conf.d/*.toml"]
```

```toml
# conf.d/listeners.toml — слушатели вместо слушателей основного файла
[[listener]]
address = "10.0.0.5:8010"
routes  = ["sub"]

[[listener]]
address = "127.0.0.1:9010"
routes  = ["pub", "rest"]

[log]
level = "warn"
```

- **Порядок слоёв.** Умолчания схемы → пресет `server.mode` (только драйверы, которых не назвал ни
  один файл) → основной файл → фрагменты в порядке `include` → переменные `BSPUSH_*` (§6) →
  наследование лимитов арендатора → валидация. Более поздний слой сильнее раннего.
- **Слияние.** Таблицы — и подтаблицы, и встроенные (`{ … }`) — сливаются по ключам: фрагмент
  называет только то, что меняет. Скаляр и любой массив — `trusted_proxies`, `routes`, массив таблиц
  `[[listener]]` — из более позднего файла заменяет прежнее значение целиком, пустой массив тоже:
  слушатели фрагмента заменяют всех слушателей основного файла, а не дописываются к ним и не
  сливаются с ними по номеру.
- **Только в основном файле** — `include` и `[[tenant]]`: во фрагменте это отказ с именем фрагмента.
  Порядок слоёв задаёт один список, а массив `[[tenant]]` фрагмента заменил бы арендаторов основного
  файла целиком.
- **Шаблоны.** `include` — список путей; подстановка (`*`, `?`, `[…]`, синтаксис `path.Match`) —
  только в имени файла, каталог пишется буквально. Шаблоны применяются по порядку списка, файлы
  одного шаблона — по возрастанию имени, побайтно: `10-a.toml` раньше `2-b.toml`. Берутся только
  обычные файлы, симлинк разыменовывается; имена, начатые с `.`, пропускаются — скрытые файлы
  редакторов слоем не становятся, а копии dpkg (`*.dpkg-old`, `*.dpkg-dist`) под `*.toml` не
  подходят.
- **Чего нет.** Нет файла, названного буквально, — отказ: его ждут. Нет каталога шаблона —
  предупреждение, а не отказ: контейнер без смонтированного каталога фрагментов обязан стартовать.
  Каталог без подходящих файлов — норма, так `conf.d/` выглядит после установки. Каталог, который не
  прочитать, совпадение с каталогом, не с обычным файлом или со ссылкой на файл, которого нет, файл,
  найденный двумя шаблонами, и основной файл в собственном `include` — отказ (§7).
- **Разбор.** Каждый файл сначала строго разбирается сам — синтаксис, неизвестные ключи, типы
  значений, — и отказ называет файл:
  `config: /etc/bsetup-pushd/conf.d/50-log.toml: неизвестные ключи в конфигурации: log.levle`.
  В слитой конфигурации ни файла, ни строки уже не найти. `include` — ключ верхнего уровня и пишется
  до первой таблицы: после `[store]` он стал бы ключом `store.include`, и разбор отверг бы его как
  неизвестный.
- **Пути.** Относительный шаблон `include` отсчитывается от каталога основного файла, а не от
  рабочего каталога; шаблон с `/` в начале — абсолютный. Каталог основного файла — каталог пути,
  каким его назвал `-config` (после приведения к абсолютному), а не цели симлинка, если основной
  файл — ссылка; `..` в шаблоне сокращается по тексту пути, до обращения к файловой системе.
  Пути в значениях — `store.dsn` SQLite, `listener[].tls.*`, `log.file` — отсчитываются от рабочего
  каталога процесса, в каком бы файле они ни стояли: их пишут абсолютными.
- **Окружение** накладывается на слитую конфигурацию: `BSPUSH_LISTENER_<n>_*` адресует слушателя
  итогового массива — того, что остался после фрагментов. Сам `include` переменной не задаётся (§6).

## 1. Пример конфигурации: standalone

Один процесс, ноль внешних сервисов. Содержимое [`configs/standalone.toml`](../configs/standalone.toml):

```toml
# bsetup-pushd — пресет standalone.
#
# Один процесс, ноль внешних сервисов: история — в SQLite-файле рядом с
# бинарём, доставка между инстансами не нужна (инстанс один), присутствие —
# в памяти процесса. Подходит для одиночного портала без развёрнутой
# инфраструктуры Redis/СУБД. См. docs/architecture.md, §3.1.
#
# Запуск: bsetup-pushd serve -config standalone.toml
# Проверка без запуска на машине с пакетом, когда пресет скопирован на место
# conffile, — с окружением и пользователем юнита (ключ арендатора может жить
# в /etc/default/bsetup-pushd; docs/deployment.md §8.4):
# systemd-run --pipe --wait --quiet -p User=bsetup-pushd \
#   -p EnvironmentFile=/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml

[server]
mode = "standalone"
instance_suffix = ""
read_header_timeout = "5s"
read_body_timeout = "30s"
idle_timeout = "120s"
max_header_bytes = 65536
max_buffer_bytes = 1048576
shutdown_delay = "5s"
shutdown_timeout = "30s"

# Наружу слушает только подписка — её открывает браузер. Публикация и rest —
# на loopback: /bitrix/pub/ доверенный и не спрашивает подписи, защищает его
# только сеть (NFR-21), а nginx на этой же машине до loopback достаёт. Та же
# пара — конфигурация по умолчанию, если [[listener]] в файле не задан вовсе.
[[listener]]
address = "0.0.0.0:8080"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:9010"
routes = ["pub", "rest"]

[paths]
sub   = "/bitrix/sub/"
subws = "/bitrix/subws/"
pub   = "/bitrix/pub/"
rest  = "/bitrix/rest/"

# Алгоритм подписи арендатора без собственного algo. Ключ подписи — у
# арендатора ниже.
[security]
algo = "sha1"
trusted_proxies = []
test_key = ""

# Арендатор — портал, который обслуживает сервер. Без него сервер не стартует
# (ADR-0067); в однопортальной установке он один, и ему достаётся любой запрос.
#
# key — ключ подписи портала, обязан совпадать с pull.signature_key в
# .settings.php. Оставлен пустым намеренно: пресет — шаблон, и сервер с ним не
# стартует, пока ключ не задан здесь либо переменной BSPUSH_TENANT_DEFAULT_KEY
# (ADR-0006). Плейсхолдер вида "CHANGE-ME" здесь недопустим — он проходит
# валидацию и поднимает сервер с общеизвестным ключом, то есть ровно тот
# молчаливый отказ, против которого написан ADR-0006.
[[tenant]]
id = "default"
key = ""

[store]
driver = "sqlite"
dsn = "/var/lib/bsetup-pushd/store.db"

[bus]
driver = "local"
dsn = ""

[presence]
driver = "memory"
dsn = ""

[limits]
max_payload = 1048576
max_messages_per_request = 100
max_channels_per_request = 100
max_conn_per_channel = 100
# Места соединений подписки (WebSocket и long-polling) на процесс и на адрес
# клиента; 0 — без предела, как у оригинала (ADR-0056). Включая предел адреса
# за прокси, проверьте security.trusted_proxies: иначе адрес у всех клиентов один.
max_connections = 0
max_connections_per_addr = 0
message_ttl = "24h"
channel_ttl = "24h"
online_ttl = "120s"
# Итоговый срок жизни метки присутствия = online_ttl + online_delta = 130s:
# запас нужен потому, что метка обновляется по pong с периодом ровно online_ttl.
online_delta = "10s"
rate_limit_enabled = false
rate_limit_pub_rps = 0
rate_limit_pub_burst = 0
rate_limit_sub_rps = 0
rate_limit_sub_burst = 0

[log]
level = "info"
format = "json"

[observability]
address = "127.0.0.1:9090"
pprof_enabled = false
```

Арендатор `default` — единственный портал установки: ему достаётся любой запрос, с любыми `clientId`
и `Host` (FR-42). Без арендатора сервер не стартует ([ADR-0067](adr/0067-explicit-tenants-only.md)),
без его ключа — тоже ([ADR-0006](adr/0006-require-signing-key.md)): ключ задаёт `key` в файле или
переменная `BSPUSH_TENANT_DEFAULT_KEY` (имя — из `id` арендатора, §6).

## 2. Пример конфигурации: single

Один процесс, но инфраструктура уже развёрнута: присутствие и межинстансная шина — в Redis, история —
в SQLite-файле рядом с процессом. Промежуточный режим между `standalone` и `cluster` — пресет
рассчитан на переход к `cluster` без смены драйверов Bus и Presence: при масштабировании меняется
только `store.driver` (на `mysql`/`postgres`) и добавляются узлы за балансировщиком. Содержимое
[`configs/single.toml`](../configs/single.toml):

```toml
# bsetup-pushd — пресет single.
#
# Один процесс, но инфраструктура уже развёрнута: присутствие и межинстансная
# шина — в Redis, история — в SQLite-файле рядом с процессом (сетевая СУБД
# самой истории тут не нужна, пока инстанс один; замените store.driver на
# "mysql" или "postgres" с сетевым dsn, если история должна пережить потерю
# диска процесса). Пресет рассчитан на переход к cluster без смены драйверов
# Bus и Presence — меняется только Store и добавляются узлы. См.
# docs/architecture.md, §3.1.
#
# Запуск: bsetup-pushd serve -config single.toml
# Проверка без запуска на машине с пакетом, когда пресет скопирован на место
# conffile, — с окружением и пользователем юнита (ключ арендатора может жить
# в /etc/default/bsetup-pushd; docs/deployment.md §8.4):
# systemd-run --pipe --wait --quiet -p User=bsetup-pushd \
#   -p EnvironmentFile=/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml

[server]
mode = "single"
instance_suffix = ""
read_header_timeout = "5s"
read_body_timeout = "30s"
idle_timeout = "120s"
max_header_bytes = 65536
max_buffer_bytes = 1048576
shutdown_delay = "5s"
shutdown_timeout = "30s"

# Наружу слушает только подписка; публикация и rest — на loopback:
# /bitrix/pub/ доверенный и защищён только сетью (NFR-21). PHP-бэкенд на другой
# машине — повод поставить сюда внутренний адрес и закрыть его файрволом, а не
# открыть 0.0.0.0.
[[listener]]
address = "0.0.0.0:8080"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:9010"
routes = ["pub", "rest"]

[paths]
sub   = "/bitrix/sub/"
subws = "/bitrix/subws/"
pub   = "/bitrix/pub/"
rest  = "/bitrix/rest/"

# Алгоритм подписи арендатора без собственного algo. Ключ подписи — у
# арендатора ниже.
[security]
algo = "sha1"
trusted_proxies = []
test_key = ""

# Арендатор — портал, который обслуживает сервер. Без него сервер не стартует
# (ADR-0067); в однопортальной установке он один, и ему достаётся любой запрос.
#
# key обязан совпадать с pull.signature_key в .settings.php портала. Оставлен
# пустым намеренно: пресет — шаблон, и сервер с ним не стартует, пока ключ не
# задан здесь либо переменной BSPUSH_TENANT_DEFAULT_KEY (ADR-0006).
[[tenant]]
id = "default"
key = ""

[store]
driver = "sqlite"
dsn = "/var/lib/bsetup-pushd/store.db"

# Номер базы в адресе шины ни на что не влияет: PUBLISH и SUBSCRIBE в Redis к
# базе не привязаны вовсе. Две установки на одном инстансе Redis разъезжаются
# не базой, а именем канала — оно начинается с "bspush:".
[bus]
driver = "redis"
dsn = "redis://redis.internal:6379/0"

# А вот присутствие — это ключи, и база их разделяет по-настоящему.
[presence]
driver = "redis"
dsn = "redis://redis.internal:6379/1"

[limits]
max_payload = 1048576
max_messages_per_request = 100
max_channels_per_request = 100
max_conn_per_channel = 100
# Места соединений подписки (WebSocket и long-polling) на процесс и на адрес
# клиента; 0 — без предела, как у оригинала (ADR-0056). Включая предел адреса
# за прокси, проверьте security.trusted_proxies: иначе адрес у всех клиентов один.
max_connections = 0
max_connections_per_addr = 0
message_ttl = "24h"
channel_ttl = "24h"
online_ttl = "120s"
online_delta = "10s"
rate_limit_enabled = false
rate_limit_pub_rps = 0
rate_limit_pub_burst = 0
rate_limit_sub_rps = 0
rate_limit_sub_burst = 0

[log]
level = "info"
format = "json"
file = ""

[observability]
address = "127.0.0.1:9090"
pprof_enabled = false
pprof_allow = ["127.0.0.1/32", "::1/128"]
```

Драйвер `store.driver` в этом пресете — `sqlite`, хотя допустимы и `mysql`/`postgres` (см. §7): для
одного процесса сетевая СУБД для истории не даёт выигрыша перед локальным файлом, а Redis для Bus и
Presence уже развёрнут ради последующего перехода на `cluster`, где Store неизбежно станет сетевым.

## 3. Пример конфигурации: cluster

Несколько инстансов за балансировщиком, общее состояние в Redis и PostgreSQL. Файл — конфигурация
одного узла; на остальных узлах кластера он идентичен, кроме, возможно, адреса слушателей. Показывает
`[[tenant]]` с поарендным лимитом, `[tenants]` с БД-источником в дополнение к файлу и TLS на
слушателе. Содержимое [`configs/cluster.toml`](../configs/cluster.toml):

```toml
# bsetup-pushd — пресет cluster.
#
# Несколько инстансов за балансировщиком, общее состояние в Redis и
# PostgreSQL. Этот файл — конфигурация ОДНОГО инстанса; на остальных узлах
# кластера он идентичен (адрес слушателей может отличаться, если узел слушает
# конкретный интерфейс, а не 0.0.0.0). См. docs/architecture.md, §3.1 и §9.
#
# Запуск: bsetup-pushd serve -config cluster.toml

[server]
mode = "cluster"
instance_suffix = "" # пусто не значит "без суффикса" — случайный суффикс генерируется всегда (ADR-0019); это поле лишь добавляет к нему читаемую метку
read_header_timeout = "5s"
read_body_timeout = "30s"
idle_timeout = "120s"
max_header_bytes = 65536
max_buffer_bytes = 1048576
shutdown_delay = "5s"
shutdown_timeout = "30s"

# Публичный слушатель для подписчиков — с TLS, если узел принимает клиентов
# напрямую, без TLS-терминации на балансировщике.
[[listener]]
address = "0.0.0.0:8443"
routes = ["sub"]

[listener.tls]
cert_file = "/etc/bsetup-pushd/tls/fullchain.pem"
key_file  = "/etc/bsetup-pushd/tls/privkey.pem"

# Внутренний слушатель для PHP-бэкенда портала. Из внешней сети закрыт
# отдельно, на уровне firewall/security group — маршрут публикации
# предполагается закрытым от внешней сети (NFR-21), сам bsetup-pushd это не
# проверяет.
#
# Публикации портала (pub, rest) балансировщик направляет на ОДИН активный
# инстанс кластера, остальные — резерв (nginx: backup): порядок mid, на котором
# держится докачка long-polling, держит конвейер публикаций одного процесса, а
# два инстанса выдают mid независимо (ADR-0039, docs/deployment.md §1.3).
[[listener]]
address = "10.0.1.10:9000"
routes = ["pub", "rest"]

[paths]
sub   = "/bitrix/sub/"
subws = "/bitrix/subws/"
pub   = "/bitrix/pub/"
rest  = "/bitrix/rest/"

[security]
# Алгоритм арендатора без собственного algo; ключ подписи у каждого арендатора
# свой (ниже).
algo = "sha1"
# Адреса ваших nginx и балансировщиков, а не вся сеть: клиент из доверенной
# сети подменяет X-Forwarded-For — адрес в журнале, ключ ограничителя частоты
# и предел соединений на адрес. 10.0.0.0/8 — пример; сузьте до адресов прокси,
# например ["10.0.1.2/32", "10.0.1.3/32"] (docs/deployment.md, раздел 5).
trusted_proxies = ["10.0.0.0/8"]
test_key = ""

# Арендаторы дополнительно подгружаются из таблицы в той же PostgreSQL, что
# и Store — периодическим опросом с интервалом reload_interval.
[tenants]
source = "both"
dsn = "postgres://bsetup:secret@pg.internal:5432/bsetup_push?sslmode=require"
reload_interval = "30s"

[[tenant]]
id = "portal-a"
name = "Портал А"
# Ключ подписи — pull.signature_key портала А. В файле не хранится: его задаёт
# переменная BSPUSH_TENANT_PORTAL_A_KEY (id в верхнем регистре, «.» и «-» —
# «_»). Пустой — отказ при старте (ADR-0006): значение из примера стало бы
# общеизвестным ключом.
key = ""
algo = "sha256"
hosts = ["portal-a.example.com"]
client_id = ""
enabled = true

[tenant.limits]
max_conn_per_channel = 200

[[tenant]]
id = "portal-b"
name = "Портал Б"
key = "" # переменная BSPUSH_TENANT_PORTAL_B_KEY
algo = "sha1"
hosts = ["portal-b.example.com"]
client_id = "portal-b"
enabled = true

[store]
driver = "postgres"
dsn = "postgres://bsetup:secret@pg.internal:5432/bsetup_push?sslmode=require"

# Номер базы шину не изолирует: PUBLISH и SUBSCRIBE в Redis к базе не привязаны.
# Инстансы одной установки обязаны смотреть на один Redis — общий канал
# "bspush:bus" и есть кластер.
[bus]
driver = "redis"
dsn = "redis://redis.internal:6379/0"

# Драйвер "sql" общий для presence; диалект определяется по DSN — здесь тот
# же PostgreSQL, что и Store, но это отдельное подключение, не наследование.
[presence]
driver = "sql"
dsn = "postgres://bsetup:secret@pg.internal:5432/bsetup_push?sslmode=require"

[limits]
max_payload = 1048576
max_messages_per_request = 100
max_channels_per_request = 100
max_conn_per_channel = 100
# Места соединений подписки (WebSocket и long-polling) на процесс и на адрес
# клиента; 0 — без предела, как у оригинала (ADR-0056). Включая предел адреса
# за прокси, проверьте security.trusted_proxies: иначе адрес у всех клиентов один.
max_connections = 0
max_connections_per_addr = 0
message_ttl = "24h"
channel_ttl = "24h"
online_ttl = "120s"
# Итоговый срок жизни метки присутствия = online_ttl + online_delta = 130s:
# запас нужен потому, что метка обновляется по pong с периодом ровно online_ttl.
online_delta = "10s"
rate_limit_enabled = false
rate_limit_pub_rps = 0
rate_limit_pub_burst = 0
rate_limit_sub_rps = 0
rate_limit_sub_burst = 0

[log]
level = "info"
format = "json"

[observability]
address = "127.0.0.1:9090"
pprof_enabled = false
```

Ключей арендаторов в файле нет: их задают переменные `BSPUSH_TENANT_PORTAL_A_KEY` и
`BSPUSH_TENANT_PORTAL_B_KEY` (имя — из `id` арендатора, §6) или таблица арендаторов. Пустой ключ —
отказ при старте ([ADR-0006](adr/0006-require-signing-key.md)): значение, переписанное из примера,
было бы общеизвестным ключом.

Единственному арендатору достаётся любой запрос (FR-42); при двух и более арендатор запроса
определяется по `clientId`, иначе по `Host`: неизвестный `clientId` получает `4036`, запрос без
`clientId` с незнакомым `Host` — `4025` (FR-45). Поэтому второй портал рядом с однопортальным
`default` требует `hosts` или `client_id` и у самого `default`. `tenant.limits` — не полный список,
только переопределяемые ключи; отсутствующие наследуются из `[limits]` (см. §5, `tenant[].limits.*`).

## 4. Пресет bitrix-env (восемь слушателей)

Топология портов эталонного окружения bitrix-env — та, что поднимает `push-server-multi` с
`/etc/sysconfig/push-server-multi` (`ID_SUB=5`, `ID_PUB=1`): шесть слушателей `sub` на 8010–8015 для
подписчиков и два слушателя `pub+rest` на 9010–9011 для PHP-бэкенда портала. У оригинала это
восемь процессов Node, здесь — один процесс, `server.mode = "standalone"`: деление на восемь
слушателей — только сетевая топология, а не появление второго инстанса. Содержимое
[`configs/bitrix-env.toml`](../configs/bitrix-env.toml):

```toml
# bsetup-pushd — пресет bitrix-env.
#
# Топология портов эталонного окружения bitrix-env (push-server-multi с
# /etc/sysconfig/push-server-multi: BASE_SUB=801, ID_SUB=5, BASE_PUB=901,
# ID_PUB=1): шесть sub-портов 8010–8015 для подписчиков (браузер, через nginx,
# upstream nodejs_sub) и два pub+rest-порта 9010–9011 для PHP-бэкенда
# портала (upstream nodejs_pub). У оригинала это восемь процессов Node, здесь —
# один процесс с восемью слушателями: mode = "standalone", bitrix-env
# разворачивается на одной машине без внешних зависимостей. См.
# docs/architecture.md, §3.1, FR-46.
#
# Адрес слушателей — WS_HOST оригинала: все восемь процессов Node слушают
# его (поле "hostname" их конфигов). Умолчание оригинала — 127.0.0.1, оно же
# здесь. Роль bitrix-env переписывает WS_HOST на внутренний адрес хоста
# (bx_netaddr), и nginx ходит на upstream'ы по нему — тогда адрес задаётся
# переменными BSPUSH_LISTENER_0_ADDRESS … BSPUSH_LISTENER_7_ADDRESS в
# /etc/default/bsetup-pushd: значение WS_HOST из
# /etc/sysconfig/push-server-multi с портом своего слушателя (там же
# заготовлены строки). Порядок слушателей ниже — часть этого контракта:
# 0–5 — sub 8010–8015, 6–7 — pub 9010–9011.
#
# Портал один — арендатор `default` ниже, после [security]. Его ключ подписи
# в файле не хранится: его задаёт переменная окружения
# BSPUSH_TENANT_DEFAULT_KEY в /etc/default/bsetup-pushd — значение
# SECURITY_KEY из /etc/sysconfig/push-server-multi, оно же
# pull.value.signature_key из .settings.php (см. docs/configuration.md, §8).
#
# Запуск: bsetup-pushd serve -config bitrix-env.toml

[server]
mode = "standalone"
instance_suffix = ""
read_header_timeout = "5s"
read_body_timeout = "30s"
idle_timeout = "120s"
max_header_bytes = 65536
max_buffer_bytes = 1048576
shutdown_delay = "5s"
shutdown_timeout = "30s"

[[listener]]
address = "127.0.0.1:8010"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:8011"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:8012"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:8013"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:8014"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:8015"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:9010"
routes = ["pub", "rest"]

[[listener]]
address = "127.0.0.1:9011"
routes = ["pub", "rest"]

[paths]
sub   = "/bitrix/sub/"
subws = "/bitrix/subws/"
pub   = "/bitrix/pub/"
rest  = "/bitrix/rest/"

[security]
algo = "sha1"
trusted_proxies = ["127.0.0.1/32"]
test_key = ""

[[tenant]]
id = "default"
key = "" # см. BSPUSH_TENANT_DEFAULT_KEY выше — конфигурация без него не стартует

[store]
driver = "sqlite"
dsn = "/var/lib/bsetup-pushd/store.db"

[bus]
driver = "local"
dsn = ""

[presence]
driver = "memory"
dsn = ""

[limits]
max_payload = 1048576
max_messages_per_request = 100
max_channels_per_request = 100
max_conn_per_channel = 100
# Места соединений подписки (WebSocket и long-polling) на процесс и на адрес
# клиента; 0 — без предела, как у оригинала (ADR-0056). Включая предел адреса
# за прокси, проверьте security.trusted_proxies: иначе адрес у всех клиентов один.
max_connections = 0
max_connections_per_addr = 0
message_ttl = "24h"
channel_ttl = "24h"
online_ttl = "120s"
# Итоговый срок жизни метки присутствия = online_ttl + online_delta = 130s:
# запас нужен потому, что метка обновляется по pong с периодом ровно online_ttl.
online_delta = "10s"
rate_limit_enabled = false
rate_limit_pub_rps = 0
rate_limit_pub_burst = 0
rate_limit_sub_rps = 0
rate_limit_sub_burst = 0

[log]
level = "info"
format = "json"

[observability]
address = "127.0.0.1:9090"
pprof_enabled = false
```

Шесть `sub`-слушателей равнозначны — обслуживают один и тот же набор маршрутов (`paths.sub` и
`paths.subws`), а разнесение по портам 8010–8015 нужно nginx bitrix-env (upstream `nodejs_sub`), не
процессу.

Адрес всех восьми слушателей — `WS_HOST` оригинала: все процессы Node слушают его (поле `hostname`
их конфигов). Умолчание оригинала — `127.0.0.1`, оно же в пресете. Роль bitrix-env переписывает
`WS_HOST` на внутренний адрес хоста, и nginx ходит на upstream'ы `nodejs_sub` и `nodejs_pub` по нему;
тогда адрес задают переменные `BSPUSH_LISTENER_0_ADDRESS` … `BSPUSH_LISTENER_7_ADDRESS` — значение
`WS_HOST` из `/etc/sysconfig/push-server-multi` с портом своего слушателя. Строки заготовлены
закомментированными в `/etc/default/bsetup-pushd`; индекс — номер слушателя в пресете: 0–5 — `sub`
8010–8015, 6–7 — `pub` 9010–9011, поэтому порядок `[[listener]]` в пресете — часть контракта.
Внутренний адрес — не wildcard: доверенный `pub` на нём открыт только внутренней сети
(NFR-21); `0.0.0.0` вместо него валидатор примет, но предупредит. Если nginx стоит на другом хосте,
его адрес добавляют в `security.trusted_proxies`, иначе в журнале и ограничителе частоты будет адрес
nginx, а не клиента.

Конфигурация для локальной разработки — [`configs/dev.toml`](../configs/dev.toml), тот же
`standalone`, но с `log.format = "text"`, `observability.pprof_enabled = true`, ключом арендатора
`default` в файле вместо переменной окружения и SQLite-файлом в `./data` относительно рабочей
директории. Её запускает `make run`; в пакет и образ она не входит — ключ в ней общеизвестен.

Поставляемые конфигурации по умолчанию — не пресеты, а короткие файлы поверх умолчаний режима
`standalone`: conffile пакета [`build/package/config/config.toml`](../build/package/config/config.toml)
(только арендатор `default` с пустым ключом и путь к базе) и конфигурация образа
[`build/package/config/docker.toml`](../build/package/config/docker.toml) — то же, но слушатель
`pub`, `rest` на `0.0.0.0:9010`: loopback контейнера снаружи недоступен, а маршрут закрывает
публикация порта на `127.0.0.1` хоста (`deployment.md` §3, NFR-21). Адреса слушателей образ задаёт
этим файлом, а не переменными `BSPUSH_LISTENER_<n>_ADDRESS`: переменная адресует слушатель по
индексу и переписала бы чужой слушатель смонтированного конфига. Единственная переменная образа —
`BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090`: она называет ключ, а не индекс.

## 5. Полный перечень ключей

### Верхний уровень

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `include` | список строк (шаблоны путей) | `[]` | нет | фрагменты, которые накладываются на основной файл по порядку списка, файлы одного шаблона — по возрастанию имени; только в основном файле и до первой таблицы — иначе это ключ таблицы, например `store.include`, и отказ «неизвестные ключи»; относительный путь — от каталога основного файла; подстановка — только в имени файла. Правила слияния и отказы — [«Файлы конфигурации»](#файлы-конфигурации) |

### `[server]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `server.mode` | строка: `standalone`\|`single`\|`cluster` | `"standalone"` | `BSPUSH_SERVER_MODE` | пресет драйверов store/bus/presence; точечно заданный драйвер имеет приоритет над пресетом |
| `server.instance_suffix` | строка | `""` | `BSPUSH_SERVER_INSTANCE_SUFFIX` | читаемая метка, добавляемая к `hostname+pid` при формировании uid процесса, который виден в записи журнала «процесс запущен» и, на общем реестре процессов, в `inspect -processes`; пусто не отключает суффикс — случайный либо производный от момента запуска суффикс генерируется всегда (`ADR-0019`). Латинские буквы, цифры, `.`, `_` и `-`, не длиннее 32 символов: uid ложится в ключи Redis и строку таблицы процессов |
| `server.read_header_timeout` | duration | `"5s"` | `BSPUSH_SERVER_READ_HEADER_TIMEOUT` | `http.Server.ReadHeaderTimeout` на каждом слушателе, служебном тоже |
| `server.idle_timeout` | duration | `"120s"` | `BSPUSH_SERVER_IDLE_TIMEOUT` | `http.Server.IdleTimeout` на каждом слушателе, служебном тоже: соединение, простоявшее столько после ответа, закрывается |
| `server.max_header_bytes` | целое (байты) | `65536` | `BSPUSH_SERVER_MAX_HEADER_BYTES` | `http.Server.MaxHeaderBytes` на каждом слушателе, служебном тоже: предел строки запроса вместе с заголовками (`net/http` принимает сверх него ещё до 4 КиБ запаса буфера); больше — `431`, как у Node. Число строк заголовков на `[[listener]]` решает только этот предел, на служебном слушателе — ещё и умолчание `net/http`: не больше 500 строк. 64 КиБ — вчетверо больше умолчания Node (16 КиБ), и браузерный клиент с портала укладывается в него с большим запасом; предел держит цену разбора `CHANNEL_ID`, query и `Sec-WebSocket-Protocol`, которую клиент заставляет платить до проверки подписи. Подписка длиннее нескольких сотен подписанных каналов (поднятый `max_channels_per_request`) требует поднять и его ([ADR-0061](adr/0061-header-limit-64k.md)) |
| `server.read_body_timeout` | duration | `"30s"` | `BSPUSH_SERVER_READ_BODY_TIMEOUT` | срок чтения тела запроса — публикации `POST /pub/` и команд `POST /rest/` — от конца заголовков; тело, не дочитанное в срок, — ответ `408` и закрытие соединения. Тот же срок ограничивает тело, которого обработчик не читает (отказ, ясный до тела, `404`, отказ апгрейду до `101`): его перед ответом дочитывает `net/http`, и недосланное в срок закрывает соединение после ответа. `http.Server.ReadTimeout` для этого не годится: он обрывал бы и долгие опросы, и WebSocket |
| `server.max_buffer_bytes` | целое (байты) | `1048576` | `BSPUSH_SERVER_MAX_BUFFER_BYTES` | предел буфера писателя одного соединения: сообщения в очереди, накопленные окном коалесцирования WebSocket и кадр в записи. Переполнение закрывает соединение сразу — клиент переподключится и докачает по `mid` ([ADR-0005](adr/0005-slow-client.md), [ADR-0043](adr/0043-writer-buffer-in-bytes.md)); пустой буфер принимает сообщение любого размера. Цена сообщения в буфере — тело плюс 256 байт, поэтому при умолчаниях (буфер и `max_payload` — по 1 МиБ) сообщение предельного размера проходит только в пустой буфер; рядом с другими оно помещается в буфер от двух своих цен. Не меньше `limits.max_payload` и `max_payload` каждого `[[tenant]]`, не больше 1 ГиБ. Память процесса на медленных клиентах — не больше их числа, умноженного на этот предел (`deployment.md` §2.3) |
| `server.shutdown_delay` | duration | `"5s"` | `BSPUSH_SERVER_SHUTDOWN_DELAY` | пауза между рассылкой `SERVER_RESTART` и закрытием WebSocket кодом `1001` (ADR-0007). Выдерживается, только если предупреждение кому-то ушло: слушатели подписки к этому моменту закрыты, и новым подписчикам взяться неоткуда; слушатели с маршрутом `pub` в паузе принимают публикации (ADR-0042) |
| `server.shutdown_timeout` | duration | `"30s"` | `BSPUSH_SERVER_SHUTDOWN_TIMEOUT` | сколько остановка по `SIGTERM` ждёт сверх паузы: начатые запросы, WebSocket-сессии, конвейеры публикаций, фоновые циклы и закрытие драйверов — всё в общем сроке `shutdown_delay` + `shutdown_timeout`, затем выход; три последних шага при исчерпанном сроке получают ещё по 250 мс каждый, чтобы исправные драйверы закрылись и рядом с зависшим (ADR-0042). Второй `SIGTERM` во время остановки завершает процесс сразу |

### `[[listener]]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `listener[].address` | строка `host:port` | обязателен | `BSPUSH_LISTENER_<n>_ADDRESS` | адрес, на котором слушатель принимает соединения: порт — число от 0 до 65535 (0 — «любой свободный»), хост — IP-литерал, имя хоста или пусто (все адреса) |
| `listener[].routes` | список строк, подмножество `{sub,pub,rest}` | обязателен, ≥ 1 значение | `BSPUSH_LISTENER_<n>_ROUTES` | категории маршрутов на слушателе; `sub` включает оба `paths.sub` и `paths.subws` на одном адресе |
| `listener[].tls.cert_file` | строка (путь) | `""` | `BSPUSH_LISTENER_<n>_TLS_CERT_FILE` | путь к PEM-сертификату; пусто — TLS выключен |
| `listener[].tls.key_file` | строка (путь) | `""` | `BSPUSH_LISTENER_<n>_TLS_KEY_FILE` | путь к приватному ключу; обязателен, если задан `cert_file` |

Пара файлов загружается уже валидатором — `config` называет нечитаемый сертификат или сертификат не от
этого ключа, — и ещё раз при старте до открытия адресов: такая пара — отказ, а не слушатель,
отвергающий каждое соединение. Нижняя граница версии — TLS 1.2, ключа конфигурации у неё нет.

Если ни в одном файле конфигурации нет `[[listener]]`, действует умолчание — та же пара, что в §1:
подписка (`sub`) на `0.0.0.0:8080`, публикация и `rest` на `127.0.0.1:9010`. Доверенные маршруты
защищены только сетевой изоляцией (NFR-21), поэтому конфигурация, полученная не думая, их наружу не
открывает; PHP-бэкенду на другой машине — внутренний адрес под файрволом, а не `0.0.0.0`.

### `[paths]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `paths.sub` | строка | `"/bitrix/sub/"` | `BSPUSH_PATHS_SUB` | long-polling подписка; маршрутизатор сравнивает по префиксу (FR-15) |
| `paths.subws` | строка | `"/bitrix/subws/"` | `BSPUSH_PATHS_SUBWS` | WebSocket-апгрейд; маршрутизатор сравнивает точно (FR-15) |
| `paths.pub` | строка | `"/bitrix/pub/"` | `BSPUSH_PATHS_PUB` | публикация, доверенный маршрут (FR-08) |
| `paths.rest` | строка | `"/bitrix/rest/"` | `BSPUSH_PATHS_REST` | REST-команды, недоверенный маршрут (FR-08) |

Путь обязан быть каноническим — без `%`, `\`, `//` и сегментов `.`/`..`: запрос с таким путём роутер
отвергает раньше сопоставления, потому что nginx выбирает `location` по нормализованному пути, а
сервер маршрут — по сырому ([ADR-0033](adr/0033-canonical-request-target.md)).

Маршрут `sub` регистрирует оба пути сразу: и `paths.sub`, и `paths.subws` принимают long-polling
подписку на одном и том же слушателе, сравнение — по префиксу. Точное совпадение проверяется только
для WebSocket-апгрейда. В пресете bitrix-env nginx переписывает `/bitrix/sub/` в `/bitrix/subws/` — не
потому, что иначе апгрейд не пройдёт маршрутизатор `bsetup-pushd` (прошёл бы по любому из двух путей
маршрута `sub`), а чтобы long-polling и WebSocket настраивались в nginx раздельными `location`-блоками.

### `[security]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `security.algo` | строка: `sha1`\|`sha256`\|`sha384`\|`sha512` | `"sha1"` | `BSPUSH_SECURITY_ALGO` | алгоритм подписи по умолчанию — для арендатора без своего `algo`, в `[[tenant]]` и в таблице (FR-04). Ключа подписи в секции нет: он у каждого арендатора свой (`tenant[].key`, [ADR-0067](adr/0067-explicit-tenants-only.md)), и `security.key` — неизвестный ключ, отказ при старте |
| `security.trusted_proxies` | список CIDR | `[]` | `BSPUSH_SECURITY_TRUSTED_PROXIES` | сети обратных прокси, которым доверяем `X-Forwarded-For`/`X-Real-IP` при определении адреса клиента для логов, метрик и рейт-лимита (NFR-20) |
| `security.test_key` | строка | `""` | `BSPUSH_SECURITY_TEST_KEY` | аналог `debug.testConnectionKey` оригинала: альтернативный ключ, принимаемый наравне с ключом арендатора при проверке подписи (FR-05); запрос или WebSocket-соединение, чья подпись сошлась по нему, помечается диагностическим — единственный эффект пометки: подавляется запись в лог отказа по превышению `limits.max_payload` (см. §8); пусто — диагностический ключ выключен. Заданный ключ подчиняется тому же правилу, что `tenant[].key`: из одних пробелов и `CHANGE-ME…` отвергаются — этим ключом подписываются каналы любого арендатора; сверх того он не короче 32 байт (иначе отказ при старте), а заданный любой длины вызывает предупреждение — в бою его оставляют пустым ([ADR-0060](adr/0060-signing-key-length.md)) |

### `[tenants]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `tenants.source` | строка: `config`\|`sql`\|`both` | `"config"` | `BSPUSH_TENANTS_SOURCE` | откуда брать арендаторов помимо/вместо `[[tenant]]` в файле |
| `tenants.dsn` | строка | `""` | `BSPUSH_TENANTS_DSN` | строка подключения к таблице арендаторов; обязательна при `source` ∈ `{sql, both}` |
| `tenants.reload_interval` | duration | `"30s"` | `BSPUSH_TENANTS_RELOAD_INTERVAL` | период опроса таблицы арендаторов при `source` ∈ `{sql, both}`; при них — больше нуля. Он же — срок одной перезагрузки: чтение, не уложившееся в период (таблица под блокировкой `ALTER TABLE`), — отказ с записью «перезагрузка арендаторов не удалась» и счётчиком `driver_errors_total{driver="tenants",op="reload"}`; действующий снимок остаётся. Само чтение таблицы, кроме того, ограничено пятью секундами — как `op_timeout` драйверов по умолчанию (отдельного ключа у подключения к таблице нет): тот же срок действует при старте и в `inspect`, где зависшее чтение — отказ загрузки, а не вечное ожидание. Действует меньший из двух сроков |

Таблица арендаторов называется `tenants` и содержит семь колонок; при `source` ∈ `{sql, both}`
процесс приводит её к этой схеме сам (`CREATE TABLE IF NOT EXISTS`, строки не трогаются). DDL
зависит от диалекта и живёт в драйвере — ниже приведён вариант SQLite:

```sql
CREATE TABLE IF NOT EXISTS tenants (
    id        TEXT    NOT NULL PRIMARY KEY,
    name      TEXT    NOT NULL DEFAULT '',
    sign_key  TEXT    NOT NULL,
    algo      TEXT    NOT NULL DEFAULT '',
    hosts     TEXT    NOT NULL DEFAULT '',
    client_id TEXT    NOT NULL DEFAULT '',
    enabled   INTEGER NOT NULL DEFAULT 1
) STRICT;
```

Колонки повторяют секцию `[[tenant]]` (см. ниже) с двумя отличиями. Ключ подписи назван `sign_key`:
`key` — зарезервированное слово в MySQL, а имя колонки должно быть одинаковым во всех диалектах.
Список хостов лежит одной колонкой через запятую (`a.example.org, b.example.org`) — пробелы вокруг
записей срезаются, пустые пропускаются. Собственных лимитов у записи в таблице нет: арендатор из БД
наследует общую секцию `[limits]`; арендатору, которому нужны свои лимиты, место в `[[tenant]]`
конфига.

Портал из таблицы отключают `enabled = 0`, а не удалением строки: строка остаётся, данные — тоже,
а запросы портала получают `4036` с ближайшего перечитывания. Удалённая строка при `source = "both"`
и арендаторах в `[[tenant]]` даёт тот же `4036`, а таблица, опустевшая при пустом объединении
(`source = "sql"` или `"both"` без `[[tenant]]`), — отказ перечитывания: действующий набор
арендаторов остаётся до исправления таблицы ([ADR-0067](adr/0067-explicit-tenants-only.md)).

### `[[tenant]]`

Арендатор — портал, который обслуживает процесс, со своим ключом подписи. Арендаторы только явные:
при `tenants.source = "config"` без единого `[[tenant]]` сервер не стартует, а при источнике из БД
пустое объединение файла и таблицы — отказ при старте, на перечитывании — отказ перечитывания, и
действующий набор остаётся ([ADR-0067](adr/0067-explicit-tenants-only.md)). Единственному арендатору достаётся любой
запрос (FR-42) — однопортальной установке хватает `id = "default"` и ключа портала. Окружение
арендаторов не создаёт, только переопределяет объявленных в файле (§6).

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `tenant[].id` | строка | обязателен | — | идентификатор арендатора; входит в `tenant_id` в ключах хранилища и первичных ключах таблиц (FR-43). Буквы, цифры, `.`, `_` и `-`, первым — буква или цифра, не длиннее 64 символов: колонка арендатора у MySQL — `VARCHAR(190)`. Окружением не переопределяется: по `id` переменные `BSPUSH_TENANT_<ID>_*` находят арендатора, а отказы и предупреждения его называют (§6) |
| `tenant[].name` | строка | `""` | `BSPUSH_TENANT_<ID>_NAME` | человекочитаемое имя для логов и `inspect` |
| `tenant[].key` | строка | обязателен | `BSPUSH_TENANT_<ID>_KEY` | ключ HMAC этого арендатора — `pull.signature_key` его портала (§8); пустой — отказ при старте (ADR-0006). Ключ из одних пробелов и плейсхолдер `CHANGE-ME…` (в любом регистре) отвергаются; остальные байты берутся как есть, пробелы по краям не обрезаются — подпись на стороне PHP их учитывает. Ключ короче 32 байт — предупреждение, а не отказ: ключ задаёт портал, а короткий подбирается по подписи, которую получает любой пользователь портала ([ADR-0060](adr/0060-signing-key-length.md)) |
| `tenant[].algo` | строка | значение `security.algo` | `BSPUSH_TENANT_<ID>_ALGO` | алгоритм подписи этого арендатора |
| `tenant[].hosts` | список строк | `[]` | `BSPUSH_TENANT_<ID>_HOSTS` | значения заголовка `Host`, по которым запрос относится к этому арендатору (FR-41); сравниваются без учёта регистра, пустая запись — ошибка |
| `tenant[].client_id` | строка | `""` | `BSPUSH_TENANT_<ID>_CLIENT_ID` | значение query-параметра `clientId`, по которому запрос относится к этому арендатору; проверяется раньше `Host` (FR-41) |
| `tenant[].enabled` | булево | `true` | `BSPUSH_TENANT_<ID>_ENABLED` | `false` — арендатор существует в конфиге, но на входе неизвестен (`4036`), данные не удаляются |
| `tenant[].limits.*` | см. `[limits]` | наследуется из `[limits]` | `BSPUSH_TENANT_<ID>_LIMITS_*` | поарендное переопределение ключа `[limits]` (FR-44), кроме `channel_ttl`, `online_ttl` и `online_delta`: их читают драйверы хранилища и присутствия — один срок на процесс, — и поарендное значение отвергается. Наследуется итоговая общая секция — уже с переменными `BSPUSH_LIMITS_*`; переменная арендатора сильнее его значения в файле. Выключить ограничитель частоты одному арендатору при общем включённом нельзя (`rate_limit_enabled = false` отвергается) — снять с него ограничение можно его порогами. `message_ttl` арендатор может только понизить: хранилище держит историю не дольше общего `limits.message_ttl`, и больший срок арендатора отвергается |

### `[store]`, `[bus]`, `[presence]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `store.driver` | строка: `memory`\|`sqlite`\|`redis`\|`mysql`\|`postgres` | `"sqlite"` | `BSPUSH_STORE_DRIVER` | драйвер порта Store |
| `store.dsn` | строка | `""` | `BSPUSH_STORE_DSN` | строка подключения; формат зависит от `driver`, см. таблицу ниже |
| `bus.driver` | строка: `local`\|`redis` | `"local"` | `BSPUSH_BUS_DRIVER` | драйвер порта Bus |
| `bus.dsn` | строка | `""` | `BSPUSH_BUS_DSN` | строка подключения; не используется при `driver = "local"` |
| `presence.driver` | строка: `memory`\|`redis`\|`sql` | `"memory"` | `BSPUSH_PRESENCE_DRIVER` | драйвер порта Presence |
| `presence.dsn` | строка | `""` | `BSPUSH_PRESENCE_DSN` | строка подключения; при `driver = "sql"` диалект СУБД определяется по DSN |
| `store.op_timeout`, `bus.op_timeout`, `presence.op_timeout` | duration | `"5s"` | `BSPUSH_STORE_OP_TIMEOUT` и т. д. | срок одной операции порта: выдачи `mid`, записи, чтения истории, отметки присутствия, публикации на шину, подписки на шину — от подключения до подтверждения — и ответа на её пинг. Зависший сервис даёт отказ за этот срок, а не держит публикацию без срока. Больше нуля. Драйверы `memory` и `local` ключ не читают |
| `store.max_open_conns`, `bus.max_open_conns`, `presence.max_open_conns` | целое | `32` | `BSPUSH_STORE_MAX_OPEN_CONNS` и т. д. | предел соединений процесса с сервисом порта; операции сверх предела ждут свободного соединения в пределах своего `op_timeout`. У `redis` задаёт и размер пула (параметр `pool_size` в адресе перекрывается), у `sqlite` — пул соединений с файлом. Больше нуля |

Формат `dsn` по драйверу:

| Драйвер | Формат `dsn` | Пример |
|---|---|---|
| `memory` (Store, Presence) | не используется | — |
| `local` (Bus) | не используется | — |
| `sqlite` (Store) | путь к файлу (`modernc.org/sqlite`) | `/var/lib/bsetup-pushd/store.db` |
| `redis` (Store, Bus, Presence) | Redis URL | `redis://user:pass@host:6379/0` |
| `mysql` (Store) | DSN `go-sql-driver/mysql` | `user:pass@tcp(host:3306)/dbname?parseTime=true` |
| `postgres` (Store) | DSN `pgx` (через `pgx/v5/stdlib`) | `postgres://user:pass@host:5432/dbname?sslmode=require` |
| `sql` (только Presence; так же — `tenants.dsn`) | как `mysql`/`postgres`/`sqlite` — диалект по DSN, схема в любом регистре: `postgres://` или `postgresql://` → PostgreSQL, `mysql://`, вид `user:pass@tcp(...)` или `user:pass@unix(...)` → MySQL, иначе — путь к файлу SQLite; форма ключ=значение libpq не узнаётся — отказ (§7) | `postgres://user:pass@host:5432/dbname` |

Схема адреса (`postgres://`, `postgresql://`, `mysql://`, `redis://`, `rediss://`) регистра не
различает, как и положено по RFC 3986 §3.1: `Postgres://` — тот же адрес PostgreSQL, драйвер
приводит схему к строчной. Диалект `sql` и базы арендаторов (`tenants.dsn`) узнаётся так же —
`postgres://` и `postgresql://` → PostgreSQL, `mysql://`, `user:pass@tcp(...)` или
`user:pass@unix(...)` → MySQL, иначе — путь к файлу SQLite. Строка подключения к СУБД там, где её
открыл бы SQLite, — отказ при старте (§7), а не каталоги и файл с паролем в имени: адрес с другой
схемой (кроме `file:`), форма ключ=значение libpq, нотация go-sql-driver при `store.driver = "sqlite"`
(в том числе при `store.driver`, не заданном в режиме `standalone`) и строка, начатая учётными данными
`пользователь:пароль@`. Путь с `@` в имени каталога (`/data/user@host/s.db`) — по-прежнему путь.

Номер базы в адресе `redis` разделяет **ключи**, но не публикации: команды `PUBLISH` и `SUBSCRIBE` в
Redis к базе не привязаны вовсе, поэтому шина двух установок на одном инстансе Redis разъезжается не
базой, а именем канала — оно начинается с `bspush:` и в конфигурации пока не задаётся. Практическое
следствие: инстансы одной установки обязаны смотреть на один Redis, а разные установки, вынужденные
делить инстанс, изолируются отдельным Redis, а не разными номерами баз.

Драйвер `redis` подключается к одному узлу: Sentinel и Redis Cluster он не поддерживает. Адрес
разбирает go-redis, а `config` проверяет в нём только границу пароля (§7), поэтому
`redis+sentinel://…` и путь к сокету без схемы проходят `config`, но драйвер отвергает их на
старте — «адрес redis не разобран: redis: invalid URL scheme»; сокет Unix записывается адресом
`unix:///run/redis/redis.sock`. Список узлов через запятую (`redis://a,b`) не отвергается и на
старте: go-redis принимает `a,b` за имя хоста, и процесс стартует с записью «… недоступно при
старте» (`architecture.md` §9), а связи не получит никогда.

Схему своих таблиц драйверы заводят сами при старте и ведут её версию в таблице `schema_version`
— строка на группу таблиц ([ADR-0034](adr/0034-schema-version-and-migrations.md)):
`store.driver` ∈ `{sqlite, mysql, postgres}` — `counters`, `messages`, `channel_index` (у MySQL и
PostgreSQL ещё `channel_activity` — реестр последней записи в канал для сборщика мусора);
`presence.driver = "sql"` — `presence_marks` и `presence_processes`; источник арендаторов в БД —
`tenants`. Версия совпала — старт обходится одним `SELECT` и не исполняет ни одного DDL, поэтому
работающему процессу хватает прав `SELECT`, `INSERT`, `UPDATE`, `DELETE`; права на DDL нужны
только первому старту на пустой базе и старту версии с новой схемой (`deployment.md` §2.4). Не
совпала — миграция идёт под блокировкой (`GET_LOCK` у MySQL, `pg_advisory_xact_lock` у
PostgreSQL, транзакция с блокировкой записи у SQLite), и одновременный первый старт нескольких
процессов заводит схему ровно один раз. Схема новее, чем знает программа, — отказ при старте. Имена
неквалифицированные, поэтому база (или схема PostgreSQL) под `bsetup-pushd` отводится отдельная — та
же, что и под таблицу `tenants`. MySQL нужен 8.0.19 или новее (в том числе Percona Server 8.0):
текстовые колонки сравниваются по `utf8mb4_0900_bin` — по байтам и без дополнения пробелами, иначе
арендаторы `Portal` и `portal` делили бы историю, — а партия публикаций пишет реестр активности
каналов с псевдонимом новой строки (`INSERT … AS new`, [ADR-0040](adr/0040-batch-commit.md)). Драйвер `redis` держит историю в ключах с тем же префиксом
`bspush:`, что и шина с присутствием, и рядом с данными ведёт два служебных множества сборщика
мусора — `bspush:gc:msg` и `bspush:gc:idx` ([ADR-0025](adr/0025-expiry-in-shared-stores.md)).
Префикс в конфигурации не задаётся, и две установки на одной базе Redis делят эти множества:
сборщик мусора каждой чистит их по своим `limits.channel_ttl` и `limits.message_ttl`, и установка с
меньшими сроками стирает историю другой; с одинаковыми идентификаторами арендаторов (у однопортальных
установок из пресетов это `default`) у них общие ещё и счётчик `mid` и сама история. Разные установки
разводятся отдельным инстансом Redis — как и шина, см. выше.

Драйвер `sqlite` создаёт каталог файла базы при открытии — в пресете `standalone` базу заводить
больше некому; так открывает базу `serve`, а `inspect` только читает: базы, которой нет, он не
заводит, схему не мигрирует и рядом с файлом ничего не оставляет
([ADR-0041](adr/0041-inspect-opens-stores-read-only.md)) — и дополняет строку подключения параметрами, без которых SQLite ведёт себя неверно
под нагрузкой: `journal_mode(WAL)`, `busy_timeout`, `synchronous(NORMAL)` и `_txlock=immediate`.
`busy_timeout` по умолчанию равен `store.op_timeout` (5000 мс при умолчаниях): ожидание чужой
блокировки файла идёт внутри SQLite, и срок операции, меньший `busy_timeout`, не действовал бы.
`journal_size_limit(67108864)` обрезает журнал WAL после контрольной точки до 64 МиБ. При старте
хранилище пробует записать в файл и, пока файл не больше 64 МиБ, проверяет его `quick_check`: файл
только для чтения или повреждённый — отказ при старте. Параметр `_quick_check` — наш, драйверу
SQLite он не передаётся: `1` — проверять файл любого размера, `0` — не проверять вовсе.
Заданное оператором значение любого из них не переопределяется: `dsn` вида
`/var/lib/bsetup-pushd/store.db?_pragma=journal_mode(DELETE)` оставит выбранный режим журнала. Базы
в памяти (`:memory:`) не поддерживаются — каждое соединение пула получило бы собственную пустую
базу. Файл пишет один процесс: запись в один файл SQLite из нескольких процессов не поддерживается.
Порядок партий держит сама транзакция — выдача `mid` и запись идут в ней вместе
([ADR-0040](adr/0040-batch-commit.md)), — а очередь записи процесса делает ожидание честным:
пишущие проходят по одному в порядке прихода. Между процессами очереди нет, её заменяет опрос
блокировки файла (`busy_timeout`), и пишущий другого процесса может прождать весь `busy_timeout` и
получить отказ «база занята».

Сетевые драйверы так же дополняют строку подключения сроками, если оператор не задал своих.
`mysql`: `timeout` — по `op_timeout`, `readTimeout` и `writeTimeout` — 30 секунд (страховка от
соединения, брошенного сервером без FIN; порция сборщика мусора и шаг миграции законно идут дольше
срока операции), а серверная переменная `innodb_lock_wait_timeout` — на пятую часть короче
`op_timeout` в целых секундах, не меньше одной.
`postgres`: `connect_timeout` — по `op_timeout`, `lock_timeout` — на пятую часть короче. Ожидание
заблокированной строки обрывает сама СУБД раньше, чем срок операции у процесса: соединение
остаётся в пуле, а серверный поток не переживает своего клиента — иначе MySQL держал бы его до 50
секунд, и следующая публикация открывала бы соединение поверх висящего. У MySQL отмены запроса нет,
поэтому операция, начатая в последней пятой части своего срока и отменённая им, оставляет серверный
поток ждать ещё до `innodb_lock_wait_timeout`: в пике на сервере бывает до двух `max_open_conns`
соединений процесса (`deployment.md` §2.4). Кроме сроков, `postgres` получает уровень изоляции
сессии `default_transaction_isolation` — `read committed`, если строка подключения не задаёт своего,
какой бы ни стоял по умолчанию у сервера, базы или роли: выдача `mid` держит порядок строкой
счётчика под блокировкой, и при `repeatable read` или `serializable` партии нескольких процессов
одного арендатора отказывали бы ошибкой сериализации (`40001`). `redis`: сроки чтения и записи —
`read_timeout`/`write_timeout` из адреса, а без них — не короче `op_timeout` (умолчание go-redis —
5 секунд); срок всей операции задаёт `op_timeout`, и в его пределах go-redis повторяет команды —
кроме скрипта партии, который исполняется одной попыткой
([ADR-0059](adr/0059-commit-script-without-library-retry.md)).

### `[limits]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `limits.max_payload` | целое (байты) | `1048576` | `BSPUSH_LIMITS_MAX_PAYLOAD` | тело запроса больше — `413` (FR-20). Потолок — 16 МиБ (16777216): тело запроса становится сообщением, а сообщение — строкой хранилища, и больше этого при настройках СУБД по умолчанию принимают не все драйверы |
| `limits.max_messages_per_request` | целое | `100` | `BSPUSH_LIMITS_MAX_MESSAGES_PER_REQUEST` | превышение — `4016`; лимит на `RequestBatch` целиком, не на отдельный `Request` (FR-34, ADR-0032) |
| `limits.max_channels_per_request` | целое | `100` | `BSPUSH_LIMITS_MAX_CHANNELS_PER_REQUEST` | превышение — `4018`; лимит на каждый список каналов — получателей одного сообщения, каналы одного `channelStats`, `CHANNEL_ID` текстового `/pub/` и `CHANNEL_ID` подписки (long-polling и WebSocket, по элементам вместе с повторами); сумма каналов батча — не больше произведения двух пределов (FR-34, ADR-0032, ADR-0037). Потолок — 1000: подписка такой длины ещё помещается в один запрос отметки присутствия у SQL-драйверов |
| `limits.max_conn_per_channel` | целое | `100` | `BSPUSH_LIMITS_MAX_CONN_PER_CHANNEL` | превышение закрывает самую старую связь канала; проверяется только для каналов с публичной частью (FR-35) |
| `limits.max_connections` | целое | `0` | `BSPUSH_LIMITS_MAX_CONNECTIONS` | мест одновременных соединений подписки (WebSocket и long-polling) на процесс; `0` — без предела, как у оригинала. Сверх предела — `4029` → HTTP `429`, у WebSocket — до апгрейда; публикации и `/rest/` мест не занимают, long-polling занимает место, пока запрос ждёт. Задаётся только общей секцией: в `tenant[].limits` — отказ при старте (`ADR-0056`) |
| `limits.max_connections_per_addr` | целое | `0` | `BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR` | мест на адрес клиента — тот же адрес, что у ограничителя частоты: из `X-Forwarded-For` доверенного прокси (`security.trusted_proxies`), иначе адрес соединения; IPv4 — адрес целиком, IPv6 — его сеть `/64` ([ADR-0058](adr/0058-websocket-frames-under-rate-limit.md), «Ключ клиента»); `0` — без предела. За прокси без `trusted_proxies` адрес у всех клиентов один — адрес прокси, и предел адреса становится пределом всего портала: о пределе адреса при пустом `trusted_proxies` валидатор предупреждает (§7); за NAT его делят все пользователи сети, у IPv6 — все хосты одной подсети `/64`. Не меньше `max_connections` — предупреждение: такой предел не действует (`ADR-0056`) |
| `limits.message_ttl` | duration | `"24h"` | `BSPUSH_LIMITS_MESSAGE_TTL` | верхняя граница `expiry` сообщения (FR-29)¹ |
| `limits.channel_ttl` | duration | `"24h"` | `BSPUSH_LIMITS_CHANNEL_TTL` | TTL индекса канала в Store; продлевается активностью, переписка не обрывает историю целиком (`ADR-0008`) — горизонт, который вычищает фоновый сборщик мусора, отдельно задаёт `message_ttl` |
| `limits.online_ttl` | duration | `"120s"` | `BSPUSH_LIMITS_ONLINE_TTL` | TTL метки присутствия в Presence²; итоговый TTL записи — сумма с `online_delta` |
| `limits.online_delta` | duration | `"10s"` | `BSPUSH_LIMITS_ONLINE_DELTA` | добавка к `online_ttl`: итоговый TTL метки присутствия = `online_ttl + online_delta` = 130 секунд при умолчаниях, как в оригинале² |
| `limits.rate_limit_enabled` | булево | `false` | `BSPUSH_LIMITS_RATE_LIMIT_ENABLED` | включает ограничение частоты запросов на маршрутах публикации и подписки (FR-36, `ADR-0018`); запросом считается и кадр команды открытого WebSocket ([ADR-0058](adr/0058-websocket-frames-under-rate-limit.md)). Корзина — на пару (арендатор, адрес клиента); адрес — тот же, что у `max_connections_per_addr`: IPv4 целиком, IPv6 — сеть `/64` (ADR-0058, «Ключ клиента»). Отказы видны метрикой `bsetup_push_rate_limited_total{class}` и прореженной записью `warn` (`deployment.md` §8) |
| `limits.rate_limit_pub_rps` | целое | `0` | `BSPUSH_LIMITS_RATE_LIMIT_PUB_RPS` | устойчивая скорость, запросов/с на пару (арендатор, адрес клиента) для маршрута публикации (`paths.pub`, доверенный, внутренний); без эффекта при `rate_limit_enabled = false` |
| `limits.rate_limit_pub_burst` | целое | `0` | `BSPUSH_LIMITS_RATE_LIMIT_PUB_BURST` | размер всплеска token bucket для `paths.pub`; превышение — код `4029` → HTTP `429` (FR-25) |
| `limits.rate_limit_sub_rps` | целое | `0` | `BSPUSH_LIMITS_RATE_LIMIT_SUB_RPS` | устойчивая скорость для маршрутов, обращённых к браузеру (`paths.sub`/`paths.subws` и `paths.rest`), и кадров команд открытого WebSocket: корзина пары (арендатор, адрес клиента) у них одна на все пути — опросы, апгрейды, `/rest/` и кадры; без эффекта при `rate_limit_enabled = false` |
| `limits.rate_limit_sub_burst` | целое | `0` | `BSPUSH_LIMITS_RATE_LIMIT_SUB_BURST` | размер всплеска token bucket для `paths.sub`/`paths.subws`, `paths.rest` и кадров команд WebSocket; превышение — код `4029` → HTTP `429` (FR-25), у кадра — закрытие соединения кодом `4029` |

¹ Предел — ключ `[limits]`, а не `[store]`: `[store]` содержит только `driver`, `dsn`, `op_timeout` и
`max_open_conns` (см. выше), а `limits.message_ttl` арендатор может только понизить в `tenant[].limits`. Он
же — горизонт сборщика мусора истории ([ADR-0008](adr/0008-channel-ttl-and-gc.md), где ключ назван
прежним именем `storage.message_ttl`).

² Не путать с фиксированным интервалом WebSocket-ping (тоже 120 секунд, но не настраивается — см.
«Общие соглашения» выше): `online_ttl` — параметр записи в Presence, а не сам итоговый TTL; `ping` —
протокольная механика транспорта, не связанная с TTL записи присутствия вовсе.

Этой же парой задан период публикации записи процесса в реестре процессов: собственного ключа у
него нет, процесс публикует себя раз в `online_ttl`, а запись живёт `online_ttl + online_delta`, и
процесс, переставший публиковаться, исчезает из реестра не позже этого срока (FR-40). Отсюда и
точность `inspect -processes`: каналы и соединения в выводе отстают от действительности не больше
чем на `online_ttl`.

### `[log]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `log.level` | строка: `debug`\|`info`\|`warn`\|`error` | `"info"` | `BSPUSH_LOG_LEVEL` | уровень `log/slog` |
| `log.format` | строка: `text`\|`json` | `"json"` | `BSPUSH_LOG_FORMAT` | `text` — для разработки, `json` — для прод (`architecture.md`, §10) |
| `log.file` | строка (путь) | `""` | `BSPUSH_LOG_FILE` | путь файла лога; пусто — только `stdout`. На заданный путь опирается поставка с `logrotate` (см. `deployment.md`) |

### `[observability]`

| Ключ | Тип | По умолчанию | Переменная окружения | Описание |
|---|---|---|---|---|
| `observability.address` | строка `host:port` | `"127.0.0.1:9090"` | `BSPUSH_OBSERVABILITY_ADDRESS` | адрес для `/metrics`, `/healthz`, `/readyz` и (если включён) `/debug/pprof/`; отдельно от `[[listener]]`. Пустая строка означает, что служебный слушатель не поднимается вовсе; занятый адрес — отказ при старте, как и у `[[listener]]` |
| `observability.pprof_enabled` | булево | `false` | `BSPUSH_OBSERVABILITY_PPROF_ENABLED` | включает `/debug/pprof/` на `observability.address` (`architecture.md`, §10) |
| `observability.pprof_allow` | список CIDR | `["127.0.0.1/32", "::1/128"]` | `BSPUSH_OBSERVABILITY_PPROF_ALLOW` | сети, которым разрешён доступ к `/debug/pprof/`; сопоставление по сети, а не подстроке (`ADR-0015`) — без этого списка `pprof_enabled = true` открывает дампы кучи и стеков любому, кто достучится до `observability.address`. Сверяется фактический пир соединения, а не `X-Forwarded-For`: заголовок проставляет тот, кто уже дозвонился |

Ответы служебного слушателя: `/healthz` — `200`, пока процесс жив; `/readyz` — `200` или `503` и
тело со строкой на порт (`store: ok`), где неготовым узел делает только недоступное хранилище
([ADR-0027](adr/0027-readiness-follows-store.md)); адрес вне `pprof_allow` получает `403`, а
выключенный `pprof` — `404`: разница отвечает эксплуатанту, какую половину конфигурации чинить.

## 6. Переменные окружения

**Вывод имени.** `BSPUSH_` + путь ключа в верхнем регистре, где каждая точка (переход к вложенной
таблице) заменяется на `_`; сегменты пути, уже написанные через `_` (snake_case), подчёркивание
сохраняют как есть. Элемент `[[listener]]` адресуется числовым индексом на месте имени массива,
считая от 0 в порядке объявления в файле. Арендатор `[[tenant]]` адресуется своим `id`:
`BSPUSH_TENANT_<ID>_<КЛЮЧ>`, где `<ID>` — `id` в верхнем регистре, а `.` и `-` в нём заменены на `_`
([ADR-0066](adr/0066-tenant-addressed-by-id.md)).

| Путь ключа | Переменная окружения |
|---|---|
| `server.mode` | `BSPUSH_SERVER_MODE` |
| `store.driver` | `BSPUSH_STORE_DRIVER` |
| `limits.max_payload` | `BSPUSH_LIMITS_MAX_PAYLOAD` |
| `listener[0].address` | `BSPUSH_LISTENER_0_ADDRESS` |
| `listener[2].tls.cert_file` | `BSPUSH_LISTENER_2_TLS_CERT_FILE` |
| `tenant[].key` при `id = "default"` | `BSPUSH_TENANT_DEFAULT_KEY` |
| `tenant[].key` при `id = "portal-a"` | `BSPUSH_TENANT_PORTAL_A_KEY` |
| `tenant[].limits.max_payload` при `id = "shop.example.ru"` | `BSPUSH_TENANT_SHOP_EXAMPLE_RU_LIMITS_MAX_PAYLOAD` |

Списки-скаляры (`routes`, `hosts`, `trusted_proxies`) в переменной — строка со значениями через
запятую без пробелов: `BSPUSH_LISTENER_0_ROUTES=sub,pub,rest`.

Через переменные окружения переопределяются только уже объявленные в файлах элементы: слушатели — по
индексу, арендаторы — по `id`. Добавить или убрать элемент массива через env нельзя — количество
слушателей и арендаторов определяют файлы. Индекс слушателя — номер в итоговом массиве, после
фрагментов `include`: `[[listener]]` фрагмента заменяет массив основного файла целиком, и
`BSPUSH_LISTENER_0_*` адресует первого слушателя фрагмента. Слушатели по умолчанию (§5,
`[[listener]]`) подставляются раньше окружения, поэтому на конфигурацию без `[[listener]]` в файлах
`BSPUSH_LISTENER_0_*` и `BSPUSH_LISTENER_1_*` действуют так же, как на объявленные в файле.

Набор файлов задаёт только основной файл: `include` переменной не задаётся, и `BSPUSH_INCLUDE` —
переменная без ключа, о которой `config` предупреждает
([«Файлы конфигурации»](#файлы-конфигурации)).

У арендатора переопределяется любой ключ, кроме самого `id`: по нему переменная находит арендатора, и
`BSPUSH_TENANT_<ID>_ID` не действует. Порядок `[[tenant]]` в файле на имена не влияет — арендатора
добавляют, убирают и переставляют, а переменные остальных адресуют тех же арендаторов. Два
арендатора, у которых совпадает имя хотя бы одной переменной, — отказ при старте с обоими `id` и
именем переменной: так совпадают `id`, различимые только регистром, `.`, `-` и `_` (`portal-a` и
`portal_a`), и `id`, который продолжает другой именем ключа (`x` и `x_limits_rate_limit` дают общую
`BSPUSH_TENANT_X_LIMITS_RATE_LIMIT_ENABLED`). Арендатору без `id` или с негодным `id` переменных
нет. `id` с буквами вне латиницы даёт имя, которое shell и `EnvironmentFile=` systemd не принимают:
в имени переменной они допускают только латиницу, цифры и `_`, — в юните такого арендатора задают
файлом; `docker run -e` и `environment:` compose такое имя передают, и сервер его принимает.

Переменная с префиксом `BSPUSH_`, не соответствующая ни одному ключу итоговой конфигурации, —
опечатка в имени, индекс слушателя или `id` арендатора, которых в файле нет, — не действует, и
`config`, `serve` и `inspect` предупреждают о ней (старт не блокируется: окружение юнита и
контейнера общее, и чужая переменная с тем же префиксом конфигурацию неработоспособной не делает).
Предупреждение приходит и вместе с отказом конфигурации: `BSPUSH_TENANT_DEFALT_KEY` вместо
`BSPUSH_TENANT_DEFAULT_KEY` даёт отказ «арендатор "default": key: ключ подписи пуст…», и причину
видно только из него. Файл, не разобранный как TOML, своих слушателей и арендаторов не знает — тогда
переменные не сверяются.

Лимиты арендатора собираются последними: арендатор наследует итоговую общую секцию `[limits]` — уже с
переменными `BSPUSH_LIMITS_*`, — поверх неё ложатся его ключи из файла, а поверх них — переменные
`BSPUSH_TENANT_<ID>_LIMITS_*`. Ключ, которого арендатор не назвал ни в файле, ни в окружении,
наследуется всегда, в том числе из окружения.

**Приоритет**, от низшего к высшему:

1. Умолчание схемы — значения из таблиц §5.
2. Умолчание пресета `server.mode` — только для `store.driver`, `bus.driver`, `presence.driver`, и
   только если они не заданы явно ни в одном файле (`architecture.md`, §3.1).
3. Значение из основного файла.
4. Значение из фрагмента `include` — фрагменты в порядке чтения, более поздний сильнее раннего
   ([«Файлы конфигурации»](#файлы-конфигурации)).
5. Переменная `BSPUSH_<ПУТЬ>`.

Что именно разрешилось из всех слоёв, показывает `bsetup-pushd config -config <файл>`: он
печатает итоговый набор драйверов вместе с адресами подключения (пароль в них скрыт) и источник
арендаторов, не открывая ни портов, ни соединений (`deployment.md` §8.4).

## 7. Допустимые сочетания драйверов

### Сочетания по режимам

| `server.mode` | `store.driver` | `bus.driver` | `presence.driver` | Когда |
|---|---|---|---|---|
| `standalone` | `sqlite` | `local` | `memory` | низкая нагрузка, ноль внешних сервисов |
| `single` | `sqlite` \| `mysql` \| `postgres` \| `redis` | `redis` | `redis` \| `sql` | один инстанс, инфраструктура уже есть |
| `cluster` | `mysql` \| `postgres` \| `redis` | `redis` | `redis` \| `sql` | несколько инстансов |

«`sql`» в столбце `presence.driver` — реальное имя драйвера, диалект СУБД определяется по DSN
(`postgres://` или `mysql://`/`user:pass@tcp(...)` → PostgreSQL/MySQL, иначе — путь к файлу SQLite).
У `store.driver` литерала `sql` нет — там драйверы называются напрямую (`mysql`, `postgres`,
`sqlite`); в `architecture.md`, §3.1 «`sql`» в строках `single`/`cluster` для Store — обобщение
`mysql` и `postgres`, а не отдельное значение конфига.

Любой драйвер можно задать точечно поверх пресета — режим лишь подставляет умолчания для трёх ключей
драйверов, когда они не заданы явно.

### Валидатор отклоняет (жёсткая ошибка при старте)

| Условие | Причина |
|---|---|
| `server.mode = "cluster"` и `store.driver` ∈ `{sqlite, memory}` | история не реплицируется между узлами — у каждого своя |
| `server.mode = "cluster"` и `bus.driver = "local"` | публикация с одного узла не достигает подписчиков на других — нарушение FR-37 |
| `server.mode = "cluster"` и `presence.driver = "memory"` | `channelStats` и восстановление шины увидят только свой процесс, а `inspect -processes` со стороны — ни одного; некорректно при нескольких инстансах |
| массив `[[tenant]]` пуст при `tenants.source = "config"` | без арендатора нет ни одного ключа подписи, и сервер отвечал бы отказом на каждый запрос (FR-42, NFR-18, [ADR-0067](adr/0067-explicit-tenants-only.md)); отказ подсказывает объявить `[[tenant]]` с `id` и `key`. При `tenants.source` ∈ `{sql, both}` арендаторов даёт таблица: её пустоту вместе с пустым `[[tenant]]` отвергает загрузка арендаторов при старте, а на перечитывании действующий набор остаётся |
| неизвестный ключ — опечатка или ключ, которого в схеме нет, например `security.key` | неизвестный ключ не действовал бы молча; ключ подписи — только у арендатора (`tenant[].key`, [ADR-0067](adr/0067-explicit-tenants-only.md)) |
| основной файл или фрагмент `include` не разбирается как TOML, в нём неизвестный ключ или значение не того типа | каждый файл разбирается строго сам по себе, и отказ называет файл: в слитой конфигурации ни файла, ни строки уже не найти (FR-55, [ADR-0068](adr/0068-config-files.md)) |
| `include` или `[[tenant]]` во фрагменте `include` | порядок слоёв задаёт один список — `include` основного файла; массив `[[tenant]]` фрагмента заменил бы арендаторов основного файла целиком, — арендаторы объявляются в основном файле |
| шаблон `include` без подстановки, а файла по этому пути нет | файл назван буквально — его ждут, и конфигурация без него была бы не той, что задумана |
| шаблон `include` пустой, с подстановкой в каталоге (`*/a.toml`) или не разбираемый `path.Match` | каталог шаблона пишется буквально: иначе набор файлов зависел бы от каталогов, о которых оператор не думал, а об отсутствующем каталоге нельзя было бы предупредить |
| каталог шаблона `include` есть, но не читается; шаблон совпал с каталогом, не с обычным файлом или со ссылкой на файл, которого нет | сервер стартовал бы без фрагментов, которые положил оператор, и не сказал бы об этом |
| файл, найденный двумя шаблонами `include`, и основной файл в собственном `include` | слой, наложенный второй раз, менял бы порядок незаметно для читающего список |
| `store.dsn`, `bus.dsn`, `presence.dsn` или `tenants.dsn` (у драйвера, который ею пользуется), граница пароля в которой не та, что увидит драйвер: у `mysql://` и `redis://` — строка, которой не принимает разбор URL, и `@` вне учётных данных; у `postgres://` и `postgresql://` — `@` вне учётных данных и два `@` до первого `/`; схема — в любом регистре | драйвер отверг бы её при старте `serve` до своего разборщика; отказ — постоянным текстом, без строки и её фрагментов (NFR-22); символы `/ ? # @ %` в пароле записываются как `%2F %3F %23 %40 %25` |
| `security.test_key` или `[[tenant]]`.`key` из одних пробелов либо начинающийся с `CHANGE-ME` (в любом регистре) | обрезанная подстановка или плейсхолдер шаблона: сервер работал бы с общеизвестным ключом (ADR-0006); диагностическим ключом подписываются каналы любого арендатора (ADR-0028) |
| заданный `security.test_key` короче 32 байт (длина в байтах: кириллица весит вдвое) | диагностическим ключом подписываются каналы любого арендатора, а задаёт его сам эксплуатант: короткий ключ подбирается онлайн ([ADR-0060](adr/0060-signing-key-length.md)); отказ ключа не цитирует |
| `[[tenant]]` с пустым `key` | арендатор не может проверить ни одной подписи; отказ называет переменную `BSPUSH_TENANT_<ID>_KEY`, которой ключ задают вместо файла (так устроены пресеты) |
| два `[[tenant]]` с одинаковым `id` | нарушает изоляцию по `tenant_id` (FR-43) |
| два `[[tenant]]`, у которых совпадает имя хотя бы одной переменной `BSPUSH_TENANT_<ID>_*` (`portal-a` и `portal_a`; `x` и `x_limits_rate_limit`) | переменная задала бы значение обоим, и ключ одного портала стал бы ключом другого; отказ называет оба `id` и переменную (§6, [ADR-0066](adr/0066-tenant-addressed-by-id.md)) |
| `[[tenant]]`.`id` не из букв, цифр, `.`, `_`, `-`, начат не с буквы или цифры либо длиннее 64 символов | идентификатор входит в ключи Redis, первичные ключи таблиц (у MySQL — `VARCHAR(190)`) и метки метрик |
| два `[[tenant]]` с пересекающимся без учёта регистра `hosts` или одинаковым непустым `client_id` | арендатор запроса не может быть определён однозначно (FR-41): заголовок `Host` реестр сравнивает без учёта регистра |
| пустая или пробельная запись в `[[tenant]]`.`hosts` | ни один запрос под неё не подпадёт |
| все `[[tenant]]` с `enabled = false` при `tenants.source = "config"` | каждый запрос получил бы `4036`; при `sql` и `both` включённые арендаторы могут прийти из таблицы |
| `tenant[].limits.channel_ttl`, `online_ttl` или `online_delta` — в файле или переменной `BSPUSH_TENANT_<ID>_LIMITS_*` | срок читают драйверы хранилища и присутствия, один на процесс: поарендное значение не действовало бы |
| `tenant[].limits.max_connections` или `max_connections_per_addr` — в файле или переменной `BSPUSH_TENANT_<ID>_LIMITS_*` | места соединений считаются на процесс и на адрес клиента, а не на арендатора: поарендное значение не действовало бы ([ADR-0056](adr/0056-connection-limits.md)) |
| `tenant[].limits.rate_limit_enabled = false` при `limits.rate_limit_enabled = true` | ядро включает ограничитель арендатору при общем включённом всегда: значение не действовало бы; снять ограничение можно порогами арендатора |
| `tenant[].limits.message_ttl` больше `limits.message_ttl` | хранилище держит историю по общему сроку: живой подписчик видел бы `expiry` арендатора, а докачка — общий, и больший срок не действовал бы (FR-29) |
| `tenants.source` ∈ `{sql, both}` и `tenants.dsn = ""` | источник БД включён, но подключаться некуда |
| `tenants.source` ∈ `{sql, both}` и `tenants.reload_interval` не больше нуля | период опроса таблицы обязан быть положительным: цикл перечитывания с нулевым периодом невозможен |
| пустой `dsn` при драйвере, которому он необходим (`sqlite`\|`mysql`\|`postgres`\|`redis` — Store; `redis` — Bus; `redis`\|`sql` — Presence) | без строки подключения драйвер не может открыть соединение |
| `[[listener]]` с `routes = []` | слушатель не обслуживает ни одного запроса |
| `listener[].routes` содержит значение вне `{sub, pub, rest}` | опечатка, а не поддерживаемый маршрут |
| `listener[].address` или непустой `observability.address`, не разбираемый как `host:port`: порт не число от 0 до 65535, хост не IP-литерал и не имя хоста | `net.Listen` отверг бы адрес при старте, а имя службы вместо порта или хост с пробелом ушли бы в `/etc/services` и резолвер |
| два адреса из `[[listener]]` и `observability.address` на одном порту с пересекающимися хостами | конфликт биндинга при старте. Сравнение — без сети (`config` работает и там, где DNS недоступен): IP-литералы приводятся к одному виду (`::ffff:127.0.0.1` — это `127.0.0.1`), `localhost` означает `127.0.0.1` и `::1`, wildcard (`0.0.0.0`, `::`, пустой хост) пересекается с любым адресом — Go открывает на нём сокет двойного стека; прочие имена сравниваются строкой без учёта регистра, и два разных имени одного хоста поймает уже биндинг при старте явной ошибкой. Нулевой порт — исключение: `:0` означает «любой свободный», такие адреса не конфликтуют |
| маршрут, повторённый в `routes` одного слушателя | опечатка, а не второй маршрут; один маршрут на нескольких слушателях — законная топология |
| `listener[].tls` задан частично (только `cert_file` или только `key_file`) | TLS требует оба файла сразу |
| пара `listener[].tls` не загружается: файла нет, он не читается или сертификат не от этого ключа | слушатель отвергал бы каждое соединение. Проверка идёт при каждом разборе конфигурации — в `config`, `serve` и `inspect` — и читает файлы тем пользователем, которым запущена подкоманда: оператор не от root и не от пользователя сервиса получит отказ из-за ключа с правами `0600` и в `config`, и в `inspect` |
| `server.mode = "cluster"` и `presence.driver = "sql"` с путём к файлу вместо сетевого адреса | путь к файлу — это база SQLite, у каждого узла своя, и разделяемого состояния в ней нет |
| строка подключения к СУБД в `store.dsn` при `store.driver = "sqlite"` (и при драйвере, подставленном режимом), а также в `presence.dsn` при `presence.driver = "sql"` и в `tenants.dsn`, если диалект по ней не узнан: адрес со схемой, кроме `file:` (опечатка в схеме, неподдерживаемая СУБД), форма ключ=значение libpq, нотация go-sql-driver (`…@tcp(…)`, `…@unix(…)`), учётные данные `пользователь:пароль@` в начале строки | драйвер SQLite открыл бы строку как путь к файлу, и каталоги и файл на диске получили бы имена из неё вместе с паролем; отказ называет ключ и форму строки (и схему), но не строку (NFR-22); подсказка — `store.driver = "postgres"`/`"mysql"` или адрес `postgres://` |
| `server.max_buffer_bytes` меньше `limits.max_payload` или `max_payload` какого-либо `[[tenant]]`, либо больше 1 ГиБ | сообщения крупнее буфера проходили бы только в пустой буфер, по одному, и отставший хоть на одно клиент закрывался бы переполнением; правило ловит явную ошибку настройки — перепутанные единицы или забытый буфер при поднятом `max_payload` — и не гарантирует, что предельное сообщение поместится рядом с другими: для этого буфер должен вмещать две его цены (тело плюс 256 байт) ([ADR-0043](adr/0043-writer-buffer-in-bytes.md)); потолок ловит опечатку лишним нулём |
| `limits.max_payload` или `tenant[].limits.max_payload` больше 16 МиБ (16777216) | сообщение такого размера не примет хранилище: тело запроса становится строкой таблицы или значением ключа |
| `limits.max_channels_per_request` или `tenant[].limits.max_channels_per_request` больше 1000 | подписку такой длины не отметит в присутствии SQL-драйвер: отметка — один запрос с плейсхолдером на каждое значение метки, а предел плейсхолдеров у SQLite — 32 766 (ADR-0037) |
| `[[tenant]]` без `id` или с пустым `id` | идентификатор входит в ключи хранилища и первичные ключи таблиц (FR-43) — пустым он быть не может; отказ называет причину («у арендатора не задан id»), а прочие нарушения такого арендатора — «арендатор без id»: остальных отказы и предупреждения называют по `id`, а не по порядку в файле ([ADR-0066](adr/0066-tenant-addressed-by-id.md)) |
| `[[tenant]]` с `algo` вне `{sha1, sha256, sha384, sha512}` | опечатка, а не поддерживаемый алгоритм |
| `[[listener]]` с пустым `address` | слушателю негде принимать соединения |
| пустое значение любого ключа `[paths]` | HTTP-маршруты сопоставляются по префиксу, а префикс пустой строки совпадает с любым запросом — маршрут без пути молча перехватил бы весь слушатель |
| значение `[paths]`, не начинающееся со слэша | путь запроса всегда начинается со слэша, и такой маршрут недостижим |
| значение `[paths]` с `%`, `\`, `//` или сегментом `.`/`..` | роутер отвергает такой путь запроса раньше сопоставления ([ADR-0033](adr/0033-canonical-request-target.md)), и маршрут был бы недостижим |
| два ключа `[paths]` с одним значением | маршруты стали бы неразличимы для роутера |
| ноль или отрицательное значение `limits.max_payload`, `max_messages_per_request`, `max_channels_per_request`, `max_conn_per_channel` — общих или арендатора | ноль не означает «без предела»: нулевой `max_payload` выключал предел тела, остальные отвергали бы каждый запрос |
| отрицательный `limits.max_connections` или `limits.max_connections_per_addr` | без предела означает `0`, отрицательное значение — опечатка ([ADR-0056](adr/0056-connection-limits.md)) |
| `message_ttl`, `channel_ttl`, `online_ttl` меньше секунды; `online_delta` не больше нуля; отрицательный порог `rate_limit_*` | срок в протоколе считается целыми секундами, и потолок в ноль секунд не ограничивал бы ничего; нулевую добавку драйверы присутствия подменяли бы умолчанием. Ноль порога частоты — умолчание ограничителя |
| не больше нуля: `server.read_header_timeout`, `server.read_body_timeout`, `server.idle_timeout`, `server.shutdown_timeout`, `server.max_header_bytes`, `server.max_buffer_bytes`, `*.op_timeout`, `*.max_open_conns`; отрицательный `server.shutdown_delay` | нулевой срок у `net/http` значит «без срока», у драйвера — подмену умолчанием: записанное число молча не действовало бы |
| `server.instance_suffix` не из латинских букв, цифр, `.`, `_`, `-` либо длиннее 32 символов | суффикс входит в uid процесса — в запись журнала, ключи Redis и строку таблицы процессов (ADR-0019) |
| значение вне списка допустимых у `server.mode`, `store.driver`, `bus.driver`, `presence.driver`, `security.algo`, `log.level`, `log.format`, `tenants.source` | опечатка в перечислимом ключе; допустимые значения перечислены в §5 |
| запись в `security.trusted_proxies` или `observability.pprof_allow`, не разбираемая как CIDR | сопоставление идёт сетями, а не подстрокой (NFR-20, `ADR-0015`) — неразбираемая запись молча не работала бы |

Нарушения собираются все сразу и печатаются одним списком: оператор, правящий конфигурацию, должен
увидеть полный набор проблем за один запуск `bsetup-pushd config`, а не чинить их по одной. Отказы
чтения файлов — разбор файла и `include` — приходят по одному: до них конфигурацию не собрать.

### Валидатор предупреждает (сообщается через `config`/`inspect`, старт не блокируется)

| Условие | Причина |
|---|---|
| `store.driver` ∈ `{sqlite, memory}` и `bus.driver = "redis"` | история останется локальной для инстанса — межинстансная шина есть, читать историю с других узлов нечем (`architecture.md`, §3.1) |
| `server.mode = "single"` и `store.driver = "memory"` | режим предполагает постоянную инфраструктуру, а данные не переживут перезапуск процесса |
| `server.mode = "standalone"` и `bus.driver = "redis"` | внешняя шина не даёт выигрыша при одном процессе — не ошибка; задел на несколько инстансов даёт режим `single`, где шина на Redis — его умолчание и предупреждения не вызывает |
| `server.mode = "single"` и `presence.driver = "memory"` | не соответствует смыслу режима («инфраструктура уже есть»), но корректно для одного процесса |
| `limits.rate_limit_pub_rps > 0` или `limits.rate_limit_sub_rps > 0` при `limits.rate_limit_enabled = false` | значение задано, но проигнорировано, пока `rate_limit_enabled` не выставлен явно |
| `limits.max_connections_per_addr` не меньше `limits.max_connections > 0` | предел адреса не действует: один адрес и так не займёт больше мест, чем есть у процесса ([ADR-0056](adr/0056-connection-limits.md)) |
| `limits.max_connections_per_addr > 0` при пустом `security.trusted_proxies` | за обратным прокси все клиенты приходят с его адреса, и предел адреса становится пределом всего портала: включивший предел за nginx без доверенных прокси узнал бы об этом по отказам `429` пользователям ([ADR-0056](adr/0056-connection-limits.md), «Последствия»). Отказом это не сделано: на прямом слушателе без прокси доверенные сети не нужны, и там предупреждение можно не учитывать |
| `security.test_key` задан | им подписываются каналы всех арендаторов процесса ([ADR-0028](adr/0028-diagnostic-key-is-a-signing-key.md)); в бою ключ оставляют пустым ([ADR-0060](adr/0060-signing-key-length.md)) |
| `security.test_key` совпадает с ключом любого `[[tenant]]` | диагностический трафик неотличим от боевого в логах и учитывается в статистике арендатора |
| `[[tenant]]`.`key` (кроме арендаторов файла при `tenants.source = "sql"`) короче 32 байт | ключ задаёт портал, и отказать ему сервер не вправе, но короткий ключ подбирается офлайн по подписи канала, которую получает любой пользователь портала ([ADR-0060](adr/0060-signing-key-length.md)); ключи из таблицы арендаторов валидатор не видит — о них предупреждает загрузка таблицы (следующая строка) |
| ключ действующего арендатора из таблицы (`tenants.source` ∈ `{sql, both}`) короче 32 байт | то же, что для ключа `[[tenant]]` ([ADR-0060](adr/0060-signing-key-length.md)), но видно только процессу, читающему таблицу: запись `warn` «ключ арендатора из таблицы короче допустимого» (атрибут `tenant`, без значения ключа) — при первой загрузке, при смене ключа на другой короткий и когда слабый ключ вернулся; повторные чтения того же ключа не пишут. Отключённый арендатор и ключ, отвергнутый правилами ADR-0006, не предупреждают |
| слушатель с `pub` в `routes` на wildcard-адресе (`0.0.0.0`, `::`, пустой хост) | доверенный маршрут не спрашивает подписи и защищён только сетевой изоляцией (NFR-21); отказом это не сделано — в контейнере и в топологии bitrix-env слушать шире loopback законно, если порт закрыт снаружи |
| `[[tenant]]` при `tenants.source = "sql"` | арендаторы файла не читаются — только таблица; файл и таблица вместе — `both` |
| `observability.pprof_enabled = true` при пустом `observability.address` | профилировщик не поднимется: служебный слушатель не задан, и `/debug/pprof/` негде обслуживать |
| сеть `/0` (`0.0.0.0/0`, `::/0`) в `security.trusted_proxies` | доверие `X-Forwarded-For` любого клиента: адрес в журнале, ключ ограничителя частоты и предел соединений на адрес выбирает сам клиент; в списке место адресам своих прокси (`deployment.md`, раздел 5) |
| каталога шаблона `include` нет | фрагменты из него не читаются; отказом это не сделано — контейнер без смонтированного каталога фрагментов обязан стартовать ([ADR-0068](adr/0068-config-files.md)) |
| переменная окружения `BSPUSH_…`, не соответствующая ни одному ключу (§6) | опечатка, индекс слушателя или `id` арендатора, которых в файле нет: переменная не действует и арендатора не создаёт |

## 8. Соответствие настройкам pull в `.settings.php`

Модуль `pull` настраивается на уровне D7-ядра одной инсталляции Bitrix (`pull.value.*` в
`.settings.php` конкретного портала), тогда как один процесс `bsetup-pushd` обслуживает несколько
таких инсталляций (`architecture.md`, §5). Соответствие поэтому не «ключ в ключ на весь конфиг», а
«ключ `.settings.php` одного портала — атрибуты одного элемента `[[tenant]]`»: каждый портал хранит
свой `signature_key`, который переносится в `[[tenant]].key` с `hosts`, содержащим `Host` этого
портала. Перенос ручной — импорт конфигурации оригинала не делается.

| `pull.value.*` в `.settings.php` | Пример значения | Ключ `bsetup-pushd` | Комментарий |
|---|---|---|---|
| `signature_key` | секретная строка | `[[tenant]].key` этого портала — у однопортальной установки арендатора `default`, переменная `BSPUSH_TENANT_DEFAULT_KEY` | тот же секрет, байты строки как есть, без hex-декодирования (FR-04) |
| `signature_algo` | `'sha1'` | `[[tenant]].algo` (или `security.algo`) | умолчания совпадают (`sha1`) |
| `path_to_listener` | `'http://portal.example.com/bitrix/sub/'` | `paths.sub` + адрес `[[listener]]` с `sub` в `routes` | `.settings.php` хранит полный URL (схема + хост + путь); `paths.*` у `bsetup-pushd` — только путь, хост и схему даёт nginx или адрес слушателя |
| `path_to_websocket` / `path_to_websocket_secure` | `'ws://portal.example.com/bitrix/subws/'` / `'wss://...'` | `paths.subws` + адрес `[[listener]]` с `sub` в `routes` | тот же слушатель, что и `path_to_listener` — маршрут `sub` регистрирует оба пути разом (§5); `_secure` отличается только схемой, TLS даёт `[[listener]].tls` |
| `path_to_publish` | `'http://portal.example.com/bitrix/pub/'` | `paths.pub` + адрес `[[listener]]` с `pub` в `routes` | доверенный маршрут публикации, вызывается PHP-бэкендом (FR-08) |
| `path_to_publish_web` / `path_to_publish_web_secure` | `'http://portal.example.com/bitrix/rest/'` / `'https://...'` | `paths.rest` + адрес `[[listener]]` с `rest` в `routes` | REST-маршрут, обращённый к браузеру, недоверенный (FR-08) |
| `path_to_mobile_listener` / `path_to_mobile_listener_secure` | `'http://portal.example.com:8893/bitrix/sub/'` / `'https://portal.example.com:8894/bitrix/sub/'` | `paths.sub` + порты 8893/8894 nginx (`deployment.md` §5) | отдельного маршрута нет и не нужно: за портами 8893/8894 nginx — те же пути подписки, что на домене портала (`im_subscrider.conf` bitrix-env). Модуль `pull` в конфиг клиента этот адрес не отдаёт — его читает только проверка сайта (`site_checker.php:1930`), спрашивающая доступность порта снаружи. Уведомления на телефон идут не через push-сервер, а через облачный сервис Bitrix (`cloud-messaging.bitrix24.com`, `pull/default_option.php`) |
| `nginx_version` | `'4'` | — нет отдельного ключа, но подтверждает совместимость | несмотря на имя, это версия ПРОТОКОЛА модуля `pull`, а не версия nginx; `bsetup-pushd` реализует протокол v4, поэтому ожидаемое здесь значение — `'4'` |
| `nginx` | `'Y'` / `'N'` | — нет соответствия | флаг «Bitrix управляет конфигом nginx автоматически»; для топологии bitrix-env (`proxy_pass` на порты 8010–9011) этот механизм не используется |
| `nginx_command_per_hit` | `'100'` | `limits.max_channels_per_request` | сколько каналов PHP кладёт в `CHANNEL_ID` одного текстового `POST /pub/` — список получателей события режется на группы по этому числу (`CPullChannel::Send`, `pull_channel.php:570-592`); больше предела — `4018` ([ADR-0021](adr/0021-limits-on-text-publish.md)) |
| `limit_max_channels_per_request` (опция модуля) | `100` | `limits.max_channels_per_request` | получателей на одно сообщение protobuf: событие режется на сообщения по этому числу (`protobuftransport.php:243-262`) |
| `limit_max_messages_per_request` (опция модуля) | `100` | `limits.max_messages_per_request` | сообщений в одном `Request` — все события хита разом (`protobuftransport.php:304-313`); больше предела — `4016` |
| `limit_max_payload` (опция модуля) | `1048576` | `limits.max_payload` | PHP режет батч по `limit_max_payload − 200` байт; тело больше `max_payload` — `413` |

Три опции `limit_max_*` — не ключи `.settings.php`, а настройки модуля `pull` (`COption`, умолчания
— `pull/default_option.php`): по ним PHP режет публикации protobuf, а по `nginx_command_per_hit` —
текстовые. Пределы сервера обязаны быть не меньше их, иначе публикация теряется, а PHP об этом не
узнаёт. Текстовый хит получает `200` ещё до проверки ([ADR-0004](adr/0004-unconfirmed-publish.md)),
а батч protobuf проверяется до подтверждения и получает `400` с телом «`4016: …`» или «`4018: …`», —
но PHP код ответа не читает ни в одном из случаев. Отказ видит эксплуатант: запись уровня `warn`
«публикация доверенного маршрута отвергнута» с кодом, арендатором и источником (повторы по арендатору
и коду прореживаются) и счётчик `bsetup_push_publish_rejected_total{tenant,code}` (`deployment.md`
§8.1–§8.2).

`nginx` относится к эпохе, когда long-polling и WebSocket обслуживал сам nginx через
`nginx_http_push_module`, а Bitrix перегенерировал и перезагружал его конфиг. И оригинальный
Node-сервер, и `bsetup-pushd` работают как отдельный процесс за статичным `proxy_pass`-конфигом nginx —
этот ключ `.settings.php` читает только сам PHP-модуль, `bsetup-pushd` его не использует и аналога не
заводит.

`register-client` (динамическая регистрация арендатора, часть `cloudMode`) не реализуется — настройки
облачной регистрации в `.settings.php` роли не играют. `[[tenant]].client_id` в `bsetup-pushd` — не то
же самое: это статическое значение, которое оператор прописывает заранее для порталов, передающих
`?clientId=...` в запросах; для типовой инсталляции (один портал — один арендатор) он не нужен вовсе,
арендатор определяется по заголовку `Host`.

`security.test_key` соответствия в `.settings.php` не имеет — это диагностический ключ самого
`bsetup-pushd`, аналог `debug.testConnectionKey` оригинала (см. §5, `[security]`): запрос или
WebSocket-соединение, подписанное этим ключом вместо ключа арендатора, помечается диагностическим, и
для него подавляется запись в лог отказа по превышению `limits.max_payload`. Настраивается на стороне
`bsetup-pushd` независимо от портала и не привязан ни к одному `[[tenant]]`.

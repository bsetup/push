# Развёртывание и интеграция

Документ описывает установку `bsetup-pushd`, три сценария развёртывания, поставку (systemd, Docker,
DEB), интеграцию с nginx и PHP-модулем pull, порядок замены работающего оригинала, эксплуатацию,
известные ограничения (раздел 11) и образцы шести расстановок для порталов — от одной машины с одним
порталом до кластера за балансировщиком и облачного режима с прямым TLS (раздел 12). Архитектура и
границы совместимости — в
[`architecture.md`](architecture.md), проверяемые требования — в [`requirements.md`](requirements.md),
внешний контракт до байта — в `compatibility.md`. Факты об
устройстве целевой среды (bitrix-env) взяты из исследования оригинала и его окружения.

## Где взять выпуск

Выпуски публикуются на странице [GitHub Releases](https://github.com/bsetup/push/releases)
репозитория `bsetup/push` под тегом `v<версия>`, образ — в реестре `ghcr.io/bsetup/push:<версия>`
(у выпуска — ещё и `latest`). Набор выпуска один на версию и собирается из тега воспроизводимо
([ADR-0047](adr/0047-release-from-tag.md)):

| Файл | Что это |
|---|---|
| `bsetup-pushd-<версия>-linux-amd64`, `bsetup-pushd-<версия>-linux-arm64` | статический бинарь — установка руками, §2.3 |
| `bsetup-pushd_<версия>_bookworm_<арх>.deb`, `bsetup-pushd_<версия>_trixie_<арх>.deb` | пакет для Debian 12 и 13 (раздел 4); имя файла — без «`~`», версия dpkg внутри — `<версия>-1~bookworm1` |
| `bsetup-pushd-<версия>-oci.tar` | образ `linux/amd64` и `linux/arm64` архивом OCI — тот же, что в ghcr.io |
| `bsetup-pushd-<версия>-linux-<арх>.cdx.json` | SBOM CycloneDX сборки платформы |
| `THIRD_PARTY_LICENSES` | лицензии вкомпилированных модулей и стандартной библиотеки Go |
| `SHA256SUMS` | sha256 каждого файла набора |

Скачанное сверяется с `SHA256SUMS` — `--ignore-missing` пропускает строки файлов, которые не
скачивались, и «OK» нужен у каждого скачанного:

```bash
version=1.0.0 arch=amd64                   # arm64 — для ARM
base=https://github.com/bsetup/push/releases/download/v$version
curl -fLO "$base/SHA256SUMS"
curl -fLO "$base/bsetup-pushd_${version}_trixie_${arch}.deb"     # Debian 12 — bookworm
sha256sum -c --ignore-missing SHA256SUMS
```

Образ — из реестра; там, где раздел 3 называет `bsetup-pushd:local` (образ, собранный из
репозитория), подставляется он. Версию и коммит образа называют его метки
`org.opencontainers.image.version` и `…revision` (`docker inspect`):

```bash
docker pull ghcr.io/bsetup/push:1.0.0
```

Кандидаты выпуска (`v<версия>-rc.N`) на GitHub не выкладываются: это внутренняя приёмка
([development.md §10](development.md#10-артефакты-поставки)).

## 1. Три сценария развёртывания

Три режима конфига (`standalone` | `single` | `cluster`, [architecture.md §3.1](architecture.md))
дают три сценария на местности. Выбор режима не меняет ни маршруты, ни поведение, видимое клиенту, —
только состав драйверов Store/Bus/Presence.

| Сценарий | Store | Bus | Presence | Внешние сервисы | Процессов |
|---|---|---|---|---|---|
| Standalone на одной машине | sqlite | local | memory | нет | 1 |
| Один инстанс с внешней инфраструктурой | sqlite \| sql \| redis | redis | redis \| sql | Redis и/или СУБД (уже есть) | 1 |
| Кластер | redis \| sql | redis | redis \| sql | Redis и/или СУБД | N |

### 1.1. Standalone на одной машине

Ставится только сам `bsetup-pushd` — ни Redis, ни отдельная СУБД не нужны. Пресет `standalone`
хранит историю в файле sqlite, доставляет сообщения через общий для процесса `hub` (порт `Bus`
работает как `local`, то есть фактически не задействован — все слушатели процесса делят одну память),
присутствие держит в памяти.

Настраивается: `[[listener]]` — у пакета пара на loopback под nginx той же машины: подписка (`sub`)
на `127.0.0.1:8010`, публикация и `rest` (`pub`, `rest`) на `127.0.0.1:9010`, доверенный `/pub/`
наружу не открыт (раздел 5); умолчание без `[[listener]]` и пресет `standalone` слушают подписку на
`0.0.0.0:8080`; арендатор `[[tenant]]` с ключом подписи портала — в однопортальной установке один,
`default`, его файл `tenants.d/default.toml` создаёт пакет; путь к файлу sqlite; при нескольких
порталах на одном процессе — по `[[tenant]]` на портал ([architecture.md §5](architecture.md)).

Достаточно для одного портала на одной машине без внешней инфраструктуры. Планка в 10 000
одновременных WebSocket-соединений на инстанс (NFR-23) от выбора Store/Bus/Presence не зависит —
sqlite ограничивает не число соединений, а темп записи истории. Ограничения сценария: процесс не
переживает потерю машины, и масштабировать его горизонтально нельзя — `Bus=local` не видит других
инстансов, а `sqlite`-файл не шарится между хостами; два процесса, пишущих в один файл и на одной
машине, — тоже не поддерживаемая конфигурация ([configuration.md](configuration.md), §5, `[store]`).
nginx перед процессом не обязателен (слушатель поддерживает TLS напрямую), но в связке с
существующим порталом обычно уже есть общий nginx-vhost, и проще завести туда ещё несколько
`location` (раздел 5), чем городить второй TLS-терминатор.

### 1.2. Один инстанс с внешней инфраструктурой

Ставится один процесс `bsetup-pushd`; Redis и/или СУБД этим проектом не разворачиваются —
предполагается, что они уже есть (например, тот же Redis, который bitrix-env поднимает для портала).
Это типовой сценарий прямой замены оригинала: один процесс на месте восьми Node-процессов
`push-server-multi` (шесть `sub` и два `pub`), тот же Redis.

Пресет `single` фиксирует `bus.driver = "redis"` (даже при одном инстансе — задел на добавление
второго без смены конфига Bus), `store.driver` и `presence.driver` — на выбор `redis` или `sql`
(`sqlite` для Store тоже допустим, если история не должна пережить потерю Redis отдельно от
процесса). Настраивается `bus.dsn` (Redis URL) и `store.dsn`/`presence.dsn` (Redis URL либо DSN
СУБД), плюс то же, что в standalone.

Изнутри одного процесса `Bus`, строго говоря, не обязателен — рассылка идёт через общий `hub`
независимо от того, на какой из слушателей пришло соединение (`hub` процесс-широкий,
[architecture.md §3](architecture.md)). Пресет `single` включает `Bus=redis` по умолчанию не потому,
что это нужно для корректности при одном инстансе, а чтобы добавление второго инстанса позже не
требовало трогать конфиг Bus.

Достаточно, когда одного процесса хватает по нагрузке, но истории/присутствию нужна устойчивость к
рестарту процесса без диска, либо когда за данными хочет наблюдать что-то ещё, кроме самого процесса
(`inspect` с другой машины, раздел 8).

### 1.3. Кластер

Ставится N процессов `bsetup-pushd`, возможно на разных машинах, за общим Redis и/или СУБД; перед
ними — nginx с upstream-списком на все инстансы. Пресет `cluster` запрещает `sqlite` и `memory` в
`Store` — валидатор конфига отклоняет такое сочетание, поскольку история и присутствие обязаны быть
видны всем инстансам одинаково.

Настраивается на каждом инстансе: одинаковые `store.dsn`/`bus.dsn`/`presence.dsn`, свой набор
`[[listener]]` (если процессы на одной машине делят порты по ролям, как во фрагменте bitrix-env, — порты
`sub` 8010–8015 расходятся по процессам, а `pub`+`rest` слушает каждый процесс, но
публикации идут только на один из них, см. ниже); в nginx — upstream подписки на все инстансы и
upstream публикации с одним активным сервером.

**Публикации — на один инстанс.** Маршруты `pub` и `rest` держатся на одном активном инстансе, а
остальные инстансы — его резерв; подписчики (`sub`) распределяются по всем. Порядок публикаций
портала — тот, на котором держится докачка у клиентов long-polling, — `bsetup-pushd` гарантирует в
пределах процесса: там публикации арендатора исполняет один конвейер, и запись в хранилище идёт до
рассылки ([ADR-0039](adr/0039-write-before-broadcast.md)). Два инстанса, принимающие публикации
одного портала одновременно, выдают `mid` из общего счётчика независимо, и сообщение с меньшим
`mid`, разосланное соседним инстансом позже большего, клиент long-polling пропустит: его курсор уже
ушёл дальше. В nginx это `backup` у всех серверов upstream публикации, кроме одного:

```nginx
upstream push_pub_cluster {
    server 10.0.1.10:9000;
    server 10.0.1.11:9000 backup;
    server 10.0.1.12:9000 backup;
}
```

Переключение на резерв при отказе активного инстанса — короткое окно, в котором два инстанса могут
выдавать `mid` вперемешку; в это окно клиент long-polling может пропустить сообщение. Оригинал
принимает публикации кластера на всех инстансах сразу и порядка `mid` между ними не держит вовсе.
Межинстансную рассылку (шину) это требование не меняет. И на остальных инстансах докачка без
пропусков — с точностью до задержки шины: клиент long-polling, подписанный на несколько каналов и
подключённый к инстансу, который сам не публикует, может пропустить сообщение, чей конверт отстал от
выборки истории и пришёл между ответом и следующим запросом ([ADR-0039](adr/0039-write-before-broadcast.md),
I2); окно — задержка шины.

**Задержка шины.** Отправитель в шину забирает из очереди все готовые конверты и отправляет их одной
пачкой — до тысячи конвертов на круг до Redis ([ADR-0053](adr/0053-bus-publishes-batches.md)),
поэтому задержка от темпа публикаций почти не зависит: на стенде из двух инстансов (Redis 7 в
Docker на macOS, RTT около 0,4 мс) второй инстанс получал сообщения с отставанием p90 2–3 мс
и при 10 тысячах, и при 41 тысяче публикаций в секунду. Потолок — пачка на RTT, то есть пропускная
способность Redis и сети, а не их задержка; у отправителя, ждущего ответа на каждый конверт, выше
1/RTT (на том же стенде — около 2500 в секунду, на LAN с RTT 0,1–0,2 мс — 5–10 тысяч)
задержка росла до секунд, а очередь шины переполнялась. Глубина очереди шины видна метрикой
`bsetup_push_bus_queue_messages` (§8.1): устойчивый рост — шина не успевает.

**Опоздавший конверт на непубликующем инстансе.** Клиент long-polling, получивший сообщение докачкой
из истории раньше, чем до его инстанса дошёл конверт этого сообщения, получает конверт ещё раз
живьём — с `mid` не больше своего курсора: курсор откатывается, а следующий опрос повторяет уже
полученное, и pull.js отбрасывает повторы по последним `mid`. Так же поступает оригинал: сообщение с
шины он отдаёт подписчикам без сравнения с их курсором. При пачках это редкость — на том же стенде
2–6 повторов на 32 000 доставок, — а не шторм; поэтому же публикации — на один
инстанс: с одним публикующим инстансом конверт отстаёт только на задержку шины.

Достаточно, когда одного процесса не хватает по нагрузке (выше практического потолка на машину) или
нужна отказоустойчивость по машинам. Фрагмент bitrix-env с восемью портами сам по себе кластера не
требует: восемь портов на одном процессе (сценарий 1.2) — это один инстанс, и nginx вправе
распределять публикации по обоим его портам `pub` (9010, 9011): конвейер публикаций у процесса один.
Порты, разнесённые по нескольким процессам (этот сценарий), для nginx уже не одинаковы: подписки
по-прежнему распределяются по всем, а публикации — только на один активный процесс, остальные —
`backup`.

### 1.4. Порядок величин пропускной способности

Темп доставки ограничивает хранилище: каждая партия публикаций арендатора — одна операция `Store`
([ADR-0040](adr/0040-batch-commit.md)). Замеры приёмки (`test/bench/publish -c 50 -d 10s`: пятьдесят издателей по ста каналам, на каждом канале — подписчик
WebSocket; медиана пяти прогонов) — сообщений, доставленных подписчикам, в секунду:

| Хранилище | Linux, arm64 (VM Docker Desktop, 6 CPU) | macOS, arm64 (машина разработки) |
|---|---|---|
| Redis 7 | 50 000–60 000 | около 37 000 |
| SQLite (`standalone`) | 27 000–29 000 | около 33 000 |
| PostgreSQL 16 | — | около 10 000 |
| MySQL 8.4 | — | около 6 300 |

На Linux сервер, нагрузка и Redis — контейнеры одной сети в виртуальной машине Docker Desktop
(`make bench/linux`; Redis там плавает от серии к серии — медианы двух серий 48 752 и 59 761, —
SQLite — 28 674 и 27 228); на macOS сервер — процесс машины, Redis — в Docker за пробросом порта. Доставка
на другой инстанс кластера этот темп держит: шина отправляет готовые конверты пачкой, до тысячи на
круг до Redis, и на стенде из двух инстансов второй инстанс получил 41 тысячу сообщений в секунду
целиком с отставанием p90 3 мс (§1.3). Это порядок величин, а не гарантия: x86-сервер и СУБД на отдельной машине приёмкой не мерялись. Число
соединений на процесс от хранилища не зависит — его ограничивает память (§2.3).

## 2. Установка бинаря и systemd-юнит

### 2.1. Раскладка путей

| Путь | Назначение | Владелец | Права |
|---|---|---|---|
| `/usr/bin/bsetup-pushd` | статический бинарь | `root:root` | `0755` |
| `/etc/bsetup-pushd/config.toml` | основной файл — conffile пакета, который не правят: фрагменты `conf.d`, порталы `tenants.d`, пара слушателей, путь к базе | `root:bsetup-pushd` | `0640` |
| `/etc/bsetup-pushd/conf.d/` | фрагменты `*.toml` администратора — переопределения общих настроек | `root:bsetup-pushd` | `2750` |
| `/etc/bsetup-pushd/tenants.d/` | файлы порталов `*.toml` — только `[[tenant]]` с ключами подписи | `root:bsetup-pushd` | `2750` |
| `/etc/bsetup-pushd/tenants.d/default.toml` | портал `default` со случайным ключом — его создаёт установка пакета (§4) | `root:bsetup-pushd` | `0640` |
| `/etc/bsetup-pushd/tls/` | пара TLS слушателя (`fullchain.pem`, `privkey.pem`); каталога в пакете нет — его заводит администратор или хук certbot (§2.3); `purge` его не трогает (§4) | `root:bsetup-pushd`, файлы — так же | `0750`, файлы `0640` |
| `/usr/share/bsetup-pushd/examples/` | пресеты (`standalone.toml`, `single.toml`, `cluster.toml`) и образцы `conf.d/bitrix-env.toml` и `tenants.d/example.toml` для копирования; конфигурация разработки `dev.toml` с общеизвестным ключом в поставку не входит | `root:root` | `0755`, файлы `0644` |
| `/var/lib/bsetup-pushd/store.db` | файл sqlite (режимы с `store.driver = "sqlite"`); таблица арендаторов `tenants` — там же, если `tenants.dsn` указывает на этот файл | `bsetup-pushd:bsetup-pushd` | `0640` |
| `/var/lib/bsetup-pushd/store.db.<компонент>-v<версия>-<время>.bak` | копия базы, снятая перед миграцией схемы ([ADR-0072](adr/0072-sqlite-copy-before-migration.md)); лежит, пока её не удалит администратор (раздел 9) | `bsetup-pushd:bsetup-pushd` | не шире `store.db` |
| `/var/log/bsetup-pushd/` | файловые логи, только если явно включён файловый sink | `bsetup-pushd:bsetup-pushd` | `0750` |

Системный пользователь и группа называются `bsetup-pushd` — так же, как бинарь, юнит и каталоги: имя
без конечного «d» встречалось бы в тех же командах рядом с ним и читалось бы как опечатка.
Конфигурация принадлежит `root` и открыта на чтение только группе сервиса: в `tenants.d` — ключи
подписи порталов, во фрагментах `conf.d` бывают пароли строк подключения (NFR-22). Владельца и
права проставляет `postinst`, а не архив пакета — дерево `.deb` распаковывается от `root:root`,
когда группы ещё нет. Каталоги `conf.d` и `tenants.d` — `2750`: бит setgid отдаёт группе сервиса
файл, который в них создаёт `root`, и сервис его читает, а `0750` закрывает их содержимое от
остальных пользователей машины.

Переменные `BSPUSH_*` юнит читает из `/etc/default/bsetup-pushd` (`EnvironmentFile=-`): файл
необязателен, пакет его не ставит — его заводит администратор, если переменные ему нужны, с
правами `0640 root:bsetup-pushd`.

По умолчанию логи идут в stdout и уходят в journald (`journalctl -u bsetup-pushd`) — отдельный
файловый каталог не используется, пока администратор сам не включит файловый sink в конфиге.

### 2.2. Конфигурация

Раскладка — как у php-fpm в Debian ([ADR-0068](adr/0068-config-files.md),
[ADR-0073](adr/0073-package-generates-default-tenant-and-starts.md)): основной файл — как
`php-fpm.conf`, его не правят; общие настройки переопределяют фрагменты `conf.d/*.toml`, как
`conf.d/*.ini` PHP; порталы — файлы `tenants.d/*.toml`, как пулы `pool.d`
([configuration.md](configuration.md), «Файлы конфигурации»). Пакет ставит основной файл:

```toml
# /etc/bsetup-pushd/config.toml — основной файл конфигурации bsetup-pushd.
#
# Не правьте этот файл: он — conffile пакета, и нетронутым апгрейд обновляет
# его молча. Общие настройки переопределяют фрагменты conf.d/*.toml, порталы —
# файлы tenants.d/*.toml; tenants.d/default.toml со случайным ключом создала
# установка пакета. Образцы — /usr/share/bsetup-pushd/examples/conf.d/ и
# examples/tenants.d/, правила — docs/configuration.md, «Файлы конфигурации».
# Всё, что здесь не названо, — умолчания режима standalone: история в SQLite,
# ни Redis, ни СУБД не нужны.
#
# Проверка без запуска — с окружением и пользователем юнита:
# systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd \
#   -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml

include = ["conf.d/*.toml"]

# Подписка и публикация — на loopback: перед ними nginx этой же машины
# (docs/deployment.md §5). /bitrix/pub/ доверенный и не спрашивает подписи —
# закрывает его только сеть (NFR-21).
[[listener]]
address = "127.0.0.1:8010"
routes = ["sub"]

[[listener]]
address = "127.0.0.1:9010"
routes = ["pub", "rest"]

# nginx на этой машине — доверенный прокси: адрес клиента сервер берёт из его
# X-Forwarded-For.
[security]
trusted_proxies = ["127.0.0.1/32"]

[tenants]
include = ["tenants.d/*.toml"]

[store]
dsn = "/var/lib/bsetup-pushd/store.db"
```

Всё, что в нём не названо, — умолчания режима `standalone` ([configuration.md](configuration.md)
§5): история в SQLite, шина и присутствие — в памяти процесса. Слушатели — на loopback, под nginx
этой машины: подписка (`sub`) на `127.0.0.1:8010`, публикация и `rest` (`pub`, `rest`) на
`127.0.0.1:9010` — те же порты, что upstream'ы nginx §5; доверенный маршрут наружу не открыт
(раздел 5, NFR-21). Нетронутый conffile апгрейд пакета заменяет молча (§4.2), поэтому правки живут
рядом с ним:

- **Общие настройки** — фрагмент в `conf.d`, например `/etc/bsetup-pushd/conf.d/50-local.toml`:
  фрагмент называет только то, что меняет, таблицы сливаются с основным файлом по ключам, а массив
  — `[[listener]]`, `trusted_proxies` — заменяется целиком. Перезапуск — `systemctl restart
  bsetup-pushd`.
- **Порталы** — файлы `tenants.d/*.toml`: в каждом только `[[tenant]]` с явным `id`, имя файла
  любое. Портал `default` в `tenants.d/default.toml` со случайным ключом создала установка (§4).
  Новый портал, сменённый ключ или `hosts` вступают в силу по `systemctl reload bsetup-pushd`, без
  разрыва соединений (раздел 7). Образец — `/usr/share/bsetup-pushd/examples/tenants.d/example.toml`.
  Единственному порталу достаётся любой запрос — кроме чужого Basic-логина при
  `publish_auth = "basic"` и, в облачном режиме (раздел 12), чужого `clientId` (оба — `4036`);
  префикс пути `/<id>/` сверяется с ним. При двух и более браузер находит
  портал по `hosts` (домен портала) или префиксу пути `/<id>/` — `hosts` нужны каждому, и `default`
  тоже: без них подписка без префикса получит `4025`. `client_id` называет только публикацию —
  `?clientId=<client_id>` в `path_to_publish` (раздел 6). `config` и `reload` о портале без `hosts`
  предупреждают (FR-64, [configuration.md](configuration.md) §7). Тогда же у каждого, и у `default`,
  объявляется способ защиты публикации `publish_auth` — `network` или `basic`: без него `config` и
  `reload` отказывают (FR-62, [configuration.md](configuration.md) §5).
- **Переменные `BSPUSH_*`** — в `/etc/default/bsetup-pushd` (§2.1), когда значение удобнее держать
  вне файлов конфигурации.

**Типовая установка** — одна машина Debian: nginx, php-fpm, MariaDB портала и `bsetup-pushd` с
историей в SQLite (MariaDB хранилищем не поддерживается, §2.4):

1. `apt install ./bsetup-pushd_<версия>_<дистрибутив>_<арх>.deb` — пакет создаёт
   `tenants.d/default.toml` со случайным ключом, включает и запускает сервис на `127.0.0.1:8010` и
   `127.0.0.1:9010` (§4).
2. Ключ из `tenants.d/default.toml` вписывается в настройки модуля pull портала —
   `pull.signature_key` в `.settings.php` или страница настроек модуля (раздел 6); либо ключ в файле
   заменяется ключом портала и делается `systemctl reload bsetup-pushd`.
3. nginx — по разделу 5.

Основной файл при этом не правится ни разу. Чаще всего фрагментом меняют слушателей — например,
когда PHP-бэкенд портала стоит на другой машине и публикует по внутренней сети:

```toml
# conf.d/listeners.toml — PHP-бэкенд на другой машине публикует по внутренней сети
[[listener]]
address = "127.0.0.1:8010"
routes = ["sub"]

# Внутренний адрес хоста, а не 0.0.0.0: маршрут публикации доверенный и снаружи
# закрыт файрволом (раздел 5, NFR-21).
[[listener]]
address = "10.0.0.11:9010"
routes = ["pub", "rest"]
```

Слушатели фрагмента заменяют пару основного файла целиком, поэтому подписка названа здесь снова.
Проверка без запуска — `config` с окружением и пользователем юнита (§8.4): `systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd
-p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml`;
она печатает прочитанные файлы и итоговые адреса после всех слоёв приоритета. Пресеты целиком —
в `/usr/share/bsetup-pushd/examples/` и в [configuration.md](configuration.md) §1–§3: справочник
ключей для фрагмента или конфигурация для `-config` вне пакета.

`/healthz`, `/readyz` и `/metrics` обслуживаются отдельным адресом `[observability]`, а не одним из
`[[listener]]`: маршруты `sub`/`pub`/`rest` — это внешний контракт, а здоровье и метрики —
эксплуатационная надстройка ([architecture.md §10](architecture.md)). По умолчанию адрес
`127.0.0.1:9090` — loopback, наружу через nginx не пробрасывается.

### 2.3. systemd-юнит

```ini
# bsetup-pushd — юнит systemd. DEB-пакет ставит его в
# /usr/lib/systemd/system/, а не в /lib/systemd/system/: в Debian 13 /lib —
# симлинк на /usr/lib (слияние /usr, DEP17), и пакеты обязаны класть юниты в
# канонический путь под /usr. См. docs/deployment.md §2.3.
#
# Память процесса здесь не ограничена: размер зависит от машины. Предел
# задаётся дроп-ином парой MemoryMax и GOMEMLIMIT (docs/deployment.md §2.3);
# GOMEMLIMIT без MemoryMax только гоняет сборщик мусора впустую.

[Unit]
Description=bsetup-pushd — push-сервер, совместимый по внешнему интерфейсу с bx-push-server
Documentation=file:///usr/share/doc/bsetup-pushd/copyright
After=network-online.target
Wants=network-online.target
# Конфигурация, которая не стартует (нет ключа подписи), не перезапускается
# без конца: пять попыток за минуту — и юнит остаётся в failed.
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
# Процесс сообщает о готовности, когда слушатели обслуживают: systemctl start
# и перезапуск при апгрейде пакета ждут её. Пока открываются хранилище и база
# арендаторов (миграции схемы), процесс продлевает срок старта сам, и
# TimeoutStartSec остаётся умолчанием systemd (docs/deployment.md §2.3, ADR-0071).
Type=notify
User=bsetup-pushd
Group=bsetup-pushd
SyslogIdentifier=bsetup-pushd

EnvironmentFile=-/etc/default/bsetup-pushd

ExecStartPre=/usr/bin/bsetup-pushd config -config /etc/bsetup-pushd/config.toml
ExecStart=/usr/bin/bsetup-pushd serve -config /etc/bsetup-pushd/config.toml
# systemctl reload: подкоманда проверяет набор файлов со свежим окружением,
# передаёт его процессу через RuntimeDirectory и шлёт SIGHUP; арендаторы
# применяются без перезапуска (docs/deployment.md §7, ADR-0070).
ExecReload=/usr/bin/bsetup-pushd reload -config /etc/bsetup-pushd/config.toml

Restart=always
RestartSec=2
# Мягкая остановка укладывается в shutdown_delay + shutdown_timeout (5 с +
# 30 с по умолчанию, ADR-0042); срок с запасом, чтобы SIGKILL не пришёл
# посреди рассылки SERVER_RESTART. Подняли shutdown_* — поднимите и его.
TimeoutStopSec=45

LimitNOFILE=1048576

StateDirectory=bsetup-pushd
StateDirectoryMode=0750
LogsDirectory=bsetup-pushd
LogsDirectoryMode=0750
# Каталог передачи окружения от reload: в снимке ключи арендаторов.
RuntimeDirectory=bsetup-pushd
RuntimeDirectoryMode=0700
UMask=0027

# Песочница: файловая система — только чтение, кроме своих каталогов;
# привилегий, устройств, ядра и чужих процессов нет. ProcSubset=pid не задан:
# коллектор процесса Prometheus читает /proc/stat.
NoNewPrivileges=yes
CapabilityBoundingSet=
RestrictSUIDSGID=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ReadWritePaths=/var/lib/bsetup-pushd /var/log/bsetup-pushd
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RemoveIPC=yes
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
```

Файл лежит в репозитории как [`build/package/systemd/bsetup-pushd.service`](../build/package/systemd/bsetup-pushd.service)
и входит в DEB-пакет ровно в этом виде; цитата выше сверяется с ним тестом, поэтому разойтись они не
могут.

Один бинарник — один процесс — один юнит: супервизор поверх systemd не нужен, в отличие от
оригинала, где systemd лишь дёргал bash-скрипт `push-server-multi`, а тот руками разбирал `ps -ef` в
поисках PID запущенных им же процессов.
`ExecStartPre` прогоняет `config` (FR-49) до старта: неверный конфиг — это отказ юнита с
понятным логом, а не сервер, упавший на первом запросе. Ту же проверку апгрейд пакета делает новым
бинарём до перезапуска: отвергнутая конфигурация оставляет работать прежний процесс (§4.2).

**Готовность.** Юнит — `Type=notify` (NFR-31, [ADR-0071](adr/0071-readiness-without-dependency.md)):
процесс сообщает systemd о готовности, когда его слушатели обслуживают, и `systemctl start`
возвращается только тогда; процесс, который не поднялся, завершает `systemctl start` ошибкой с
отсылкой к журналу. Пока процесс открывает хранилище, шину и присутствие и загружает арендаторов —
здесь идут миграции схемы, — он продлевает срок старта каждые 20 секунд на 30 и называет шаг строкой
`Status:` в `systemctl status`: «открытие хранилища, шины и присутствия», «загрузка арендаторов». С
концом шага строка убирается, а срок продлевается ещё раз: остаток старта после долгой миграции
получает полные 30 секунд.
Поэтому `TimeoutStartSec` в юните не задан и действует умолчание systemd — 90 секунд: долгая
миграция его не исчерпает, а процесс, зависший вне этих шагов, systemd остановит в обычный срок.
Внутри шагов старт ограничивают сроки самих драйверов. Остановку процесс открывает уведомлением —
юнит `deactivating`, пока идёт мягкая остановка. Уведомления systemd принимает только от главного
процесса (`NotifyAccess=main` — умолчание `Type=notify`). В Docker сокета уведомлений нет, и процесс
их не шлёт.

**Перечитывание.** `systemctl reload bsetup-pushd` запускает `ExecReload` — подкоманду `reload`
(FR-57, [ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)). systemd даёт ей свежее
окружение: заново прочитанный `EnvironmentFile`, а после `systemctl daemon-reload` — и
`Environment=` дроп-инов. Подкоманда проверяет с ним весь набор файлов, как `config`; при отказе
`systemctl reload` завершается ошибкой, и процесс работает с прежней конфигурацией. Иначе она
оставляет снимок своих переменных `BSPUSH_` в `/run/bsetup-pushd/reload.json` (`RuntimeDirectory`,
каталог `0700`, файл `0600` — в снимке ключи арендаторов) и шлёт `SIGHUP` процессу `$MAINPID`.
Процесс применяет арендаторов без перезапуска; что применяется и что нет — §7. Пока перечитывание
идёт, юнит — `reloading`. Дождётся ли его конца `systemctl reload`, решает гонка: подкоманда шлёт
`SIGHUP` и выходит, и если systemd узнал о начале перечитывания раньше, чем она завершилась, команда
ждёт его конца, а иначе возвращается сразу. Поэтому итог смотрят не по коду `systemctl reload`, а в
журнале (§8.2) и в `bsetup_push_config_reloads_total` (§8.1). Отказ
оставляет строку `Status:` «перечитывание конфигурации отвергнуто, действуют прежние арендаторы;
причина — в журнале» — без текста отказа: `Status:` видит всякий, кто вызвал `systemctl status`, а
журнал юнита — только администратор. Пару TLS слушателя тот же `SIGHUP` перечитывает отдельно от
арендаторов (FR-63): её отказ — «пара TLS не перечитана, действует прежняя; причина — в журнале»,
отказ того и другого строка называет обоими. Следующее перечитывание без отказов строку убирает.

`systemctl reload`, вызванный во время старта (юнит `activating`), systemd сливает с запуском:
команда дожидается готовности и завершается успешно, но `ExecReload` не запускает. Процесс работает
с файлами в том виде, в каком прочёл их в начале старта, и правку, сделанную во время старта,
применяет ещё один `systemctl reload`, когда юнит `active`.

`LimitNOFILE=1048576` — с запасом выше планки в 10 000 одновременных WS-соединений (NFR-23): каждое
соединение — один файловый дескриптор, плюс слушающие сокеты, плюс пул соединений к Redis/СУБД.

**Перезапуски.** `Restart=always` поднимает упавший процесс через две секунды, а
`StartLimitIntervalSec=60` и `StartLimitBurst=5` останавливают это для конфигурации, которая не
стартует вовсе: без ключа подписи `ExecStartPre` отказывает, и без предела юнит перезапускался бы
без конца — 17 раз за 40 секунд, по три строки журнала в секунду. Пять попыток за минуту — и юнит
остаётся в `failed`; после исправления конфигурации — `systemctl reset-failed bsetup-pushd` и
`systemctl start bsetup-pushd`.

**Остановка.** `TimeoutStopSec=45` покрывает мягкую остановку с умолчаниями (`shutdown_delay` 5 с
плюс `shutdown_timeout` 30 с и три последних шага по 250 мс, [ADR-0042](adr/0042-bounded-shutdown-and-signals.md))
с запасом: иначе `SIGKILL` пришёл бы посреди рассылки `SERVER_RESTART` и ожидания запросов. Подняли
`shutdown_*` — поднимите и его дроп-ином.

**Песочница.** Файловая система — только чтение, кроме `/var/lib/bsetup-pushd` и
`/var/log/bsetup-pushd` (`ProtectSystem=strict`, `ReadWritePaths`); привилегий нет и взять их
неоткуда (`CapabilityBoundingSet=` пуст, `NoNewPrivileges`, `RestrictSUIDSGID`); устройств, ядра,
часов, имени хоста и чужих процессов не видно (`PrivateDevices`, `ProtectKernel*`, `ProtectClock`,
`ProtectHostname`, `ProtectProc=invisible`); сеть — только IP и сокеты Unix
(`RestrictAddressFamilies`); системные вызовы — набор `@system-service`, запрещённый вызов получает
`EPERM`, а не `SIGSYS`; страницы W+X запрещены (`MemoryDenyWriteExecute` — Go не генерирует код во
время работы). `UMask=0027` делает базу и журналы `0640`. `ProcSubset=pid` не задан сознательно:
коллектор процесса Prometheus читает `/proc/stat`, и `/metrics` отвечал бы `500`. Оценку
`systemd-analyze security bsetup-pushd` проверяет `test/acceptance/deb-lifecycle.sh` (§4.2).

**Память.** Юнит не ограничивает память процесса: сколько её дать, зависит от машины. Предел
задаётся дроп-ином — `MemoryMax` cgroup и `GOMEMLIMIT` сборщика мусора Go **только парой**,
`GOMEMLIMIT` — 85–90 % от `MemoryMax`:

```ini
# /etc/systemd/system/bsetup-pushd.service.d/memory.conf
[Service]
MemoryMax=2G
Environment=GOMEMLIMIT=1800MiB
```

`GOMEMLIMIT` без `MemoryMax` не защищает ни от чего: это мягкий предел, и под нагрузкой выше него
сборщик мусора работает непрерывно, отнимая процессор у доставки, — прежние `450MiB` юнита
соответствовали примерно десяти тысячам WebSocket, ровно планке NFR-23. `MemoryMax`
без `GOMEMLIMIT` оставляет сборщику мусора право дорасти до предела cgroup и получить OOM-kill — это
`SIGKILL` без штатного `SIGTERM`-сценария: без рассылки `SERVER_RESTART` подписчикам и без ожидания
завершения активных запросов ([ADR-0007](adr/0007-graceful-shutdown.md)). Пара даёт сборщику мусора
предел, на котором он работает чаще, раньше, чем cgroup убьёт процесс, а штатная деградация —
закрытие медленных писателей при переполнении буфера ([ADR-0005](adr/0005-slow-client.md)) —
срабатывает ещё раньше.

**Память на соединение** — замер приёмки на живом процессе по его же метрикам (`make bench/linux`,
`test/bench/conns`; Linux arm64 в виртуальной машине Docker Desktop, 6
процессоров, 7,7 ГиБ): простаивающее WebSocket-соединение — 42 КиБ RSS (куча 21 КиБ, стеки трёх его
горутин 23 КиБ), припаркованный long-polling — 25 КиБ (куча 18,5 КиБ, стеки двух горутин 10 КиБ).
Цена линейна: 10 000 WebSocket — 431 МиБ RSS, 20 000 — 850 МиБ, 40 000 — 1,6 ГиБ (42 КиБ на
соединение); сто тысяч по тому же ряду — около 4 ГиБ (не мерялись: вместе с нагрузкой в виртуальную
машину не помещаются; на x86-сервере не проверено). `make test/load` в одном процессе с клиентами
даёт то же: 45–48 КиБ пикового RSS на соединение и на macOS, и на Linux.
**Медленные клиенты** добавляют к этому не больше `server.max_buffer_bytes` каждый: буфер писателя
ограничен в байтах вместе с окном коалесцирования и кадром в записи, а переполнение закрывает
соединение и обрывает начатую запись ([ADR-0043](adr/0043-writer-buffer-in-bytes.md)). Тысяча
медленных клиентов живого процесса (приёмный буфер сокета 4 КиБ, не читают) под всплеском 200
сообщений по 16 КиБ при буфере по умолчанию 1 МиБ — все сняты переполнением за 2,1–2,4 с, пик RSS
+467…856 МиБ при пределе `N × max_buffer_bytes × 1,2` = 1,2 ГиБ (пик плавает от прогона к прогону:
куча освобождается и возвращается системе с запаздыванием); в одном процессе при буфере 128 КиБ — пик кучи
90–200 МиБ при пределе 214 МиБ (`TestSlowClientsKeepMemoryBounded`); тот же сценарий без предела в
байтах и без обрыва записи держал около 6 ГиБ кучи и 4 ГиБ RSS.
**Волна переподключений** — отдельная статья. Клиент, вернувшийся с курсором из прошлого, получает
докачку — до 100 сообщений на канал и 200 всего (FR-30) — одним кадром сразу за подпиской, и в
`max_buffer_bytes` этот кадр не входит: он освобождается, как только записан в сокет, а клиента, не
читающего его дольше срока записи (10 с), сервер закрывает. После перезапуска процесса клиенты
возвращаются разом — pull.js переподключается через 15 с после `SERVER_RESTART`, — и докачка у них —
только опубликованное за это окно. Худший случай замерен: 10 000 WebSocket разом, у каждого докачка
100 сообщений по 1 КиБ, — пик RSS +1,09 ГиБ (114 КиБ на подключение), читающие получили всё за 1,7 с;
не читающие десять секунд — пик +1,8 ГиБ, не дольше срока записи. Пока сессия WebSocket держала
докачку всё время соединения, а поток докачки собирался ростом среза, та же волна стоила 3,5 ГиБ и
оставляла 1,2 ГиБ кучи занятыми, пока соединения открыты.

`MemoryMax` (и `GOMEMLIMIT` от него) считаются от суммы: соединения × 48 КиБ, плюс ожидаемое число
медленных × `server.max_buffer_bytes`, плюс переподключающиеся разом × объём их докачки, плюс запас
под очередь публикаций арендатора (до 64 МиБ тел). Сверху число соединений ограничивает
`limits.max_connections` (по умолчанию выключен): с ним первое слагаемое не превысит
`max_connections` × 48 КиБ, а лишние подписки получат `429` вместо памяти процесса
([ADR-0056](adr/0056-connection-limits.md)).

**Порты ниже 1024.** Все порты по умолчанию непривилегированные (от 1024), и юнит привилегий не
имеет: `CapabilityBoundingSet=` пуст, `AmbientCapabilities=` не задан (NFR-36). Слушатель на порту
ниже 1024 — `443` прямого TLS или порты loopback изолированных порталов
([ADR-0077](adr/0077-direct-tls-listener.md)) — без права не поднимется: процесс отказывает при
старте, и отказ в журнале называет дроп-ин. Право даёт дроп-ин из двух строк — `systemctl edit
bsetup-pushd` или файлом:

```ini
# /etc/systemd/system/bsetup-pushd.service.d/privileged-ports.conf
[Service]
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
```

Затем `systemctl daemon-reload` и `systemctl restart bsetup-pushd`. Пустой `CapabilityBoundingSet=`
юнита и значение дроп-ина складываются: процесс получает одно это право, `NoNewPrivileges` и
остальная песочница остаются. Пакет дроп-ин не ставит, и порог `systemd-analyze security` (§4.2)
проверяется на юните без него. Блок выше исполняет `make test/deb`: без дроп-ина старт на `443`
отказывает, с ним проходит. Другой путь — порт от 1024 за nginx.

**Пара TLS слушателя** — в `/etc/bsetup-pushd/tls/`: каталог `0750 root:bsetup-pushd`, файлы
`0640 root:bsetup-pushd`. Сервис читает их правами группы; из `/home` и `/tmp` песочница их ему не
покажет (§8.4), а `purge` пакета каталог с файлами администратора оставляет (§4). Пара заменяется
атомарно — копией во временное имя рядом и `mv`, — и `systemctl reload bsetup-pushd` перечитывает её
без перезапуска: новые рукопожатия получают новую пару, открытые соединения живут (FR-63,
[ADR-0077](adr/0077-direct-tls-listener.md)). Для certbot то же делает хук развёртывания —
исполняемый файл, привязанный к сертификату push (`certbot certonly … --deploy-hook
/usr/local/sbin/bsetup-pushd-tls`); certbot передаёт ему каталог сертификата в `RENEWED_LINEAGE`:

```bash
#!/bin/sh
# /usr/local/sbin/bsetup-pushd-tls — хук certbot: новая пара TLS в /etc/bsetup-pushd/tls/
set -eu
dir=/etc/bsetup-pushd/tls
install -d -m 0750 -o root -g bsetup-pushd "$dir"
install -m 0640 -o root -g bsetup-pushd "$RENEWED_LINEAGE/fullchain.pem" "$dir/.fullchain.pem.new"
install -m 0640 -o root -g bsetup-pushd "$RENEWED_LINEAGE/privkey.pem" "$dir/.privkey.pem.new"
mv -f "$dir/.privkey.pem.new" "$dir/privkey.pem"
mv -f "$dir/.fullchain.pem.new" "$dir/fullchain.pem"
systemctl reload bsetup-pushd
```

Этот блок тоже исполняет `make test/deb`: после хука слушатель отдаёт новый сертификат при прежнем
`MainPID`.

`systemctl reload` проверяет конфигурацию целиком — основной файл, фрагменты и порталы — и при любом
нарушении отказывает ещё до сигнала. Хук от этого не защищён: сломанный файл портала (опечатка в
`tenants.d`, второй портал без `publish_auth`) оставит пару, которую `install` и `mv` уже положили на
место, без применения, а `set -eu` завершит хук ошибкой — certbot напишет её в журнал обновления. Только
пару, не трогая портал, применяет сигнал напрямую: `systemctl kill -s HUP bsetup-pushd` (слушатель
перечитывает пару по `SIGHUP` независимо от арендаторов, FR-63). Когда `reload` отказывает, а срок
сертификата поджимает, начните с `systemctl kill -s HUP`, а конфигурацию чините после: журнал покажет
«пара TLS перечитана» с `serial` и `not_after`, а рядом — отказ перечитывания порталов; метрики —
`bsetup_push_tls_reloads_total{result}` и `bsetup_push_tls_cert_not_after_seconds{listener}` (§8.1).
Битая пара, наоборот, отказывает самому `reload` до сигнала: прежняя остаётся в работе, а хук падает на
подкоманде (§10).

**Установка руками, без пакета** — там, где `.deb` не годится (не Debian или своя раскладка).
Пользователь `bsetup-pushd` — системный, без домашнего каталога и шелла; бинарь — из выпуска (раздел
«Где взять выпуск»), юнит, основной файл, пресеты и образцы — из исходников того же тега; права —
те же, что ставит пакет (§2.1). Команды — от root (`sudo` в минимальной системе нет):

```bash
version=1.0.0 arch=amd64                   # arm64 — для ARM
base=https://github.com/bsetup/push/releases/download/v$version
curl -fLO "$base/bsetup-pushd-$version-linux-$arch"
curl -fLO "$base/SHA256SUMS"
sha256sum -c --ignore-missing SHA256SUMS
mkdir src && curl -fL "https://github.com/bsetup/push/archive/refs/tags/v$version.tar.gz" | tar -xz --strip-components=1 -C src

getent group bsetup-pushd >/dev/null || groupadd --system bsetup-pushd
getent passwd bsetup-pushd >/dev/null || useradd --system --gid bsetup-pushd --no-create-home \
  --home-dir /nonexistent --shell /usr/sbin/nologin bsetup-pushd
install -m 0755 "bsetup-pushd-$version-linux-$arch" /usr/bin/bsetup-pushd
install -m 0644 src/build/package/systemd/bsetup-pushd.service /etc/systemd/system/bsetup-pushd.service
install -d -m 0755 /etc/bsetup-pushd /usr/share/bsetup-pushd/examples/conf.d /usr/share/bsetup-pushd/examples/tenants.d
install -m 0640 -o root -g bsetup-pushd src/build/package/config/config.toml /etc/bsetup-pushd/config.toml
install -d -m 2750 -o root -g bsetup-pushd /etc/bsetup-pushd/conf.d /etc/bsetup-pushd/tenants.d
install -m 0644 src/configs/standalone.toml src/configs/single.toml src/configs/cluster.toml /usr/share/bsetup-pushd/examples/
install -m 0644 src/configs/conf.d/*.toml /usr/share/bsetup-pushd/examples/conf.d/
install -m 0644 src/configs/tenants.d/*.toml /usr/share/bsetup-pushd/examples/tenants.d/
install -d -m 0750 -o bsetup-pushd -g bsetup-pushd /var/lib/bsetup-pushd /var/log/bsetup-pushd
systemctl daemon-reload
```

Дальше — то, что делает `postinst` пакета (§4): портал `default` в `tenants.d/default.toml` — с
ключом портала (`pull.signature_key`) или, как у пакета, со случайным, который затем вписывают в
портал, — проверка конфигурации с окружением и пользователем юнита (§8.4) и запуск:

```bash
key=$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')   # или pull.signature_key портала
(umask 027 && printf '[[tenant]]\nid = "default"\nkey = "%s"\n' "$key" >/etc/bsetup-pushd/tenants.d/default.toml)
systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd \
  -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml
systemctl enable --now bsetup-pushd
systemctl status bsetup-pushd
journalctl -u bsetup-pushd -f
```

Юнит руками ложится в `/etc/systemd/system/`, а не в `/usr/lib/systemd/system/` пакета: первый —
каталог администратора, второй принадлежит пакетному менеджеру. `useradd` из пакета `passwd`, а не
`adduser`: в базовой установке Debian 13 пакета `adduser` нет вовсе, а `passwd` имеет `Priority:
required` и есть в обоих дистрибутивах. Обновление — тот же `install` нового бинаря и `systemctl
restart bsetup-pushd`; `conf.d`, `tenants.d` и `/etc/default` при этом не трогаются.

### 2.4. СУБД и Redis: права, версии, соединения

**Права пользователя СУБД.** Схему своих таблиц `bsetup-pushd` заводит сам и ведёт её версию в
таблице `schema_version` ([ADR-0034](adr/0034-schema-version-and-migrations.md)). DDL исполняется
только при первом старте на пустой базе и при старте версии с новой схемой; на заведённой схеме
старт обходится одним `SELECT`. Поэтому прав два набора: на миграцию — с правом на DDL, на работу —
только DML. Минимальный порядок для MySQL (база `bspush` отведена под `bsetup-pushd` целиком):

```sql
CREATE USER 'bspush_owner'@'10.%' IDENTIFIED BY '…';
GRANT CREATE, ALTER, INDEX, DROP, SELECT, INSERT, UPDATE, DELETE ON bspush.* TO 'bspush_owner'@'10.%';
CREATE USER 'bspush'@'10.%' IDENTIFIED BY '…';
GRANT SELECT, INSERT, UPDATE, DELETE ON bspush.* TO 'bspush'@'10.%';
```

Первый старт (и старт версии, в описании которой сказано о новой схеме) — с `dsn` владельца, затем
`dsn` меняется на пользователя с одними правами DML. Для PostgreSQL то же самое — владелец схемы и
роль с `USAGE` на схему и `SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA`; права на таблицы,
заведённые миграцией позже, роль получает `ALTER DEFAULT PRIVILEGES` владельца. Пустая схема под
пользователем без прав на DDL — отказ при старте с этой подсказкой; схема, заведённая более новой
версией программы, — тоже отказ: откатить её нечем, поэтому откат `bsetup-pushd` на предыдущую
версию после миграции схемы требует восстановления базы из копии, снятой до апгрейда (у файла SQLite
её снимает сам процесс, раздел 9).

**Версии.** MySQL — 8.0.19 или новее, в том числе Percona Server 8.0: текстовые колонки
сравниваются по `utf8mb4_0900_bin` (с 8.0.17), а партия публикаций пишет реестр активности каналов с
псевдонимом новой строки (`INSERT … AS new`, с 8.0.19; [ADR-0040](adr/0040-batch-commit.md)). MariaDB этого сравнения не знает и не поддерживается.
PostgreSQL — 16 (на нём идут тесты драйвера); Redis — 7.

**Redis под хранилищем: `maxmemory-policy`.** Политика вытеснения `allkeys-*` выбрасывает под
давлением памяти любые ключи, в том числе счётчик `mid`, и выдача начинается заново с единицы —
новые `mid` оказываются меньше уже разосланных курсоров. Поэтому `store.driver = "redis"` на такой
политике отказывает при старте (или, если Redis при старте не отвечал, — при первой связи, и тогда
порт неработоспособен до перезапуска). Годятся `noeviction` (по умолчанию) и `volatile-*`: ключ
счётчика без срока ими не вытесняется. Если `CONFIG GET` запрещён списком доступа или переименован,
как у облачных Redis, процесс пишет предупреждение и работает — проверить политику остаётся
эксплуатанту. Шине и присутствию политика безразлична.

**Redis — граница доверия.** Конверт межинстансной шины не подписан: процесс рассылает своим
соединениям всё, что пришло в канал `bspush:bus`, — любому арендатору и в любой канал, приватный в
том числе. Ключи хранилища и присутствия несут историю сообщений, счётчик `mid` и идентификаторы
каналов, а знание приватного идентификатора — право читать канал. Поэтому право записи в Redis
равно праву публикации с ключом любого арендатора, а право чтения — праву подписки на любой канал:
Redis стоит внутри того же доверенного периметра, что и маршрут `/pub/` (NFR-21), и защищает его
только доступ к самому Redis. Подписи конверта нет и у оригинала, где шина — тот же Redis.

- Redis не слушает внешнюю сеть: `bind` на внутренний адрес и правила сети пускают только узлы
  `bsetup-pushd` и тех, кому Redis нужен по делу;
- доступ — с паролем или пользователем ACL в `dsn`: `redis://bspush:пароль@redis.internal:6379/0`;
- Redis, общий с порталом или другими службами, — отдельный пользователь на пространство имён
  `bspush:`. Правило проверено на Redis 7 со всеми тремя портами: чужие ключи и каналы, `KEYS`,
  `FLUSHDB`, `CONFIG` ему отвечают `NOPERM`:

  ```text
  ACL SETUSER bspush on >пароль ~bspush:* &bspush:* +@all -@dangerous
  ```

  Без `CONFIG GET` хранилище пишет предупреждение о непроверенной политике вытеснения (выше);
  `+config|get` вернёт проверку, но откроет пользователю чтение всей конфигурации Redis;
- связь вне хоста и вне изолированной сети — `rediss://`: TLS 1.2 и выше с проверкой сертификата
  сервера; параметр адреса `skip_verify` проверку выключает и не ставится;
- `dsn` с паролем — секрет: фрагмент `conf.d` (каталог `2750`) или `EnvironmentFile` с правами
  `0640` (§2.1); в выводе `config` и `inspect` и в отказах проверки конфигурации пароль скрыт.

**Недоступный сервис при старте** ([ADR-0035](adr/0035-unreachable-service-at-startup.md)). Процесс
стартует и тогда, когда СУБД или Redis не отвечают: в логе — запись «… недоступно при старте»,
`/readyz` отвечает `503`, пока недоступно хранилище, а миграция схемы и проверка политики
вытеснения пройдут при первой удачной связи. Отказ при старте означает неработоспособную
конфигурацию: схема новее программы или пустая без прав на DDL, `allkeys-*`, файл SQLite только
для чтения или повреждён. Исключение — база арендаторов при `tenants.source` ∈ `{sql, both}`: без
неё процесс не знает ключей подписи порталов из таблицы, поэтому её недоступность при старте —
отказ, а после старта перезагрузка переживает её, сохраняя последний снимок. Повреждения файла SQLite проверяются `quick_check` при каждом старте,
пока файл не больше 64 МиБ; больший — только по `_quick_check=1` в строке подключения: проверка
читает базу целиком.

**Соединения.** Каждый процесс держит к СУБД не больше `store.max_open_conns` (и
`presence.max_open_conns`, если присутствие на той же СУБД) соединений — по умолчанию 32 на порт.
`max_connections` СУБД планируется на всех потребителей разом: процессы `bsetup-pushd` и сам
портал. У MySQL отменённая по сроку операция закрывает своё соединение, а серверный поток ещё
дожидается своего `innodb_lock_wait_timeout` (драйвер ставит его на пятую часть короче
`op_timeout`): в пике заблокированной строки на сервере бывает до двух `max_open_conns` соединений
процесса, и `max_connections` планируется с этим запасом. У PostgreSQL отменённая операция
снимается на сервере запросом отмены, и запас не нужен. Соединение живёт не дольше пяти минут,
простаивает оно или нет: после переключения СУБД по DNS процесс уходит со старого сервера сам, без
перезапуска.

**PgBouncer.** Драйвер `postgres` передаёт в стартовом пакете два параметра сессии — `lock_timeout`
и `default_transaction_isolation` (`configuration.md` §5), а PgBouncer по умолчанию отвергает
незнакомые стартовые параметры (`unsupported startup parameter`), и соединение не открывается.
Оба перечисляются в `ignore_startup_parameters` PgBouncer, а их значения задаются на сервере для
роли процесса: отброшенный PgBouncer параметр до PostgreSQL не доходит.

```sql
ALTER ROLE bspush SET default_transaction_isolation = 'read committed';
ALTER ROLE bspush SET lock_timeout = '4s';  -- на пятую часть короче op_timeout
```

Без `read committed` партии нескольких процессов одного арендатора отказывают ошибкой
сериализации (`40001`), если умолчание базы или роли строже. Параметр, заданный оператором в
строке подключения или строкой `options` (в адресе либо `PGOPTIONS`), драйвер своим умолчанием не
перекрывает.

## 3. Docker

### 3.1. Образ

```Dockerfile
# Образ bsetup-pushd. Собирается из корня репозитория:
#
#   docker buildx build -f build/package/Dockerfile -t bsetup-pushd:local .
#
# либо целями make package/docker (образ этой машины) и make package/oci
# (linux/amd64 и linux/arm64 одним архивом OCI, воспроизводимо).

# Сборка идёт на платформе сборочной машины и кросс-компилирует под целевую:
# эмуляции не нужно ни для одной архитектуры манифеста. Базы — по
# digest, тулчейн — тот же патч, что toolchain в go.mod, флаги — те же, что у
# make build/linux, поэтому бинарь образа совпадает с бинарём выпуска байт в
# байт (ADR-0047).
FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:5e8afd493a7124a8586e134d9b532731161d4b9becf9dee5a5956b107426f93d AS build
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false \
    -ldflags="-s -w -X bsetup-push/internal/version.Version=${VERSION}" \
    -o /out/bsetup-pushd ./cmd/bsetup-pushd
# Пустые каталоги под данные и фрагменты conf.d: в финальном слое нет шелла,
# а создать их там нечем иначе.
RUN mkdir -p /out/state /out/conf.d

# distroless/static, а не scratch: бинарь статический и без cgo, но при
# подключении к managed Redis и СУБД по TLS нужен набор корневых
# сертификатов — distroless/static его несёт, оставаясь без шелла и без
# пакетного менеджера. Тег nonroot запускает процесс от uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:d62067879de890a1def9da0e7766b7d20810a5e5555cef8506b752437d7a3e88
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED=1970-01-01T00:00:00Z
LABEL org.opencontainers.image.title="bsetup-pushd" \
      org.opencontainers.image.description="Push-сервер, совместимый по внешнему интерфейсу с bx-push-server" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.created="${CREATED}" \
      org.opencontainers.image.source="https://github.com/bsetup/push" \
      org.opencontainers.image.documentation="https://github.com/bsetup/push/blob/main/docs/deployment.md" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.base.name="gcr.io/distroless/static-debian13:nonroot"

COPY --from=build /out/bsetup-pushd /usr/bin/bsetup-pushd
COPY build/package/config/docker.toml /etc/bsetup-pushd/config.toml
# Раскладка пакета: пустой conf.d и арендатор default без ключа в tenants.d —
# ключ задаёт переменная BSPUSH_TENANT_DEFAULT_KEY или …_KEY_FILE (§3.2).
COPY --from=build /out/conf.d /etc/bsetup-pushd/conf.d
COPY build/package/config/docker-default.toml /etc/bsetup-pushd/tenants.d/default.toml
COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/

# Каталог истории для режимов с store.driver = "sqlite". Владелец задаётся
# здесь, потому что именованный том Docker наследует владельца и права из
# образа: созданный самим Docker пустой том принадлежал бы root, и процесс от
# uid 65532 не создал бы в нём файла базы. VOLUME не объявлен: анонимный том
# на каждый docker run без -v остаётся висеть после docker rm.
COPY --from=build --chown=65532:65532 /out/state /var/lib/bsetup-pushd

# Служебный слушатель в контейнере обязан слушать не loopback: /healthz и
# /readyz спрашивает оркестратор снаружи, а умолчание конфигурации —
# 127.0.0.1:9090. Переменная сильнее файла (docs/configuration.md §6) и
# называет ключ, а не индекс, поэтому действует и на смонтированный конфиг
# без сюрпризов; разрешившийся адрес всегда печатает bsetup-pushd config.
# Слушатели маршрутов открыты во все адреса контейнера конфигурацией образа
# (build/package/config/docker.toml), а не переменной: адрес слушателя по
# индексу переписал бы чужой слушатель смонтированного конфига.
ENV BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090

EXPOSE 8080 9010 9090

# Мягкая остановка — SIGTERM, как у юнита (ADR-0007); ей нужно до
# shutdown_delay + shutdown_timeout, поэтому docker stop -t 45 (§3.2).
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/bin/bsetup-pushd"]
CMD ["serve", "-config", "/etc/bsetup-pushd/config.toml"]
```

Собирается целями `make package/docker` (образ платформы этой машины в Docker) и `make package/oci`
(`linux/amd64` и `linux/arm64` одним архивом OCI) из корня репозитория; контекст сборки подрезан
`.dockerignore`: ни истории git, ни локальных баз в слой сборки не попадает. Сборочный слой идёт на
платформе сборочной машины (`--platform=$BUILDPLATFORM`) и кросс-компилирует под целевую —
эмуляции не нужно ни для одной архитектуры, и сборка `linux/amd64` на arm64 больше не падает «exec
format error». Базы закреплены по digest, флаги сборки — те же, что у `make
build/linux`, поэтому бинарь образа совпадает с бинарём выпуска и пакета байт в байт, а архив OCI
одного коммита, собранный без кеша сборки (так его собирает `make release`), — сам с собой
([ADR-0047](adr/0047-release-from-tag.md)).

Финальный слой — `distroless/static` на Debian 13, а не `scratch`: бинарь статический и без cgo
(`modernc.org/sqlite` и весь остальной набор библиотек — чистый Go), но при подключении к managed
Redis/Postgres с TLS нужен набор корневых сертификатов, а `distroless/static` его несёт, оставаясь
без шелла и без пакетного менеджера. Образ запускается непривилегированным пользователем (`nonroot`,
uid 65532). Доустанавливать внутрь контейнера нечего и нечем: инструкции `RUN` в финальном слое нет
ни одной. Метки OCI называют версию (`org.opencontainers.image.version`), коммит (`…revision`),
момент сборки (`…created`, время коммита) и репозиторий (`…source`); в
`/usr/share/doc/bsetup-pushd/` лежат `LICENSE` и `THIRD_PARTY_LICENSES` — по тому же пути, что в
пакете. Уязвимости проверяет `make scan/image` (trivy, HIGH и CRITICAL с исправлением — отказ), а
пакеты базы — `make scan/base` без порога по степени: исправление Debian для `ca-certificates` или
`tzdata` бывает степени UNKNOWN, и порог его не видит. Ночной прогон CI делает второе каждые сутки,
выпуск — по архиву каждой платформы; исправленная уязвимость базы — повод поднять digest
`distroless` в `Dockerfile`.

Раскладка конфигурации в образе — та же, что у пакета (§2.2): основной файл с `include` фрагментов
`conf.d/*.toml` и порталов `tenants.d/*.toml`, пустой `conf.d` и портал `default` в
`tenants.d/default.toml` — без ключа:

```toml
# tenants.d/default.toml образа bsetup-pushd — портал контейнера.
#
# Ключ подписи — pull.signature_key портала — в образе не хранится: его задаёт
# переменная BSPUSH_TENANT_DEFAULT_KEY или BSPUSH_TENANT_DEFAULT_KEY_FILE с
# путём к файлу ключа, например Docker secret /run/secrets/<имя> (ADR-0069).
# Без них контейнер не стартует (ADR-0006). Больше одного портала —
# смонтированный каталог tenants.d со своими файлами (docs/deployment.md §3).
#
# Единственному порталу способ защиты публикации не нужен: публикацию
# защищает сеть — порт pub публикуется на 127.0.0.1 хоста. Если рядом с ним
# смонтирован файл второго портала, способ объявляется у каждого (FR-62,
# ADR-0075), у этого — переменной BSPUSH_TENANT_DEFAULT_PUBLISH_AUTH=network
# или строкой ниже в своей копии файла.
[[tenant]]
id = "default"
key = ""
# publish_auth = "network"
```

Четыре вещи в образе отличаются от установки пакетом:

- **`BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090`.** Умолчание конфигурации — `127.0.0.1:9090`, и проба
  `/healthz` из оркестратора до него не дошла бы вовсе. Переменная сильнее файла (раздел 6
  [`configuration.md`](configuration.md)), поэтому переопределение действует и на смонтированный
  конфиг; разрешившийся адрес всегда печатает `bsetup-pushd config`.
- **Свой основной файл** — [`build/package/config/docker.toml`](../build/package/config/docker.toml):
  режим `standalone`, но подписка слушает `0.0.0.0:8080`, а публикация и `rest` — `0.0.0.0:9010`:
  внутри контейнера `127.0.0.1` — его собственный loopback, и ни браузер, ни PHP-бэкенд снаружи до
  него не достали бы. Закрывает маршрут публикация порта: `9010` — только на `127.0.0.1` хоста или
  во внутреннюю сеть (§3.2, NFR-21). Адреса заданы файлом, а не переменной
  `BSPUSH_LISTENER_<n>_ADDRESS`, которая адресует слушатель по индексу и переписала бы чужой у
  смонтированного конфига (у `cluster.toml` `pub` молча переехал бы с `9000`). Слушателей во
  фрагменте `conf.d` для контейнера задают на `0.0.0.0` или адресе контейнера.
- **Ключа портала в образе нет**: `tenants.d/default.toml` образа — скелет, ключ задаёт переменная
  (§3.2) или Docker secret (§3.5). При `BSPUSH_TENANTS_SOURCE=sql` файлы порталов не читаются вовсе
  ([ADR-0068](adr/0068-config-files.md)), и образ стартует без ключа `default`, но на каждом старте
  предупреждает, что `tenants.d/default.toml` не действует. Переменной предупреждение не убрать:
  `[tenants] include` — массив, а не скаляр. Убирает его пустой каталог на месте каталога образа —
  `--tmpfs /etc/bsetup-pushd/tenants.d` (в compose — `tmpfs:`), — или смонтированный каталог
  фрагментов, `-v /srv/push/conf.d:/etc/bsetup-pushd/conf.d:ro`, с фрагментом
  `[tenants] include = []`.
- **Каталог `/var/lib/bsetup-pushd` приезжает в образе** и принадлежит `65532:65532`. Именованный том
  Docker наследует владельца и права из образа: без этого каталога том создавался бы пустым и
  принадлежал `root`, и драйвер `sqlite` не создал бы в нём файла базы. `VOLUME` не объявлен
  сознательно: анонимный том на каждый `docker run` без `-v` остаётся висеть после `docker rm`, а
  каталог нужен только `store.driver = "sqlite"`.

### 3.2. Запуск и тома

```bash
export BSPUSH_TENANT_DEFAULT_KEY='…'    # pull.signature_key портала
docker run -d --name bsetup-pushd \
  -p 8080:8080 -p 127.0.0.1:9010:9010 -p 127.0.0.1:9090:9090 \
  -v bsetup-push-data:/var/lib/bsetup-pushd \
  -e BSPUSH_TENANT_DEFAULT_KEY \
  --memory 1g -e GOMEMLIMIT=900MiB \
  --stop-timeout 45 \
  bsetup-pushd:local
```

Наружу публикуется только подписка (`8080`); публикация (`9010`) и служебный порт (`9090`) — на
`127.0.0.1` хоста: маршрут публикации доверенный и не спрашивает подписи, закрывает его только сеть
(раздел 5, NFR-21). Внутри контейнера все три слушают `0.0.0.0` — так задаёт конфигурация образа
(§3.1), — иначе до них не достал бы ни хост, ни соседний контейнер. PHP-бэкенд на другой машине —
повод опубликовать `9010` на внутреннем адресе хоста (`-p 10.0.0.5:9010:9010`), а не на всех.
`config` и `serve` при этом предупреждают, что `pub` слушает все адреса, и что `pub` вне loopback
работает без ограничителя частоты публикации (NFR-35): внутри контейнера это ожидаемо, закрывает
маршрут публикация порта; второе снимает `BSPUSH_LIMITS_RATE_LIMIT_ENABLED=true` с
`BSPUSH_LIMITS_RATE_LIMIT_PUB_RPS`.

Настраивается контейнер прежде всего окружением. Ключ подписи — переменной
`BSPUSH_TENANT_DEFAULT_KEY` из окружения того, кто запускает (`-e` без значения берёт её оттуда): у
портала `default` в `tenants.d/default.toml` образа ключ пуст, и без ключа процесс откажет при старте
([ADR-0006](adr/0006-require-signing-key.md)). Значение, вписанное прямо в команду, оседает в
истории шелла и в `docker inspect`. Ключ, которого не должно быть ни в окружении контейнера, ни в
`docker inspect`, задаёт файл — Docker secret и переменная `BSPUSH_TENANT_DEFAULT_KEY_FILE` (§3.5).
Прочие настройки — переменные `BSPUSH_*` (§3.4).

Файлы конфигурации монтируют редко — когда окружения мало: несколько порталов — свой каталог
порталов, `-v /srv/push/tenants.d:/etc/bsetup-pushd/tenants.d:ro`; общие настройки, которых
переменной не задать, — фрагменты, `-v /srv/push/conf.d:/etc/bsetup-pushd/conf.d:ro`. Каталог
порталов на месте каталога образа прячет его `default.toml`: портал `default` тогда — файл каталога,
если он нужен. Правила файлов те же, что у пакета (§2.2); бинарь не проверяет ни владельца, ни
права, и каталоги работают при любом UID контейнера. Слушатели во фрагменте для контейнера — на
`0.0.0.0` (или адресе контейнера): `127.0.0.1` внутри контейнера — его собственный loopback, и
публикация с хоста до такого слушателя не дойдёт; поэтому conffile пакета и пресеты
`standalone`/`single` (публикация на `127.0.0.1:9010`) в контейнер как есть не годятся.

Тома: каталог данных `/var/lib/bsetup-pushd` нужен только когда `store.driver = "sqlite"`
(сценарии standalone/single) — при `store.driver` ∈ `{redis, mysql, postgres}` он не используется,
том можно не подключать. Копии базы перед миграцией схемы ложатся в тот же том (раздел 9): место под
него — с запасом на копию базы на каждый апгрейд, после которого её не удалили. Каталог сертификатов
TLS — только если `[[listener]]` сам терминирует HTTPS/WSS, что типично лишь при развёртывании без
nginx перед процессом (раздел 1.1).

Память — парой, как и у юнита (§2.3): `--memory` и `GOMEMLIMIT` около 90 % от него; `GOMEMLIMIT` без
предела контейнера только гоняет сборщик мусора. Остановка — `SIGTERM` (`STOPSIGNAL` образа) и до
`shutdown_delay` + `shutdown_timeout`, поэтому `--stop-timeout 45` (или `docker stop -t 45`,
`stop_grace_period: 45s` в compose): по умолчанию Docker ждёт 10 секунд и добивает процесс
`SIGKILL` посреди рассылки `SERVER_RESTART`.

**Перечитывание.** `docker kill -s HUP bsetup-pushd` перечитывает файлы конфигурации и ключи
`key_file` и применяет арендаторов без перезапуска контейнера (§7). Переменные окружения сигнал не
меняет: окружение контейнера неизменно до его пересоздания, а подкоманда `reload` — команда
`ExecReload` юнита systemd — в контейнере не работает: ей нужны `RUNTIME_DIRECTORY` и `MAINPID`,
которые задаёт systemd. Ключ, который меняют без пересоздания контейнера, задают файлом (§3.5).

`HEALTHCHECK` в образе нет: в `distroless` нет ни шелла, ни `curl`, а подкоманды «проверь себя» у
бинаря нет — подкоманд ровно пять (`architecture.md` §6). Пробы `/healthz` и `/readyz` выполняет
оркестратор снаружи, HTTP-запросом на порт `9090`.

### 3.3. compose: standalone

Файл кладётся в корень репозитория как `compose.yaml` — `build` собирает образ из него же; там, где
образ уже собран (`make package/docker`) или взят из реестра, секцию `build` можно убрать.

```yaml
# compose.yaml: standalone — один контейнер, история в томе
services:
  push:
    image: bsetup-pushd:local
    build:
      context: .
      dockerfile: build/package/Dockerfile
    ports:
      - "8080:8080"            # подписка — наружу
      - "127.0.0.1:9010:9010"  # публикация — только хосту (NFR-21)
      - "127.0.0.1:9090:9090"  # /healthz, /readyz, /metrics
    volumes:
      - push-data:/var/lib/bsetup-pushd
    environment:
      BSPUSH_TENANT_DEFAULT_KEY: ${BSPUSH_TENANT_DEFAULT_KEY:?задайте ключ подписи портала}
      GOMEMLIMIT: 900MiB
    mem_limit: 1g
    stop_grace_period: 45s
    restart: unless-stopped
volumes:
  push-data:
```

### 3.4. compose: связка с Redis

```yaml
# compose.yaml: связка с Redis — шина, присутствие и история в Redis
services:
  push:
    image: bsetup-pushd:local
    build:
      context: .
      dockerfile: build/package/Dockerfile
    ports:
      - "8080:8080"
      - "127.0.0.1:9010:9010"
      - "127.0.0.1:9090:9090"
    environment:
      BSPUSH_TENANT_DEFAULT_KEY: ${BSPUSH_TENANT_DEFAULT_KEY:?задайте ключ подписи портала}
      BSPUSH_SERVER_MODE: single
      BSPUSH_STORE_DRIVER: redis
      BSPUSH_STORE_DSN: redis://redis:6379/0
      BSPUSH_BUS_DSN: redis://redis:6379/0
      BSPUSH_PRESENCE_DSN: redis://redis:6379/1
      GOMEMLIMIT: 900MiB
    depends_on:
      redis:
        condition: service_healthy
    mem_limit: 1g
    stop_grace_period: 45s
    restart: unless-stopped
  redis:
    image: redis:7-alpine
    command: ["redis-server", "--appendonly", "yes"]
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 2s
      retries: 30
    volumes:
      - redis-data:/data
    restart: unless-stopped
volumes:
  redis-data:
```

Режим `single` переводит шину и присутствие на Redis, `BSPUSH_STORE_DRIVER` — и историю: тома под
базу у `push` нет, состояние живёт в Redis, и `appendonly` сохраняет его через перезапуск. Политика
вытеснения Redis по умолчанию — `noeviction`, хранилищу она годится (§2.4); `allkeys-*` — отказ при
старте. Присутствие — в базе `1`, отдельно от ключей истории; номер базы шины ни на что не влияет
([configuration.md](configuration.md) §5).

`BSPUSH_*` переопределяют ключи конфигурации образа — любой скалярный ключ TOML, кроме `id`
арендатора, переопределим переменной окружения с префиксом `BSPUSH_` (путь ключа в верхнем регистре
через `_`: `[store].dsn` → `BSPUSH_STORE_DSN`, `[security].algo` → `BSPUSH_SECURITY_ALGO`). Слушатель
`[[listener]]` переопределяется по индексу, считая от 0 в порядке объявления в файле
(`BSPUSH_LISTENER_0_ADDRESS`), арендатор `[[tenant]]` — по `id` в верхнем регистре, где `.` и `-`
заменены на `_`: ключ арендатора `default` — `BSPUSH_TENANT_DEFAULT_KEY`, `portal-a` —
`BSPUSH_TENANT_PORTAL_A_KEY` ([configuration.md](configuration.md) §6). Добавить или убрать
слушателя или арендатора через переменные окружения нельзя — их всегда определяют файлы.

Оба файла проверяет `make test/compose` (`test/compose/run.sh`, job `compose` в CI): блоки
извлекаются из этого раздела по первой строке, `docker compose config` их принимает, `up` поднимает,
`/healthz` отвечает, а публикация на `127.0.0.1:9010` доходит до подписчика на `8080` — и из истории,
и живьём.

### 3.5. Ключ подписи из Docker secrets

Значение `BSPUSH_TENANT_DEFAULT_KEY` видно каждому, кто может выполнить `docker inspect`, и лежит в
`.env` рядом с файлом compose. Ключ, которого там быть не должно, отдают Docker secret: секрет
монтируется в контейнер файлом `/run/secrets/<имя>`, а переменная `BSPUSH_TENANT_DEFAULT_KEY_FILE`
называет арендатору `default` этот файл вместо ключа — в `docker inspect` виден только путь
(`tenant[].key_file`, [configuration.md](configuration.md) §5, [ADR-0069](adr/0069-key-file.md)).
Секции `build` в файле нет: образ `bsetup-pushd:local` собирают заранее (`make package/docker`) или
берут из реестра, подставив его имя в `image`.

```yaml
# compose.yaml: standalone, ключ подписи — Docker secret
services:
  push:
    image: bsetup-pushd:local
    ports:
      - "8080:8080"
      - "127.0.0.1:9010:9010"
      - "127.0.0.1:9090:9090"
    volumes:
      - push-data:/var/lib/bsetup-pushd
    secrets:
      - push-key
    environment:
      BSPUSH_TENANT_DEFAULT_KEY_FILE: /run/secrets/push-key
      GOMEMLIMIT: 900MiB
    mem_limit: 1g
    stop_grace_period: 45s
    restart: unless-stopped
secrets:
  push-key:
    file: ./push-key.txt   # pull.signature_key портала одной строкой
volumes:
  push-data:
```

- **Файл ключа** — ключ портала одной строкой. Один концевой перевод строки (`\n` или `\r\n`)
  срезается; вторая строка или `\r` — отказ при старте; остальные байты — ключ как есть: пробелы по
  краям не обрезаются. Путь в переменной — только абсолютный.
- **Права.** Compose без swarm монтирует файл секрета как есть, с владельцем и правами хоста, а
  процесс образа работает от uid 65532 и обязан файл прочитать:
  `sudo chown 65532 push-key.txt && sudo chmod 0400 push-key.txt`. Совет верен для Docker без
  `userns-remap` и не в режиме rootless: с переназначением пользователей uid 65532 контейнера — другой
  uid на хосте, и владельцем файла ставят его. Поля `uid`, `gid` и `mode` длинной записи секрета
  compose вне swarm не применяет — права задаёт только сам файл. Нечитаемый файл — отказ при старте
  `арендатор "default": key_file = "/run/secrets/push-key": файл не читается: permission denied`;
  отказ называет путь и причину, но не содержимое файла. В swarm секрет создают
  `docker secret create` и объявляют `external: true`; читать его процессу swarm даёт по умолчанию.
- **Одно из двух.** `BSPUSH_TENANT_DEFAULT_KEY` вместе с `BSPUSH_TENANT_DEFAULT_KEY_FILE` — отказ
  при старте, а не выбор одной из них: у портала `default` образа ключ пуст, и ключ задаёт ровно
  одна переменная.
- **Арендатор не `default`** — переменная `BSPUSH_TENANT_<ID>_KEY_FILE` по его `id` (§3.4); файл
  порталов в смонтированном `tenants.d` может назвать файл ключа и сам — `key_file` в `[[tenant]]`.
- **Смена ключа без пересоздания** — новый ключ в файл секрета и `docker kill -s HUP` (§3.2):
  `key_file` читается заново при каждом перечитывании. Compose вне swarm монтирует файл секрета
  привязкой к самому файлу, поэтому его правят на месте: файл, заменённый переименованием (так
  сохраняют многие редакторы), в контейнер не доходит — там остаётся прежний.

## 4. Пакеты DEB для Debian 12 и 13

| Файл в пакете | Путь | Роль |
|---|---|---|
| бинарь | `/usr/bin/bsetup-pushd` | сам сервер, статический |
| юнит | `/usr/lib/systemd/system/bsetup-pushd.service` | из раздела 2.3 |
| conffile | `/etc/bsetup-pushd/config.toml` | основной файл, который не правят (§2.2): `include` фрагментов `conf.d`, пара слушателей на loopback, доверенный nginx, `[tenants] include` порталов `tenants.d`, путь к базе SQLite; остальное — умолчания режима `standalone`; нетронутый апгрейд заменяет молча |
| conffile | `/etc/logrotate.d/bsetup-pushd` | только для файлового sink, см. ниже |
| пресеты | `/usr/share/bsetup-pushd/examples/*.toml` | справочные копии пресетов репозитория, кроме `dev.toml` |
| образцы фрагментов | `/usr/share/bsetup-pushd/examples/conf.d/*.toml` | `bitrix-env.toml` — восемь слушателей оригинала (FR-46); копируется в `/etc/bsetup-pushd/conf.d/` (раздел 7) |
| образцы порталов | `/usr/share/bsetup-pushd/examples/tenants.d/*.toml` | `example.toml` — портал без ключа; копируется в `/etc/bsetup-pushd/tenants.d/` |
| подавления lintian | `/usr/share/lintian/overrides/bsetup-pushd` | сознательные замечания `lintian` с причиной у каждого (§4.2) |
| лицензия | `/usr/share/doc/bsetup-pushd/copyright` | DEP-5: исходники bsetup-pushd — MIT, текст — дословная копия `LICENSE`; отсылка к лицензиям вкомпилированных модулей |
| сторонние лицензии | `/usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES` | тексты лицензий и уведомлений (NOTICE) стандартной библиотеки Go и каждого вкомпилированного модуля, для MPL-2.0 — ссылка на исходный код версии (`make licenses`) |
| changelog | `/usr/share/doc/bsetup-pushd/changelog.Debian.gz` | версия и дистрибутив пакета |

`Depends:` только `passwd` — из него `postinst` берёт `useradd`, — и больше ничего. Пакета `adduser`
в зависимостях нет намеренно: в базовой установке Debian 13 его нет вовсе, и `dpkg -i` на чистой
системе без сети отказал бы разрешением зависимости; у `passwd` `Priority: required`, он есть в
обоих дистрибутивах. Бинарь собран с `CGO_ENABLED=0`: ни `libsqlite3`, ни клиентских библиотек СУБД,
ни какого-либо динамического рантайма, кроме ядра ОС.

Это прямая противоположность оригиналу: `%post` его RPM вызывает `npm install --omit=dev`, то есть
зависимости Node тянутся из сети **на боевой машине в момент установки** —
на изолированном от интернета проде это либо
отдельный шаг подготовки зеркала npm, либо установка не проходит вовсе. У DEB-пакета `bsetup-pushd`
устанавливать заведомо нечего, кроме файлов из самого пакета (NFR-28).

Что делают maintainer-скрипты:

| Скрипт | Аргумент dpkg | Действие |
|---|---|---|
| `postinst` | `configure` | заводит системную группу и пользователя `bsetup-pushd` (группу — отдельно и только если её нет), ставит основному файлу группу сервиса и права `0640` (удалённый администратором — пропускает), заводит `conf.d` и `tenants.d` — `2750 root:bsetup-pushd`; при первой установке, если в `tenants.d` нет ни одного `*.toml`, пишет портал `default` со случайным ключом; заводит `/var/lib/bsetup-pushd` и `/var/log/bsetup-pushd`; делает `daemon-reload`, включает юнит по правилам `dh_installsystemd`; первая установка и повторная после удаления без вычистки запускают сервис — отказ старта проваливает установку, — апгрейд работающего сервиса проверяет конфигурацию новым бинарём и делает `try-restart`: отказ проверки или перезапуска проваливает настройку (§4.2); им же печатает, работает ли сервис, а если портал создан, — где ключ и что с ним делать |
| `prerm` | `remove`, `deconfigure` | останавливает сервис; на `upgrade` не трогает его вовсе |
| `postrm` | `remove` | маскирует юнит — ссылки автозапуска остаются для повторной установки, а по маске `postinst` её узнаёт; данные, фрагменты и порталы остаются на месте |
| `postrm` | `purge` | удаляет `conf.d` и `tenants.d` с ключами порталов, `/var/lib/bsetup-pushd` и `/var/log/bsetup-pushd`, снимает ссылки, маску и состояние юнита; conffiles вычищает сам dpkg, `/etc/default/bsetup-pushd` администратора не трогает, а файлы, которые администратор положил в `/etc/bsetup-pushd` сам (пару TLS в `tls/`, §8.4), оставляет вместе с каталогом |

**Сервис работает сразу после установки**
([ADR-0073](adr/0073-package-generates-default-tenant-and-starts.md), NFR-34). Первая установка
создаёт портал `default` — `/etc/bsetup-pushd/tenants.d/default.toml` с ключом из 32 случайных байт
`/dev/urandom` (64 знака hex), `0640 root:bsetup-pushd` — и запускает сервис на паре
`127.0.0.1:8010` и `127.0.0.1:9010`. Файл пишется, только если в `tenants.d` нет ни одного
`*.toml`, и существующий не перезаписывается никогда. Вывод установки и комментарий файла говорят,
что сделать с ключом: вписать его в настройки модуля pull портала (`pull.signature_key` в
`.settings.php` или страница настроек модуля) либо заменить в файле ключом портала и выполнить
`systemctl reload bsetup-pushd`. Пустой ключ по-прежнему не стартует
([ADR-0006](adr/0006-require-signing-key.md)): случайный ключ не молчит — установка называет его
файл, и до правки портал получает `4010` на подписи, как при любом рассинхроне ключа (раздел 6).

Включение — по правилам `dh_installsystemd`, через `deb-systemd-helper`: первая установка юнит
включает, апгрейд — только если его не отключал администратор. Запуск — `deb-systemd-invoke start`,
который уважает `policy-rc.d`: где тот запрещает службы (образы, chroot) или systemd не работает,
установка проходит, а вывод говорит, почему сервис не запущен и как его запустить. Так же — с
юнитом, который администратор отключил до удаления пакета: повторная установка его не включает, и
`deb-systemd-invoke` отключённый юнит не запускает. Сервис, который при
установке не стартовал, проваливает её: `postinst` печатает отсылку к `journalctl -u bsetup-pushd`
и частую причину — порты `8010` и `9010` заняты другим push-сервером, обычно оригинальным
`push-server` bitrix-env, — и пакет остаётся ненастроенным. Его останавливают до установки (раздел
7); после исправления — `dpkg --configure -a`.

Повторная установка после `dpkg -r` — тоже установка с нуля, хотя dpkg передаёт ей версию прежней
настройки, как апгрейду: удаление остановило сервис, и `try-restart` апгрейда его бы не поднял.
`postinst` узнаёт её по маске, которую оставил `postrm remove`
(`/var/lib/systemd/deb-systemd-helper-masked/bsetup-pushd.service`), и запускает сервис так же, как
при первой установке, — с тем же отказом и теми же сообщениями. Порталы, пережившие удаление,
остаются как есть; портал `default` создаётся, только если в `tenants.d` не осталось ни одного
`*.toml`.

Отказ старта — первой установки или повторной — оставляет метку
`/var/lib/bsetup-pushd/.postinst-start-pending` (каталог): `postinst` ставит её до попытки, а
снимает любая удачная настройка. По ней `dpkg --configure -a` после исправления запускает сервис,
хотя версию прежней настройки получает, как апгрейд, — и перед запуском снимает с юнита состояние
`failed` (`deb-systemd-invoke reset-failed`): иначе systemd 257 (Debian 13) в первую минуту после
отказа отверг бы старт как слишком частый. Юнит при этом не маскируется — `systemctl start` после
освобождения порта работает и сам. Запрет `policy-rc.d` — не отказ: запуск вручную вывод установки
уже назвал. Вычистка удаляет метку вместе с `/var/lib/bsetup-pushd`.

Учётная запись `bsetup-pushd` при удалении и вычистке не удаляется: за ней могут остаться файлы вне
каталогов пакета, а освобождённый uid достался бы вместе с ними следующему системному пользователю.

`logrotate`-шаблон применяется только когда администратор сам включил файловый sink логов:

```
# /etc/logrotate.d/bsetup-pushd
#
# Применяется только когда администратор сам включил файловый sink логов: по
# умолчанию логи идут в stdout и уходят в journald, где ротацией занимается
# сам journald.
#
# copytruncate, а не сигнал в postrotate: сервер не переоткрывает файл лога по
# сигналу — SIGHUP у него перечитывает конфигурацию, — поэтому безопаснее
# мириться с секундной гонкой на подрезании, чем заводить ради пути, который
# по умолчанию не используется, отдельный сигнал.
/var/log/bsetup-pushd/*.log {
    daily
    rotate 14
    compress
    delaycompress
    missingok
    notifempty
    copytruncate
}
```

`copytruncate`, а не `postrotate`-сигнал: сервер не переоткрывает файл лога по сигналу — `SIGHUP` у
него перечитывает конфигурацию ([ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)), и
ротатор, пославший его, перечитывал бы её каждую ночь, — поэтому безопаснее мириться с секундной
гонкой на подрезании, чем изобретать переоткрытие файла. Дефолтный путь (stdout → journald) от этой
гонки свободен вовсе, поэтому он и выбран умолчанием.

### 4.1. Сборка пакетов

```bash
make package/deb                         # четыре пакета в dist/, версия — git describe
make package/deb VERSION=1.2.0           # явная версия
make release                             # выпуск из тега vX.Y.Z[-пре]: всё в dist/release/<версия>/
```

Цель кросс-собирает статический бинарь под каждую архитектуру (`make build/linux`) и запечатывает
дерево пакета `dpkg-deb`; исходного пакета Debian (`.dsc`) не появляется — почему, разобрано в
[ADR-0030](adr/0030-deb-from-staged-tree.md). `dpkg-deb` берётся из образа Debian того же
дистрибутива, закреплённого по digest: у разработчика и в CI он один, и пакет одного коммита
совпадает байт в байт ([ADR-0047](adr/0047-release-from-tag.md)). Дерево уходит в контейнер
архивом через стандартный ввод, а не монтированием, поэтому сборка работает из любого каталога,
в том числе не расшаренного в Docker на macOS. Машине без Docker — `DEB_SEAL=local` и системный
`dpkg-deb`.

Один и тот же бинарный артефакт годится для Debian 12 и 13 — у него нет динамических зависимостей,
которые могли бы разойтись между `bookworm` и `trixie`, — и это ровно тот файл, что уходит в выпуск
(`bsetup-pushd-<версия>-linux-<арх>`). Пакеты различаются только ревизией, несущей кодовое имя
дистрибутива:

```
dist/bsetup-pushd_1.0.0-1~bookworm1_amd64.deb
dist/bsetup-pushd_1.0.0-1~bookworm1_arm64.deb
dist/bsetup-pushd_1.0.0-1~trixie1_amd64.deb
dist/bsetup-pushd_1.0.0-1~trixie1_arm64.deb
```

Версия пакета выводится из версии продукта — той же строки, что печатает `bsetup-pushd version`:
`1.0.0` → `1.0.0-1~bookworm1`, кандидат `1.0.0-rc.1` → `1.0.0~rc.1-1~bookworm1` (`~` сортируется
раньше пустоты, и кандидат младше выпуска). Ревизию дистрибутива показывает `dpkg -s bsetup-pushd`,
сам бинарь печатает версию продукта — одну на пакетах обоих дистрибутивов и в образе. Порядок
сортировки версий dpkg делает апгрейд дистрибутива безболезненным: `bookworm` сортируется раньше
`trixie`, значит пакет trixie старше пакета bookworm той же версии.

RPM для el9 пока не делаем.

### 4.2. Апгрейд, conffile и lintian

`/etc/bsetup-pushd/config.toml` пакета не правят (§2.2): правки администратора живут во фрагментах
`conf.d` и в порталах `tenants.d` — каталогах, которые пакет не несёт и апгрейд не трогает, — а
переменные — в `/etc/default/bsetup-pushd`, которого у пакета нет вовсе. Нетронутый conffile dpkg на
апгрейде заменяет новым молча, даже если тот изменился, — вопроса нет. Всё, что в conffile не
названо, — умолчания режима `standalone`, которые приходят с бинарём. dpkg спрашивает, только если
conffile изменился и у администратора, и в новом пакете; изменение conffile'а в новой версии —
осознанное решение: его суммы держит тест (`TestConffilesStayTheSameBetweenVersions`), а заметки к
выпуску его называют.

Если администратор всё же правил conffile, а версия его изменила (об этом скажут заметки к
выпуску), неинтерактивная установка — Ansible, unattended-upgrades, скрипт без tty — обязана
сказать dpkg, чей файл оставить; иначе `dpkg` отказывает с «end of file on stdin at conffile
prompt», и пакет остаётся недонастроенным:

```bash
DEBIAN_FRONTEND=noninteractive apt-get install -y \
  -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold ./bsetup-pushd_<версия>.deb
# или напрямую
dpkg -i --force-confdef --force-confold bsetup-pushd_<версия>.deb
```

Правка администратора остаётся на месте, файл новой версии ложится рядом как
`config.toml.dpkg-dist` — его сравнивают с действующим вручную, а правку переносят во фрагмент
`conf.d` и возвращают conffile пакета: следующий апгрейд снова пройдёт молча.

**Перезапуск на апгрейде — после проверки конфигурации новым бинарём**
([ADR-0074](adr/0074-upgrade-checks-config-before-restart.md), NFR-32). Работающий сервис `postinst`
перезапускает (`deb-systemd-invoke try-restart`) только после того, как новый бинарь принял
конфигурацию. Проверка — та же команда, что `ExecStartPre` юнита, с его пользователем и файлом
окружения:

```bash
systemd-run --pipe --wait --quiet --collect -p RuntimeMaxSec=90 \
  -p User=bsetup-pushd -p EnvironmentFile=-/etc/default/bsetup-pushd \
  /usr/bin/bsetup-pushd config -config /etc/bsetup-pushd/config.toml </dev/null >/dev/null
```

Перечень файлов и порталов, который печатает `config`, в выводе apt не нужен и подавлен;
предупреждения и отказ идут в stderr и видны. `--collect` выгружает временный юнит проверки и после
отказа — иначе он оставался бы в `failed`, и `systemctl is-system-running` отвечал бы `degraded`
до перезагрузки; журнал проверку сохраняет. Срок проверки — 90 секунд, как `TimeoutStartSec`, в
котором юнит прогоняет `ExecStartPre`; оборванная по сроку — тоже отказ, а причину `--quiet` тогда
не печатает: сообщение об отказе об этом говорит. Остановленный сервис апгрейд не трогает и не
проверяет: конфигурацию проверит `ExecStartPre`, когда его запустят. Исходы:

- **конфигурация отвергнута** — перезапуска нет, работает прежний процесс; вывод apt называет
  причину и «новая версия bsetup-pushd не принимает конфигурацию», настройка завершается ошибкой, и
  пакет остаётся недонастроенным (`iF` в `dpkg -l`). Исправить конфигурацию, затем
  `dpkg --configure -a`: проверка повторится, и сервис перезапустится на новой версии (§9);
- **перезапуск не удался** — новый процесс не поднялся, сервис не работает; настройка завершается
  ошибкой с отсылкой к `journalctl -u bsetup-pushd` и `systemctl status bsetup-pushd`. После
  исправления `dpkg --configure -a` запускает сервис: метка
  `/var/lib/bsetup-pushd/.postinst-restart-pending`, оставленная отказом, велит повтору снять с
  юнита `failed` (`deb-systemd-invoke reset-failed`) и запустить его `start`, а не `try-restart`,
  который остановленный сервис не поднял бы (§9). Юнит, который администратор отключил,
  `deb-systemd-invoke start` не запускает: повтор тогда проходит и говорит, что сервис не запущен и
  как его запустить вручную, — отключение уважается;
- **`policy-rc.d` отвечает 101** (образы, chroot, развёртывание с запретом служб) —
  `deb-systemd-invoke` перезапуск пропускает, печатая об этом строку, и отвечает `0`; апгрейд
  проходит, а вывод говорит, что работает прежний процесс и новая версия начнёт работу после
  `systemctl restart bsetup-pushd`. Конфигурацию проверка смотрит и тут: отвергнутая — та же ошибка
  настройки, иначе этот перезапуск уронил бы сервис.

Проверка видит не всё, что видит юнит:

- **дроп-ины юнита** ей не передаются: команда проверки собрана из юнита пакета, а не из того, что
  systemd собрал с дроп-инами. `Environment=`, другой `User=`, ещё один `EnvironmentFile=`,
  `ExecStart` с другим `-config` — проверка смотрит не ту конфигурацию, что юнит. Отвергнутое
  юнитом, но принятое проверкой роняет уже перезапуск — видимо, вторым исходом выше;
- **`LoadCredential=`** — `$CREDENTIALS_DIRECTORY` у проверки нет, и `key_file` оттуда она
  отвергает ложно: перезапуска нет, причина в выводе — безопасно, но так на каждом апгрейде.
  Переменные держат в `/etc/default/bsetup-pushd`, настройки — в `conf.d` и `tenants.d`, а ключ —
  в `key` портала или в `key_file` с файлом, который читает пользователь сервиса;
- **песочница юнита** — `key_file` в `/home` или `/tmp` проверку проходит, а под `ProtectHome=` и
  `PrivateTmp=` юнита не читается: отказ перезапуска, видимо;
- **таблица арендаторов** (`tenants.source` ∈ `{sql, both}`) — база проверкой не открывается:
  строка, нарушающая правила режима, — второй портал обычного режима без `publish_auth`, секрет
  `basic` короче 32 байт, `client_id` облачного арендатора не хеш лицензии, — проверку проходит, а
  новый процесс отвергает её при старте, как вторым исходом выше. Работающий процесс видит такую
  строку при перезагрузке таблицы: запись `error` каждый период перечитывания и прежний набор
  арендаторов (§10, [ADR-0074](adr/0074-upgrade-checks-config-before-restart.md),
  [ADR-0075](adr/0075-publish-auth-per-tenant.md)).

`lintian` по пакетам чист, кроме трёх сознательных замечаний — они подавлены файлом
`/usr/share/lintian/overrides/bsetup-pushd` с причиной и указателем на файл у каждого: статический
бинарь (NFR-27), отсутствие man-страницы (справка — `bsetup-pushd -h`) и права `0640` у основного
файла (NFR-22). Запуском и остановкой юнита maintainer-скрипты управляют через `deb-systemd-invoke`,
автозапуском — через `deb-systemd-helper` по правилам `dh_installsystemd`; оба из
`init-system-helpers`, который в bookworm и trixie `Essential: yes`, — зависимость сверх `passwd` не
нужна. `systemctl` остаётся для `daemon-reload` и для `is-active`, который только спрашивает:
работает ли сервис после установки и проверять ли на апгрейде конфигурацию перед перезапуском.
Проверка — `make lint/deb`.

## 5. Интеграция с nginx

**Маршрут `/bitrix/pub/` обязан быть закрыт от внешней сети.** Публикация — доверенный маршрут
(FR-08): сервер не требует подписи получателей от того, кто на него пишет, — только длину
идентификатора канала (FR-11). Это осознанный выбор модели доверия, а не дыра: доверие переносится
на сетевой периметр. Если `/bitrix/pub/` доступен снаружи, кто угодно пишет в любой приватный канал
без единой подписи — сообщение о заказе, чужой чат, что угодно. Оригинал держал этот маршрут только
на внутреннем адресе (`<cluster_web_server>:8895`, не на публичном домене вовсе); замена обязана
повторить это буквально: отдельный `server`-блок на внутреннем интерфейсе/адресе плюс `allow`/`deny`
по CIDR ([NFR-20](requirements.md), [NFR-21](requirements.md)) — оба рубежа одновременно, не один
вместо другого. По умолчанию маршрут публикации защищён только этой сетевой изоляцией: один портал на
машине — принятый компромисс, публиковать в него может любой, кто достаёт до `pub` (сценарий 1,
раздел 12). Второй рубеж на уровне приложения объявляется явно: у арендатора обычного режима —
`publish_auth = "basic"` (портал называет себя логином `id` и доказывает право паролем,
раздел 12, сценарии 2 и 3), в облачном режиме `server.cloud_mode` — подпись каждой публикации
(сценарии 4 и 5). Один nginx и одна сеть на несколько порталов разных владельцев без него
изоляции не дают.

Раскладка повторяет шаблоны роли `push-server` bitrix-env: upstream'ы `nodejs_sub` и `nodejs_pub`
(`nginx-rtc-im_settings.conf.j2`), один набор `location` подписки и `/bitrix/rest/`
(`im_subscrider.conf`), который подключается и в server-блок портала, и в server-блок мобильных
портов 8893/8894, и внутренний блок на 8895 с публикацией (`nginx-rtc-server.conf.j2`). Upstream'ы
— по одному серверу: пара слушателей пакета, `127.0.0.1:8010` и `127.0.0.1:9010` (§2.2), — и пакет
с этим nginx работает без правки обоих. У nginx, который настроила роль bitrix-env, upstream'ов
восемь — порты оригинала; ему отвечает образец фрагмента `conf.d/bitrix-env.toml`, и менять такой
nginx не нужно (раздел 7). Блоки ниже — для установки с нуля и для сверки.

```nginx
# http { ... }
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream nodejs_sub {
    keepalive 1024;
    server 127.0.0.1:8010;
}

upstream nodejs_pub {
    keepalive 1024;
    server 127.0.0.1:9010;
}
```

```nginx
# bx/conf/im_subscrider.conf: подписка и /bitrix/rest/ — в server-блок портала и в 8893/8894
location ^~ /bitrix/subws/ {
    proxy_pass http://nodejs_sub/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_max_temp_file_size 0;
    proxy_read_timeout 43800s;   # долгоживущий WS; сервер сам пингует раз в 120 с
    proxy_send_timeout 43800s;
}

location ^~ /bitrix/sub/ {
    proxy_pass http://nodejs_sub/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_max_temp_file_size 0;
    proxy_read_timeout 60s;      # long-polling: сервер сам не держит дольше 40 с (FR-13)
}

location ^~ /bitrix/rest/ {
    proxy_pass http://nodejs_pub/bitrix/rest/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    client_max_body_size 2m;     # больше limits.max_payload: лишнее отвергает сам сервер
    proxy_read_timeout 10s;
}
```

```nginx
# server-блок портала (TLS-домен): подписка и /bitrix/rest/ — и ничего доверенного
server {
    listen 443 ssl;
    server_name portal.example.com;

    ssl_certificate     /etc/nginx/tls/portal.example.com.crt;
    ssl_certificate_key /etc/nginx/tls/portal.example.com.key;

    include bx/conf/im_subscrider.conf;

    # ...остальные location портала
}
```

```nginx
# мобильные порты 8893/8894: тот же набор location, остальное — запрещено
server {
    listen 8893;
    listen 8894 ssl;
    server_name _;

    ssl_certificate     /etc/nginx/tls/portal.example.com.crt;
    ssl_certificate_key /etc/nginx/tls/portal.example.com.key;

    include bx/conf/im_subscrider.conf;

    location / {
        deny all;
    }
}
```

```nginx
# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется
server {
    listen 10.0.0.5:8895;
    server_name _;

    location ^~ /bitrix/pub/ {
        allow 127.0.0.1;
        allow 10.0.0.0/24;       # сеть web-узлов, не 0.0.0.0/0
        deny all;
        proxy_pass http://nodejs_pub/bitrix/pub/;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_ignore_client_abort on;   # PHP не ждёт ответа — см. ниже
        client_max_body_size 2m;        # больше limits.max_payload: лишнее отвергает сам сервер
        proxy_read_timeout 5s;
    }

    location / {
        deny all;
    }
}
```

Четыре правила, которые блоки держат и которые легко потерять при переносе:

- **`X-Forwarded-For` выставляет каждый `location`.** Без заголовка сервер видит адресом клиента
  nginx, и журнал, метрики и ограничитель частоты (FR-36) считают всех клиентов одним
  (`$proxy_add_x_forwarded_for` дописывает адрес клиента к цепочке, а сервер читает её справа
  налево до первого недоверенного, [ADR-0045](adr/0045-bounded-client-resources.md)). Адрес nginx
  обязан быть в `security.trusted_proxies` — в конфигурации пакета и во фрагменте bitrix-env это
  `127.0.0.1/32`; nginx на другом хосте — его адрес туда же, фрагментом `conf.d`. Заголовку от
  клиента, пришедшего не из доверенной сети, сервер не верит вовсе (NFR-20). К доступу на
  `/bitrix/pub/` список отношения не имеет: это сети прокси, которым верят в адресе клиента, а не
  источники, допущенные к публикации.

  В список входят адреса самих прокси — nginx и балансировщиков, — а не сеть, где они стоят.
  Сервер верит заголовку любого пира из списка, поэтому клиент из доверенной сети (интранет офиса,
  соседняя машина в той же `10.0.0.0/8`) подменяет `X-Forwarded-For` и выбирает себе адрес: журнал
  пишет выдуманный, ограничитель частоты (FR-36) и предел соединений на адрес
  ([ADR-0056](adr/0056-connection-limits.md)) считают каждый новый адрес новым клиентом. Пресет
  `cluster` доверяет `10.0.0.0/8` как примеру — в бою сузьте список до `/32` (`/128`) каждого
  прокси.
- **`proxy_pass` с URI в prefix-`location`.** С путём в `proxy_pass` nginx передаёт серверу
  нормализованный путь — `..`, `%2e%2e` и `//` уже разобраны, — и запрос `/bitrix/pub/../rest/`,
  выбравший открытый наружу `location /bitrix/rest/`, приходит на сервер как `/bitrix/rest/`, а не
  как доверенная публикация. Сервер такой путь отвергает и сам
  ([ADR-0033](adr/0033-canonical-request-target.md)) — это второй рубеж для конфигураций, где путь в
  `proxy_pass` невозможен (regex-`location` шаблонов bitrix-env).
- **8893/8894 повторяют `im_subscrider` bitrix-env.** Порты — для `path_to_mobile_listener` и
  `path_to_mobile_listener_secure` (`http://<домен>:8893/bitrix/sub/`, раздел 6), и за ними тот же
  набор путей, что на домене портала: `/bitrix/sub/`, `/bitrix/subws/`, `/bitrix/rest/`, остальное —
  `403`. Блок с `location /` и `proxy_pass …/bitrix/subws/` удваивал бы путь и отвечал бы на
  апгрейд `400`.
- **`client_max_body_size` больше `limits.max_payload`.** Умолчание nginx — 1 МиБ, ровно
  `max_payload`, и тело сверх предела nginx отвергал первым — своим `413` в HTML без CORS и без записи
  в журнале сервера. Предел nginx с запасом над `max_payload` оставляет решение
  серверу: `413` с CORS, запись «тело запроса больше предела» и метрика. Подняли `max_payload` —
  поднимите и `client_max_body_size` на `/bitrix/pub/` и `/bitrix/rest/`.

`/bitrix/sub/` уходит на сервер путём `/bitrix/subws/`, как в шаблоне bitrix-env (`rewrite` там, путь
в `proxy_pass` здесь), — но не потому, что сервер иначе запрос не принял бы: слушатель с `sub` в
`routes` регистрирует сразу оба пути, `paths.sub` и `paths.subws`, и long-polling по буквальному
`/bitrix/sub/` он тоже обслуживает. HTTP-маршруты он сравнивает по префиксу, WebSocket-апгрейд — точно
(FR-15). Два внешних пути нужны nginx: long-polling и WebSocket живут в разных `location` — с разным
`proxy_read_timeout` и разной обработкой `Connection`/`Upgrade`.

`proxy_ignore_client_abort on` на `/bitrix/pub/` — зеркало серверного поведения: ответ `200`
отдаётся до фактической записи в хранилище, PHP ставит таймаут чтения ответа в одну секунду и сам
ответ не разбирает ([ADR-0004](adr/0004-unconfirmed-publish.md)). Без этой директивы nginx считал бы
обрыв соединения клиентом сигналом остановить проксирование, что для fire-and-forget-публикации
избыточно и может оборвать её раньше, чем сервер успеет прочитать тело.

Конфиг из этого раздела проверяет `make test/nginx` (`test/nginx/run.sh`, job `nginx` в CI): блоки
извлекаются из документа по первой строке-комментарию, `nginx -t` их принимает, а запросы pull.js и
PHP через каждый блок доходят до сервера на конфигурации пакета как есть; тот же сценарий
прогоняется и на шаблонах bitrix-env (regex-`location` без пути в `proxy_pass`) перед сервером с
фрагментом bitrix-env, где обходы `..` отвергает сам сервер.

## 6. Интеграция с PHP-модулем pull

Блок `pull` в `.settings.php` сайта (или общий для всех сайтов, если инсталляция битрикса
единственная) — с теми же ключами, что ждёт оригинал; значения путей должны указывать на nginx
из раздела 5, а не на порты сервера напрямую:

```php
'pull' => array(
    'value' => array(
        'path_to_listener'                 => 'http://portal.example.com/bitrix/sub/',
        'path_to_listener_secure'          => 'https://portal.example.com/bitrix/sub/',
        'path_to_modern_listener'          => 'http://portal.example.com/bitrix/sub/',
        'path_to_modern_listener_secure'   => 'https://portal.example.com/bitrix/sub/',
        'path_to_websocket'                => 'ws://portal.example.com/bitrix/subws/',
        'path_to_websocket_secure'         => 'wss://portal.example.com/bitrix/subws/',
        'path_to_mobile_listener'          => 'http://portal.example.com:8893/bitrix/sub/',
        'path_to_mobile_listener_secure'   => 'https://portal.example.com:8894/bitrix/sub/',
        'path_to_publish'                  => 'http://10.0.0.5:8895/bitrix/pub/',
        'path_to_publish_web'              => 'http://portal.example.com/bitrix/rest/',
        'path_to_publish_web_secure'       => 'https://portal.example.com/bitrix/rest/',
        'nginx_version'                    => '4',
        'nginx_command_per_hit'            => '100',
        'nginx'                            => 'Y',
        'nginx_headers'                    => 'N',
        'push'                             => 'Y',
        'websocket'                        => 'Y',
        'signature_key'                    => '<ключ арендатора на сервере>',
        'signature_algo'                   => 'sha1',
        'guest'                            => 'N',
    ),
),
```

| Ключ `.settings.php` | Обязан совпадать с | Последствие рассинхрона |
|---|---|---|
| `signature_key` | `[[tenant]].key` арендатора этого портала; у однопортальной установки это `default` в `/etc/bsetup-pushd/tenants.d/default.toml` — его создаёт установка пакета, в Docker — переменная `BSPUSH_TENANT_DEFAULT_KEY` | все подписи невалидны: подписки получают `4010`, команды браузера на `/bitrix/rest/` — `4012` (подпись `CHANNEL_ID` соединения не сошлась, и публичного канала у него не остаётся, `compatibility.md` §3.5) |
| `signature_algo` | `[[tenant]].algo` арендатора, без него — `[security].algo` (по умолчанию `sha1`) | то же — алгоритм подписи расходится |
| `nginx_command_per_hit` | `[limits].max_channels_per_request` (по умолчанию `100`) | столько каналов PHP кладёт в `CHANNEL_ID` одного текстового `POST /pub/` (`CPullChannel::Send`, `pull_channel.php:570-592`); больше предела — `4018`, и публикация теряется: ответ `200` уже отдан ([ADR-0021](adr/0021-limits-on-text-publish.md)) |
| `limit_max_channels_per_request` (опция модуля, `pull/default_option.php`) | `[limits].max_channels_per_request` | столько получателей PHP кладёт в одно сообщение protobuf (`protobuftransport.php:243-262`); больше — `4018` |
| `limit_max_messages_per_request` | `[limits].max_messages_per_request` (по умолчанию `100`) | столько сообщений PHP кладёт в один `Request` (`protobuftransport.php:304-313`); больше — `4016` |
| `limit_max_payload` | `[limits].max_payload` (по умолчанию `1048576`) | PHP режет батч по `limit_max_payload − 200` байт; тело больше `max_payload` — `413` |
| `path_to_publish` | внутренний адрес из раздела 5, не публичный домен; у арендатора с `publish_auth = "basic"` — с логином `id` и паролем в адресе (раздел 12) | при указании публичного домена маршрут публикации перестаёт быть закрытым — прямое нарушение требования раздела 5; без пароля у `basic`-арендатора каждая публикация получает `4026`, и портал этого не видит |
| `nginx_version` | протокол v4 (`'4'`) | значение фиксировано — сервер не реализует v5 (JSON-RPC/JWT) и отвергает запросы с `token=` или `jsonRpc=true` явно, с логом ([ADR-0011](adr/0011-reject-protocol-v5.md)) |
| `path_to_mobile_listener`/`path_to_mobile_listener_secure` | `http://<домен>:8893/bitrix/sub/` и `https://<домен>:8894/bitrix/sub/` — порты 8893/8894 раздела 5 | модуль `pull` в конфиг клиента этот адрес не отдаёт: его читает только проверка сайта (`site_checker.php:1930`), которая спрашивает доступность порта снаружи. Указывают мимо — проверка сайта сообщает о недоступном порте; доставку браузеру и мобильному приложению это не задевает |

Блок `pull` в `.settings.php` — только умолчания: `CPullOptions::GetDefaultOption` читает его через
`Configuration::getValue('pull')` (`pull/classes/general/pull_options.php:568-588`, pull 26.100) и
отдаёт значение лишь пока в базе портала нет сохранённого — каждый `CPullOptions::Get*` сначала
спрашивает опцию `COption`. Форма настроек модуля и методы `CPullOptions::Set*` пишут опции в базу, и
они перекрывают файл: правку `.settings.php`, которая «не действует», ищут сначала в форме. Облачный
режим (раздел 12) настраивается только опциями в базе.

`signature_key` — ровно тот же секрет, что в конфиге сервера: **это единственный общий секрет между
PHP и `bsetup-pushd`**, разойдясь — портал замолкает целиком, без единого доставленного сообщения.
Установка пакета создаёт портал `default` со случайным ключом (§4): его вписывают в
`signature_key` портала — в `.settings.php` или на странице настроек модуля pull, — либо в файл
вписывают ключ портала и делают `systemctl reload bsetup-pushd`.

При нескольких порталах на одном процессе у каждого свой `[[tenant]]` и свой ключ, и в
`.settings.php` именно этого портала должен стоять ключ именно его арендатора. Портал — файл в
`/etc/bsetup-pushd/tenants.d/` (имя любое, образец —
`/usr/share/bsetup-pushd/examples/tenants.d/example.toml`), добавляется без перезапуска —
`systemctl reload bsetup-pushd`:

```toml
# tenants.d/portal-a.toml — портал А
[[tenant]]
id      = "portal-a"
hosts   = ["portal-a.example.com"]
key     = ""      # pull.signature_key портала А — в файле или переменной BSPUSH_TENANT_PORTAL_A_KEY
algo    = "sha1"
enabled = true
# client_id = "..."   # публикация портала с ?clientId=… в path_to_publish; браузер его не шлёт
```

С двумя и более порталами `hosts` нужны каждому, и порталу `default` тоже, — строкой в его
`tenants.d/default.toml`: браузер `clientId` не предъявляет, и без `hosts` его подписку называет
только префикс пути `/<id>/` (FR-64, FR-65); `client_id` называет публикацию портала.

Арендатор портала определяется по префиксу пути `/<id>/`, затем по Basic-логину доверенного
маршрута, затем — единственный арендатор берёт любой запрос, а при нескольких — по `clientId` из query и,
наконец, по заголовку `Host` ([architecture.md §5](architecture.md)); при определении по `Host` значение
`hosts` тенанта должно включать домен из `path_to_listener`/`path_to_publish_web`, иначе сервер отвечает
`4025` (неизвестный `clientId` — `4036`). Префикс и Basic — способ различить порталы там, где `Host` не
доходит (раздел 12).

Заголовок `Host` клиента доходит до сервера, только если nginx его передаёт: блоки раздела 5 ставят
`proxy_set_header Host $host` в каждом `location`, а nginx роли bitrix-env — нет. Его
`location /bitrix/subws/` задаёт свои `proxy_set_header` без `Host`, и серверные `s1.conf` не
наследует, у 8893/8894 серверных нет вовсе — запрос уходит с умолчанием nginx `Host $proxy_host`,
именем upstream (`nodejs_sub`), а `/bitrix/sub/` и `/bitrix/rest/` домена портала — с
`Host $host:80` из `s1.conf`. Несколько порталов по `Host` за nginx роли поэтому не различаются
(`4025`) — им нужен nginx раздела 5; одного портала (единственный арендатор `default`) это не
касается вовсе. Вывод — по правилам наследования `proxy_set_header`, которые сценарий `bitrix-env`
`make test/nginx` подтверждает на `X-Forwarded-For` (раздел 7); прогона с двумя арендаторами за
nginx роли не было.

На маршруте `/bitrix/pub/` это работает иначе: `path_to_publish` указывает на внутренний адрес
слушателя (`http://10.0.0.5:8895/bitrix/pub/` в примере раздела 5), а не на публичный домен портала
— заголовок `Host` запроса публикации несёт этот внутренний адрес, а не домен ни одного из тенантов,
и определить арендатора по `Host` на этом маршруте невозможно. При нескольких порталах на одном
процессе публикацию поэтому нужно либо снабдить логином Basic в адресе
(`http://portal-a:<секрет>@127.0.0.1:890/bitrix/pub/`: логин — `id` арендатора, секрет доказывает
право публиковать; `publish_auth = "basic"`, раздел 12, сценарии 2 и 3), либо `?clientId=<id арендатора>`
в `path_to_publish` (арендатор определяется по `client_id` тенанта — он проверяется раньше `Host`,
см. выше), либо развести порталы по отдельным слушателям: свой `[[listener]]` с `pub` в `routes` на
арендатора, каждый на своём адресе, без общего upstream `nodejs_pub`. `clientId` и слушатель только
называют арендатора и права публиковать не доказывают: портал B, назвавший арендатора A, публикует в
него, если A не `basic`. Для одного портала на процессе (арендатор `default`) вопрос не встаёт —
выбирать между несколькими арендаторами не из чего.

В топологии bitrix-env ключ уже есть: bitrix-env хранит его как `SECURITY_KEY` в
`/etc/sysconfig/push-server-multi`, подставляет в конфиги процессов Node и пишет в `signature_key`
`.settings.php` портала. Юниту `bsetup-pushd` bitrix-env ничего не выставляет: значение
`SECURITY_KEY` переносится в `key` портала `default` — в `/etc/bsetup-pushd/tenants.d/default.toml`
вместо созданного установкой (раздел 7, шаг 3). Ключ, созданный установкой, в `.settings.php` —
путь для установок без bitrix-env.

## 7. Замена работающего оригинала

Схема хранилища своя ([architecture.md §2.2](architecture.md)), смешанный кластер «Go рядом с Node
на одном Redis» не поддерживается ([ADR-0001](adr/0001-compatibility-boundary.md)) — замена
выполняется переключением, а не постепенным вытеснением трафика. Порядок ниже — для типовой машины
bitrix-env: оригинал — восемь процессов `push-server-multi`, перед ними nginx роли `push-server`.
Шаги 2, 3 и 5 исполняет стенд приёмки — `make test/acceptance` (`test/acceptance/stand/run.sh`):
пакет под systemd в Debian 12, `WS_HOST` — адрес машины в сети стенда, а не петля, nginx роли
bitrix-env с upstream'ами на её hostname, затем клиенты pull.js и издатель в форме модуля `pull`.

1. **Остановка оригинала — до установки.** `systemctl stop push-server` (или `push-server-multi
   stop`) и следом `systemctl disable push-server` — иначе автозапуск при следующей перезагрузке
   снова поднимет оригинал на тех же портах. Установка запускает `bsetup-pushd` сразу, на портах
   `8010` и `9010` оригинала, и при занятых портах сервис не стартует — установка отказывает (§4).
   Смешанный кластер с оригиналом не поддерживается вовсе.
2. **Установка.** Пакет (раздел 4) ставится и запускает сервис на паре `127.0.0.1:8010` и
   `127.0.0.1:9010` с порталом `default` и случайным ключом в
   `/etc/bsetup-pushd/tenants.d/default.toml`.
3. **Ключ портала и порты оригинала.**
   - Ключ — значение `SECURITY_KEY` из `/etc/sysconfig/push-server-multi` — вписывается в `key`
     файла `/etc/bsetup-pushd/tenants.d/default.toml` вместо созданного: bitrix-env отдаёт ключ
     Node и Apache, а не юниту `bsetup-pushd` (раздел 6).
   - Порты оригинала — копия образца фрагмента:
     `cp /usr/share/bsetup-pushd/examples/conf.d/bitrix-env.toml /etc/bsetup-pushd/conf.d/`. В нём
     восемь слушателей на портах оригинала — шесть `sub` на `8010`–`8015` и два `pub`+`rest` на
     `9010`–`9011` (`push-server-multi` с `ID_SUB=5`, `ID_PUB=1`), — и nginx bitrix-env доходит до
     них без единой правки.
   - Адрес слушателей — `WS_HOST` того же файла. Фрагмент слушает `127.0.0.1`, умолчание
     оригинала; если роль bitrix-env переписала `WS_HOST` на внутренний адрес хоста, upstream'ы
     nginx смотрят туда: в копии `127.0.0.1` в адресах слушателей заменяют на `WS_HOST` и дописывают
     `"WS_HOST/32"` в `trusted_proxies` ([configuration.md](configuration.md) §4). О `pub` вне
     loopback без ограничителя частоты публикации `config` предупредит (NFR-35): в закрытой сети это
     принимают, иначе включают `limits.rate_limit_enabled` с `rate_limit_pub_rps`.
   - Проверка без запуска — с окружением и пользователем юнита (§8.4): `systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd
     -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml` — команда печатает
     прочитанные файлы и итоговые адреса: восемь строк `listener[n]` с `WS_HOST` и портом своего
     слушателя.
   - `systemctl restart bsetup-pushd`. Пути и порты совпали с тем, что уже проксирует nginx, —
     **конфиг nginx и `.settings.php` менять не нужно вовсе**: это главное практическое следствие
     сохранённого внешнего контракта. Сверять стоит одно — `X-Forwarded-For`: на `/bitrix/subws/` и
     мобильных 8893/8894 nginx роли передаёт заголовок клиента как есть (ниже, «Адрес клиента за
     nginx роли выбирает клиент»).

   Конфигурация пакета — режим `standalone`: история в SQLite, Redis не нужен вовсе. Хранилище на
   Redis самого bitrix-env не годится: тот настроен с `maxmemory-policy allkeys-lru`
   (`redis.conf.j2` роли), и `store.driver = "redis"` на нём отказывает при старте (§2.4); Redis под
   историю — отдельный экземпляр с `noeviction`. Для `single` и `cluster` на СУБД — права
   пользователя по §2.4: первый старт — с правами на DDL, дальше достаточно DML.
4. **Что происходит с историей и курсорами.** Хранилище оригинала не читается и не переносится:
   схема своя. У клиентов, уже открывших вкладку, на руках старый `mid` — 26 цифр, где первые 10 это
   `server:startdate` оригинала (момент первого запуска кластера, дата в прошлом). Новый сервер
   читает те же 26 цифр как курсор, где первые 10 — секунды unix-времени сообщения
   ([ADR-0002](adr/0002-message-id.md)), и старый курсор численно меньше любого нового `mid`:
   докачка по нему вернёт всё, что успело накопиться в новом (изначально пустом) хранилище, а не
   упадёт с ошибкой. Дальше клиент получает настоящий новый `mid` и продолжает штатно; теряется
   только то, что опубликовано в окне переключения, пока не работал ни один сервер.
5. **Проверка.** `bsetup-pushd version` — версия сборки. `curl -f http://127.0.0.1:9090/readyz` —
   хранилище доступно (служебный слушатель — на петле, `WS_HOST` его не касается).
   `journalctl -u bsetup-pushd _PID=$(systemctl show -p MainPID --value bsetup-pushd) -o cat | grep
   'процесс запущен'` — одна запись на процесс, а не на слушатель: восемь слушателей фрагмента
   поднимает один процесс, значит у процесса запись ровно одна, а не восемь
   ([ADR-0048](adr/0048-one-process-many-listeners.md)). Фильтр `_PID` оставляет записи
   работающего процесса: без него их две — процесса, запущенного установкой, и запущенного
   `restart` шага 3. В записи `version` — версия сборки, `uid` — вида `hostname-pid-суффикс`, а
   адреса восьми слушателей называют записи «слушатель поднят». `inspect -processes` здесь не
   поможет: реестр процессов режима `standalone` — в памяти процесса, и подкоманда со стороны его не
   видит (§8.3). В браузере — открыть портал и в DevTools убедиться, что WebSocket поднимается на
   `wss://…/bitrix/subws/` и держится (ping раз в 120 с); опубликовать тестовое сообщение штатным
   действием портала и увидеть его доставку. `journalctl -u bsetup-pushd` — нет записей уровня
   `error`, не растут `4025`/`4036` (рассинхрон `Host`/`clientId` арендаторов) и отклонения
   протокола v5 (несовместимый модуль pull).
6. **Откат.** Пакет оригинала не удалять сразу — оставить установленным, но остановленным, на время
   контрольного окна. При проблеме: `systemctl disable --now bsetup-pushd`, `systemctl enable --now
   push-server`. Данные оригинала за время пробы не тронуты: у него свой Redis, и он продолжает с
   того места, где был остановлен на шаге 1. Потеря при откате — уже у клиентов: их курсор теперь
   `mid` нового сервера, а он численно больше любого `mid` оригинала (первые 10 цифр — текущее время,
   а не дата первого запуска), и докачка оригинала по нему не находит ничего. Живые сообщения
   оригинал рассылает подписке без оглядки на курсор, а клиент переписывает курсор каждым полученным
   сообщением, поэтому теряется только докачка разрывов, случившихся до первой живой доставки после
   отката; сообщения, опубликованные в новый сервер за время пробы, в оригинал не попадают вовсе.

Остальное, что отличает эксплуатацию замены, — коротко:

- **`systemctl reload` применяет арендаторов, остальное — перезапуском.** Новый портал — файл в
  `tenants.d`, сменённый ключ, `hosts`, `enabled = false`, переменная `BSPUSH_TENANT_<ID>_*` в
  `/etc/default/bsetup-pushd` — вступает в силу по `systemctl reload bsetup-pushd`, без разрыва
  соединений остальных порталов ([ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)).
  Подкоманда `reload` юнита сначала проверяет набор файлов; при отказе `systemctl reload`
  завершается ошибкой, а процесс работает дальше с прежним набором. Новые запросы видят новый набор
  сразу; живая WebSocket-сессия удалённого, выключенного или сменившего ключ арендатора доживает с
  прежним до переподключения — отключить её сразу может только `systemctl restart`. Арендатор
  наследует `[limits]` работающего процесса и проверяется против его настроек. Правка вне
  арендаторов — слушателей, драйверов, `[limits]`, `[security]`, `[log]`, общих переменных `BSPUSH_`,
  `tenants.source` — перечитыванием не применяется: процесс пишет `warn` «нужен перезапуск» с
  названиями разделов (§8.2), а смену `tenants.source` отвергает целиком. Такая правка вступает в
  силу перезапуском — `systemctl restart bsetup-pushd`, который рассылает подписчикам
  `SERVER_RESTART` и закрывает соединения мягко. `Environment=` дроп-ина юнита `reload` видит после
  `systemctl daemon-reload`; голый `kill -HUP` перечитывает файлы с окружением, с которым процесс
  запущен или которое передал последний применённый `reload`.
- **Остановка не мгновенна.** Мягкая остановка укладывается в `shutdown_delay` + `shutdown_timeout`
  (35 с по умолчанию); у юнита `TimeoutStopSec=45`, в Docker — `--stop-timeout 45` или
  `stop_grace_period: 45s` (§2.3, §3.2).
- **После перезапуска nginx ещё до 10 с отвечает `502`.** Upstream, отказавший в соединении, пока
  процесс стоял, воркер nginx не трогает `fail_timeout` — у upstream'ов роли bitrix-env это умолчание
  nginx, 10 с при `max_fails=1`, — а `zone` у них нет, и состояние у каждого воркера своё: один уже
  пропускает к новому процессу, другой ещё отвечает `502`. Публикации PHP в этом окне теряются —
  модуль `pull` их не повторяет, — подписчики переподключаются по своей задержке; с оригиналом за тем
  же nginx так же. Стенд приёмки так и считает окно перезапуска: остановка, `/readyz` нового процесса
  и ещё `fail_timeout`.
- **Адрес клиента за nginx роли выбирает клиент.** Server-блок портала bitrix-env выставляет
  `X-Forwarded-For` на уровне `server` (`s1.conf`), и `/bitrix/sub/` и `/bitrix/rest/` домена
  портала его наследуют. Но `location ~* ^/bitrix/subws/` (`im_subscrider.conf`) задаёт свои
  `proxy_set_header` и серверные не наследует, а у 8893/8894 серверных нет вовсе: там nginx передаёт
  серверу заголовок `X-Forwarded-For` клиента как есть. Адрес nginx (`127.0.0.1/32`) — в
  `security.trusted_proxies` фрагмента, и сервер берёт адрес из этого заголовка: клиент, приславший
  `X-Forwarded-For: 203.0.113.7`, в журнале, для ограничителя частоты (FR-36) и предела соединений
  адреса ([ADR-0056](adr/0056-connection-limits.md)) — `203.0.113.7`, а
  не приславший ничего — адрес nginx, общий для всех таких клиентов (`make test/nginx`, сценарий
  `bitrix-env`). Ограничитель по умолчанию выключен (`limits.rate_limit_enabled = false`, [configuration.md
  §5](configuration.md#limits)), и тогда это касается только поля `client` записей журнала — как у
  оригинала: тот брал `X-Forwarded-For` только для отладочного журнала, как есть и без разбора
  (`debug.trustProxy`). **Включая ограничитель на такой машине**, допишите в каждый `location`
  `bx/conf/im_subscrider.conf` строку `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`:
  nginx добавит к цепочке адрес, который видит сам, и сервер, читающий цепочку справа до первого
  недоверенного адреса, возьмёт его (раздел 5). Роль bitrix-env перезаписывает этот файл при своём
  обновлении — правку после него возвращают. Без неё ограничитель на `/bitrix/subws/` и 8893/8894
  обходится подложным заголовком, а клиентов без заголовка считает одним. То же — для
  `limits.max_connections_per_addr`: включая его, допишите ту же строку.
- **Апгрейд пакета без tty** — с `--force-confdef --force-confold` (§4.2).
- **В кластере публикации — на один инстанс.** Порядок публикаций портала держит конвейер одного
  процесса, и маршруты `pub`/`rest` направляются на один активный инстанс, остальные — `backup`
  (§1.3). Восемь портов одного процесса — это один инстанс, и nginx вправе распределять публикации
  по обоим его портам `pub`.

## 8. Эксплуатация

### 8.1. Метрики

Экспортируются на `[observability].address` (по умолчанию `127.0.0.1:9090`, эндпоинт `/metrics`) в
формате Prometheus, наружу через nginx не публикуются. Пустой `address` означает, что служебного
слушателя нет вовсе. Кроме прикладных серий ниже отдаются стандартные `go_*` и `process_*`:
горутины, память и файловые дескрипторы держателя десяти тысяч соединений нужнее прикладных
счётчиков.

| Метрика | Тип | Смысл | Когда тревога |
|---|---|---|---|
| `bsetup_push_connections{transport}` | gauge | текущие соединения по `websocket`/`longpoll` | резкое падение — массовый обрыв |
| `bsetup_push_publish_total{tenant,result}` | counter | сообщения по арендатору и исходу в конвейере публикаций ([ADR-0039](adr/0039-write-before-broadcast.md), [ADR-0040](adr/0040-batch-commit.md)): `ok` — зафиксировано (или эфемерно) и разослано; `error` — сообщение не получило `mid` (партия отказала определённо, повтор по одному не помог или был остановлен), потеряно; `overflow` — очередь арендатора полна для источника (недоверенным — половина предела, [ADR-0054](adr/0054-untrusted-queue-quota.md)), отказ до выдачи `mid`; отказы недоверенным отдельно считает и `publish_untrusted_overflow_total`; `unknown` — исход фиксации неизвестен (срок `store.op_timeout`, потерянный ответ, паника драйвера) или рассылка зафиксированного упала с паникой: живым подписчикам не разослано, в истории может быть | любой рост `error`/`overflow` — потеря сообщений; рост `unknown` — хранилище зависает или теряет ответы: эти сообщения не разосланы никому, а записавшиеся докачает лишь клиент, переподключившийся с курсором до них раньше, чем получил что-нибудь новее ([ADR-0040](adr/0040-batch-commit.md)) |
| `bsetup_push_publish_untrusted_overflow_total{tenant}` | counter | сообщения недоверенных издателей (`/rest/`, кадр публикации WebSocket), отвергнутые квотой очереди арендатора — половиной её предела ([ADR-0054](adr/0054-untrusted-queue-quota.md)). Те же сообщения считает и `publish_total{result="overflow"}`: он по-прежнему видит все отказы очереди, а разность двух серий — отказы публикациям портала при полной очереди | рост при неподвижной разности — браузеры упёрлись в свою половину очереди, портал публикует; рост разности — очередь полна целиком, и теряются публикации портала |
| `bsetup_push_publish_queue_messages{tenant}` | gauge | сообщений в очереди конвейера публикаций арендатора, считая исполняемую группу ([ADR-0039](adr/0039-write-before-broadcast.md)); предел — 10 000, недоверенным публикациям — 5 000 ([ADR-0054](adr/0054-untrusted-queue-quota.md)) | устойчиво растёт к пределу — Store не успевает за потоком публикаций, дальше `publish_total{result="overflow"}`: выше половины — у недоверенных публикаций, у предела — и у публикаций портала |
| `bsetup_push_bus_queue_messages{tenant}` | gauge | конвертов в очереди отправителя в шину арендатора, считая отправляемую пачку ([ADR-0053](adr/0053-bus-publishes-batches.md)); предел — 10 000 | устойчиво растёт — шина не успевает за потоком публикаций, дальше `driver_errors_total{driver="bus",op="publish"}`: конверты теряются, остальные инстансы их не получат |
| `bsetup_push_catchup_truncated_total{reason}` | counter | докачки, у которых живое за время чтения истории собрано не целиком: `limit` — больше 1000 сообщений, `overflow` — соединение снято переполнением буфера (ответ — докачка, обрезанная по префиксу), `evicted` — вытеснено лимитом канала (`4029`) ([ADR-0039](adr/0039-write-before-broadcast.md)) | устойчивый рост `limit` — чтение истории медленное при плотном потоке канала: клиенты продвигаются меньшими шагами |
| `bsetup_push_delivered_total{tenant}` | counter | доставок подписчикам по арендатору (одно сообщение — столько доставок, сколько соединений на его каналах) | — |
| `bsetup_push_store_op_duration_seconds{op}` | histogram | задержка `commit` (партия публикаций одной операцией, [ADR-0040](adr/0040-batch-commit.md)), `since`, `last_id` | растёт p99 — деградация Store |
| `bsetup_push_writer_buffer_overflow_total` | counter | соединений закрыто из-за переполнения буфера писателя ([ADR-0005](adr/0005-slow-client.md)) | рост — медленная сеть/клиенты |
| `bsetup_push_connections_evicted_total` | counter | соединений вытеснено лимитом `max_conn_per_channel` — кадр закрытия `4029`, у long-polling ответ `4029` (FR-35); запись в журнале прореживается | устойчивый рост — лимит канала мал для портала или клиент переподключается по кругу |
| `bsetup_push_connections_refused_total{limit}` | counter | подписки (WebSocket и long-polling), отвергнутые пределом одновременных соединений — `4029` → HTTP `429` до апгрейда: `process` — заняты все `limits.max_connections`, `addr` — все `limits.max_connections_per_addr` адреса клиента ([ADR-0056](adr/0056-connection-limits.md)); запись в журнале прореживается по пределу | устойчивый рост `process` — предел мал для портала или процесс пора масштабировать; `addr` — клиент открывает соединения по кругу, либо адрес у многих клиентов один (NAT, прокси без `security.trusted_proxies` — о пределе адреса при пустом списке предупреждает `config`, [configuration.md](configuration.md) §7) |
| `bsetup_push_rate_limited_total{class}` | counter | запросы и кадры команд WebSocket, отвергнутые ограничителем частоты (`limits.rate_limit_*`) — `4029` → HTTP `429`, у кадра — закрытие кодом `4029`: `sub` — маршруты браузера (`/sub/`, `/subws/`, `/rest/`, кадры), `pub` — `/pub/`; корзина — пара (арендатор, адрес клиента), у IPv6 — его сеть `/64` ([ADR-0018](adr/0018-rate-limiting.md), [ADR-0058](adr/0058-websocket-frames-under-rate-limit.md)); запись в журнале прореживается по арендатору и классу | устойчивый рост `sub` — порог мал для портала, клиент шлёт запросы по кругу либо адрес у многих клиентов один (NAT, подсеть `/64`, прокси без `security.trusted_proxies`); `pub` — портал публикует чаще порога, и сообщения теряются (они же — в `publish_rejected_total{code="4029"}`) |
| `bsetup_push_websocket_pongs_skipped_total` | counter | незапрошенные pong WebSocket, не продлившие метки присутствия: пришли раньше 30 секунд с прошлого продления. Pong в ответ на ping сервера продлевает метки всегда; записи в журнале нет — такой pong протокол допускает ([ADR-0055](adr/0055-pong-presence-renewal.md)) | у браузерных клиентов — ноль; устойчивый рост — клиент с собственным сердцебиением или поток pong, нагрузку на `Presence` он больше не создаёт |
| `bsetup_push_client_input_rejected_total{reason}` | counter | вход клиента, отвергнутый с прореженной записью в журнале: `text_frame` — кадр клиента вне `binaryMode`, `no_public_channel` — `/rest/` без публичного канала (`4012`), `cursor` — неразобранный курсор `mid` (подписка без него), `body_too_large` — тело больше `max_payload` (`413`, и у запроса, подписанного `security.test_key`, запись которого подавлена), `body_timeout` — тело не дочитано за `server.read_body_timeout` (`408`), `pprof_forbidden` — запрос к `/debug/pprof/` с адреса вне `observability.pprof_allow` (`403`) | рост `text_frame` или `no_public_channel` — рассинхрон настройки портала или чужой клиент; рост `cursor` — сломанный клиент; рост `body_too_large` — `max_payload` мал для публикаций портала либо клиент шлёт заведомо большие тела; рост `body_timeout` — медленная сеть клиентов или клиент держит соединения недосланным телом; любой рост `pprof_forbidden` — кто-то стучится в профилировщик не с разрешённого адреса |
| `bsetup_push_bus_disconnect_total` | counter | разрывы Bus | рост — недоступен Redis-шина, межинстансная доставка деградировала |
| `bsetup_push_driver_up{driver}` | gauge (0/1) | доступность `store`/`bus`/`presence` по последней проверке — фоновой (раз в 30 секунд) или по запросу `/readyz` | `0` у `store` — узел неготов; `0` у `bus`/`presence` — деградация без вывода из ротации ([ADR-0027](adr/0027-readiness-follows-store.md)) |
| `bsetup_push_driver_errors_total{driver,op}` | counter | отказы драйверов по операциям: `store` (`commit`, `since`, `last_id`, `gc`, `ping`), `bus` (`publish` — на каждый конверт отказавшей пачки и каждый конверт, не поместившийся в очередь шины арендатора, `subscribe`, `ping`), `presence` (`touch`, `online`, `publish_stats`, `processes` — чтение реестра процессов для восстановления шины, [ADR-0044](adr/0044-bus-resync-closes-local-connections.md), `remove_stats`, `ping`), `tenants` (`reload`) | любой устойчивый рост — драйвер отвечает не всегда |
| `bsetup_push_websocket_errors_total{op}` | counter | отказы WebSocket по стадиям: `upgrade` — апгрейд не состоялся; `write` — кадр не записан за срок записи (клиент не читает); `close` — клиент не ответил на закрытие за секунду; `encode` — кадр не собран; `too_big` — кадр клиента больше `max_payload` (закрыт `1009`). Обычный уход клиента отказом не считается ([ADR-0043](adr/0043-writer-buffer-in-bytes.md)) | рост `write` — клиенты перестают читать; рост `upgrade` — несовместимый клиент или прокси; рост `too_big` — портал шлёт кадры больше предела |
| `bsetup_push_tenant_rejected_total{code}` | counter | отказы `4025`/`4036` | рост — рассинхрон `Host`/`clientId` арендатора |
| `bsetup_push_publish_rejected_total{tenant,code}` | counter | публикации доверенного маршрута `pub` (текстом и protobuf), отвергнутые прикладным кодом: неразобранный `CHANNEL_ID` (`4010`), тело не по схеме (`4013`), лимиты (`4016`, `4018`), модель доверия, частота (`4029`). PHP код ответа не читает — для портала это потерянное сообщение | любой рост — портал шлёт то, чего сервер не принимает: пределы модуля `pull` выше серверных (раздел 6) или поломка на стороне портала |
| `bsetup_push_publish_auth_refused_total{tenant,reason}` | counter | публикации маршрута `pub` (`POST` текстом и protobuf, `GET`), не доказавшие права публиковать в найденного арендатора, — `4026` ([ADR-0075](adr/0075-publish-auth-per-tenant.md)): `no_password` — пароля Basic нет (нет заголовка, пустой логин или пароль), `wrong_password` — пароль не равен секрету публикации; облачный режим ([ADR-0076](adr/0076-pull-shared-mode-without-registration.md)): `no_signature` — параметра `signature` нет, `malformed_signature` — не строчные hex-цифры длины дайджеста алгоритма арендатора, `wrong_signature` — подпись тела (`POST`) или `CHANNEL_ID` (`GET`) не сошлась. Метка `tenant` — найденный арендатор, а не предъявленный логин. PHP код ответа не читает — для портала это потерянное сообщение | любой рост — портал публикует без своего логина и пароля в `path_to_publish`, секрет сменён только на одной стороне или чужой портал называет арендатора своим `clientId`/`Host`; в облачном режиме — `shared_server_key` или `signature_algo` портала не равны `key` и `algo` арендатора, либо публикацию подделывают |
| `bsetup_push_protocol_v5_rejected_total` | counter | отклонённые запросы с `token=`/`jsonRpc=true` | рост — устаревший/несовместимый модуль pull на портале |
| `bsetup_push_request_unparsable_total` | counter, `reason` | запросы, которых не разобрал бы разборщик HTTP Node: `method` — метод вне его списка или не в верхнем регистре, `target` — байт вне видимых ASCII в request-target (оба — голый `400`), `connect` — `CONNECT`, соединение закрыто без ответа (`compatibility.md` §1.2) | рост `method` и `target` — сканер или сломанный клиент: портал, браузер и nginx таких запросов не шлют |
| `bsetup_push_request_target_rejected_total` | counter | запросы с неканоническим путём (`%`, `\`, `//`, `.`, `..` до `?`), отвергнутые `400` до выбора маршрута ([ADR-0033](adr/0033-canonical-request-target.md)) | любой рост — кто-то перебирает обходы маршрутов через прокси; штатные клиенты таких путей не шлют |
| `bsetup_push_tenant_prefix_unknown_total` | counter | запросы, у которых первый сегмент пути похож на `id` арендатора, но такого арендатора в действующем наборе нет, а остаток пути нашёл бы маршрут: ответ — тот же `404` (апгрейд — сырой `400`), что и без префикса; запись `warn` «префикс пути не называет ни одного арендатора» прореживается одним ключом на процесс ([ADR-0078](adr/0078-tenant-path-prefix.md)) | рост — портал ходит по адресу с `id`, которого нет: опечатка в `shared_server_address` или `path_to_*`, арендатор удалён или переименован, а портал не перенастроен; сегмент — в атрибуте `prefix` записи. На слушателе, открытом в интернет (сценарии 3–5, §12), счётчик растит и сканер, перебирающий пути: атрибут `client` записи сверить с адресом портала (публикация) и его пользователей (подписка) |
| `bsetup_push_http_server_errors_total{kind}` | counter | записи журнала ошибок самой `net/http` на любом слушателе, служебном тоже (§8.2, «ошибка HTTP-сервера»): `tls_handshake` — рукопожатие TLS не состоялось (клиент бросил его или пришёл открытым текстом), `panic` — паника обработчика, `accept` — слушатель не принимает соединения, `other` — прочие записи `net/http`. Запись в журнале прореживается, счётчик видит каждую | любой рост `panic` — ошибка программы, нужен стек из журнала; `accept` — кончились файловые дескрипторы (`LimitNOFILE`) или память ядра; устойчивый рост `tls_handshake` — сканер или клиенты, идущие на TLS-слушатель открытым текстом |
| `bsetup_push_config_reloads_total{result}` | counter | перечитывания конфигурации по `SIGHUP` (`systemctl reload`, `kill -HUP`) по итогу: `applied` — арендаторы свежего набора действуют, `refused` — набор отвергнут (битый файл, битая передача окружения, арендатор не годен действующим настройкам), действует прежний ([ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)); причина — запись `error` «перечитывание конфигурации отвергнуто…» (§8.2). Пары TLS считает следующая серия | любой рост `refused` — правка не применена, хотя `systemctl reload` мог завершиться успешно: процесс применяет набор после его возврата |
| `bsetup_push_tls_reloads_total{result}` | counter | перечитывания пар TLS слушателей тем же `SIGHUP`, по паре каждого TLS-слушателя, независимо от арендаторов ([ADR-0077](adr/0077-direct-tls-listener.md)): `applied` — пара по пути, с которым процесс запущен, прочитана и действует для новых рукопожатий (новая или неизменная), `refused` — не прочитана, действует прежняя: битая пара (запись `error` «пара TLS не перечитана: действует прежняя») или путь в конфигурации сменён, а по прежнему пары уже нет (`warn` «…путь изменён, нужен перезапуск», §8.2) | любой рост `refused` — новый сертификат не действует. Битую пару `systemctl reload` отвергает до сигнала, и хук обновления это видит; рост без отказа `reload` — `kill -HUP`, `docker kill -s HUP` или файлы, сменившиеся между проверкой и сигналом |
| `bsetup_push_tls_cert_not_after_seconds{listener}` | gauge | срок действия сертификата TLS-слушателя — `notAfter` листового сертификата, Unix-время; метка — `listener[].address` из конфигурации. Ставится при старте и после каждого перечитывания пары; у слушателя без TLS серии нет. `/readyz` срока не отражает | `bsetup_push_tls_cert_not_after_seconds - time() < 14 * 86400` — до конца срока меньше двух недель: обновление сертификата не дошло до процесса (certbot обновляет за 30 дней) — смотреть `tls_reloads_total{result="refused"}` и журнал хука |

### 8.2. Логи

Структурные (`log/slog`, JSON в проде), `request_id` — атрибут логгера в контексте запроса, не
повторяется вручную в каждой записи ([architecture.md §10](architecture.md)). Ключевые записи:

Записи русскоязычные — как и вся диагностика процесса (NFR-07). Записи об отказах, которые при
долгой аварии или под сканером приходят потоком, прореживаются одним механизмом (`internal/logrepeat`):
первая запись ключа проходит, повторы того же ключа в течение минуты не пишутся, а первая запись
следующей минуты несёт их число атрибутом `suppressed`. Ключ — вид записи и арендатор (потери
публикаций, неизвестный исход, переполнение очереди, повтор по одному, отказы шины и отметок
присутствия, тело публикации не JSON, кадр клиента вне `binaryMode`, `/rest/` без публичного
канала, тело запроса больше предела или не дочитано в срок), вид, арендатор и код (отказ доверенной публикации), вид, арендатор и причина
(отказ защиты публикации, `publish-auth/<id>/<причина>`), вид, арендатор и транспорт
(неразобранный курсор), вид, арендатор и класс маршрута (отказ ограничителя частоты), причина и
арендатор (соединение закрыто реестром), маршрут (протокол v5; отказ арендатора публикации
доверенного маршрута, `4036` и `4025`, — ключ `publish-tenant/<маршрут>`) или
строка формата (сообщения go-redis), слушатель и вид записи (ошибки HTTP-сервера `net/http`);
неканонический путь, неизвестный префикс пути и отказ pprof — один ключ на процесс. Записи о входе
клиента прореживаются потому, что любой пользователь портала владеет подписанным каналом своей
сессии и одним соединением выбрал бы предел journald (`RateLimitBurst` — 10 000 записей за 30 с) —
и журнал терял бы до конца окна все записи службы, в том числе настоящие отказы. Ключей прореживатель помнит не больше 1024;
ключи сверх предела делят одну общую корзину и прореживаются вместе, а заполненная таблица
убирается от отживших окон не чаще раза в минуту. Метрики не прореживаются: каждое событие считает счётчик §8.1, и сколько
публикаций потеряно, видно по `publish_total`, а не по числу строк журнала. Обработчик запроса отказ
исполнения публикации, уже записанный ядром, повторяет только уровнем `debug` — с `request_id`, и
у подтверждения приёма, и у смешанного батча с ответом (`/rest/`, кадр WebSocket), который отвечает
`500` или закрывается кодом `1000`.
Ключевые записи:

| Запись (`msg`) | Уровень | Означает |
|---|---|---|
| `публикация потеряна: mid не выдан` | `error` | сообщения не получили `mid`: партия отказала определённо, а повтор по одному им не помог или был остановлен — не записаны и не разосланы никому, `Store` единая точка отказа доставки, как у оригинала; атрибут `messages` — сколько потеряно ([ADR-0040](adr/0040-batch-commit.md)) |
| `партия публикаций отказала: повтор по одному` | `warn` | определённый отказ партии из нескольких сообщений: каждое повторяется своей операцией, ядовитое получит свой отказ (запись выше), остальные — свой исход; повтор останавливается на неизвестном исходе или по исчерпании бюджета — срока операции хранилища на всю фазу повтора, и неповторённый остаток потерян (запись выше) |
| `повтор по одному остановлен` | `warn` | атрибут `reason` — почему: «исход фиксации неизвестен, хранилище не отвечает» или «бюджет … исчерпан» (бюджет называется, если повтор кончился вместе с ним, чем бы ни ответил драйвер — go-redis на сроке отдаёт сетевой таймаут сокета); `messages` — сколько осталось неповторёнными, `error` — последний отказ |
| `публикация не разослана: исход фиксации неизвестен` | `error` | фиксация не уложилась в `store.op_timeout` (или в остаток бюджета повтора), ответ на неё потерян или драйвер упал с паникой внутри неё; атрибут `messages`. Сообщения не разосланы никому: `mid` неизвестны; если запись прошла, их докачает лишь клиент, переподключившийся с курсором до них раньше, чем получил что-нибудь новее. Атрибут `mid` есть только у зафиксированного сообщения, чья рассылка упала с паникой |
| `публикация отвергнута до выдачи mid` | `error` | очередь публикаций арендатора полна (10 000 сообщений или 64 МиБ тел): Store не успевает за потоком публикаций ([ADR-0039](adr/0039-write-before-broadcast.md)). Атрибут `trust` — источник: `недоверенный` (`/rest/`, кадр WebSocket) получает отказ уже на половине предела, `доверенный` (`/pub/`) — на пределе целиком ([ADR-0054](adr/0054-untrusted-queue-quota.md)); у источников своё окно прореживания, и отказ публикации портала виден и посреди потока отказов браузерам |
| `тело публикации не разбирается как JSON, публикуется как есть` | `warn` | тело легаси-формата подставлено сырым (FR-23, [ADR-0017](adr/0017-legacy-text-raw-body.md)); пишется при публикации — текстовой и protobuf, — а не на каждого подписчика ([ADR-0043](adr/0043-writer-buffer-in-bytes.md)), и только о принятых ядром сообщениях доверенного `/pub/` (текстом и protobuf): недоверенной публикации (`/rest/`, кадр WebSocket) такое тело — отказ `4013` на `debug` ([ADR-0057](adr/0057-untrusted-body-is-one-json-value.md)), а батч, отвергнутый моделью доверия или лимитами, и текстовая публикация с неразобранным `CHANNEL_ID` записи не оставляют. Одна запись на запрос, атрибут `messages` — сколько в нём таких сообщений; повторы по арендатору прореживаются |
| `публикация доверенного маршрута отвергнута` | `warn` | публикация на `pub` — текстом или protobuf — отвергнута прикладным кодом; атрибуты `code`, `tenant`, `mode` (`text`/`protobuf`), `client`, `error`; повторы по арендатору и коду прореживаются, каждый отказ считает `bsetup_push_publish_rejected_total`. Отказы недоверенных маршрутов (`/rest/`, подписка) — ошибки клиентов браузера и остаются на `debug` |
| `публикация отвергнута: право публиковать в арендатора не доказано` | `warn` | `4026` на `pub`: арендатор `basic`, пароля Basic нет или он неверен ([ADR-0075](adr/0075-publish-auth-per-tenant.md)); облачный арендатор — подписи `signature` нет, она не того формата или не сошлась ([ADR-0076](adr/0076-pull-shared-mode-without-registration.md)); атрибуты `tenant` (найденный), `reason` (`no_password`/`wrong_password`/`no_signature`/`malformed_signature`/`wrong_signature`), `method`, `client`, `error`; ни логина, ни пароля, ни `clientId`, ни подписи, ни заголовка в записи нет. Повторы по арендатору и причине прореживаются, каждый отказ считает `bsetup_push_publish_auth_refused_total`; запись об отвергнутой публикации его не повторяет |
| `отказ защиты публикации без причины: проверка разошлась с моделью` | `error` | `4026` без причины отказа — дефект сервера, а не публикации; атрибуты `tenant`, `error`. Счётчика защиты не трогает: метка `reason` — только из закрытого набора |
| `публикация отвергнута: арендатор не определён` | `warn` | отказ арендатора публикации на доверенном маршруте `pub`: `4036` — признак не назвал включённого арендатора или признаки назвали разных (опечатка в логине или префиксе `path_to_publish`, в `client_id`, отключённый арендатор), `4025` — признака нет вовсе (второй портал публикует на общий адрес без `clientId`, логина и префикса); портал кода ответа не читает, и иначе публикации терялись бы молча ([ADR-0075](adr/0075-publish-auth-per-tenant.md), п. 12). Атрибуты `route`, `code`, `client`, `error` — текст отказа без логина, `clientId` в нём обрезан до 256 байт — и `cause`, если признак отказа отметил реестр: `login` — логин Basic, учтённый реестром (есть `basic`-арендатор), `cloud_client_id` — `clientId` облачного режима: портал с другой лицензией ([ADR-0076](adr/0076-pull-shared-mode-without-registration.md)). У `4025` атрибута `cause` нет. Отказ подписки видит браузер, и о нём записи нет. Прореживается по маршруту — `4036` и `4025` одним ключом `publish-tenant/<маршрут>`; отказ считает `bsetup_push_tenant_rejected_total{code}` |
| `отклонён запрос протокола v5` | `warn` | запрос с `token=`/`jsonRpc=true` отклонён ([ADR-0011](adr/0011-reject-protocol-v5.md)) |
| `неканонический путь запроса отклонён` | `warn` | `400` до выбора маршрута; атрибуты `path` (до 256 байт; у absolute-form и authority-form — без userinfo `логин:пароль@`), `reason`, `method`, `client` ([ADR-0033](adr/0033-canonical-request-target.md)) |
| `запрос отклонён: разборщик Node его не принял бы` | `warn` | метод вне списка Node или не в верхнем регистре, байт вне ASCII в request-target (`400`), `CONNECT` (закрытие без ответа); атрибуты `method`, `path` (до 256 байт, без userinfo), `reason`, `client`; счётчик `request_unparsable_total{reason}` (`compatibility.md` §1.2) |
| `апгрейд WebSocket отклонён` | `warn` | апгрейд, которому отказала бы библиотека `ws` оригинала, — сырой `400`/`405`; атрибуты `method`, `path` (исходный, с префиксом арендатора, если он был), `reason`, `client`; счётчик `websocket_errors_total{op="upgrade"}` (`compatibility.md` §1.2) |
| `префикс пути не называет ни одного арендатора` | `warn` | первый сегмент пути похож на `id`, но такого арендатора нет, а остаток нашёл бы маршрут: ответ — `404` (апгрейд — сырой `400`), как без префикса ([ADR-0078](adr/0078-tenant-path-prefix.md)); атрибуты `prefix`, `path` (до 256 байт), `method`, `client`; прореживается одним ключом на процесс, счётчик `tenant_prefix_unknown_total` считает каждый |
| `докачка обрезана: живое за время чтения истории собрано не целиком` | `warn` | атрибуты `tenant`, `cursor`, `reason` (`limit`/`overflow`), `collected`, `last` (наибольший отданный `mid`), `backlog`; клиент получит остальное следом |
| `соединение подписки отклонено: заняты все места предела соединений` | `warn` | подписка получила `4029` → HTTP `429` до апгрейда: атрибуты `limit` (`process`/`addr`), `max`, `transport`, `client`; прореживается по пределу, счётчик `connections_refused_total{limit}` ([ADR-0056](adr/0056-connection-limits.md)) |
| `запрос отклонён ограничителем частоты` | `warn` | запрос маршрута браузера или `GET /pub/` получил `4029` → HTTP `429`, кадр команды WebSocket — закрытие `4029`: атрибуты `route`, `class` (`sub`/`pub`), `tenant`, `client` (адрес целиком, хотя у IPv6 корзина — на сеть `/64`); прореживается по арендатору и классу, счётчик `rate_limited_total{class}`. Отказ `POST /pub/` пишет «публикация доверенного маршрута отвергнута» с кодом `4029` ([ADR-0058](adr/0058-websocket-frames-under-rate-limit.md)) |
| `подписка вытеснена лимитом канала, пока читала историю` | `warn` | ответ `4029`, как у вытеснения после подписки |
| `соединение закрыто реестром` | `warn` | вытеснение лимитом канала (атрибут `code` = `4029`) или переполнение буфера писателя (`code` нет: прикладного кода у переполнения нет, клиенту уходит `1013` или обрыв начатой записи) ([ADR-0005](adr/0005-slow-client.md), [ADR-0043](adr/0043-writer-buffer-in-bytes.md)); прореживается по причине и арендатору — обоих добивается клиент, — каждое событие считают `connections_evicted_total` и `writer_buffer_overflow_total` |
| `кадр клиента вне binaryMode не обрабатывается` | `warn` | клиент шлёт кадры на соединение, которое их не читает (`websocket.js:23-26`): рассинхрон настройки портала; атрибуты `type`, `bytes`; прореживается по арендатору, счётчик `client_input_rejected_total{reason="text_frame"}` |
| `публичный канал соединения не определён` | `warn` | `/rest/` без публичного канала в `CHANNEL_ID` — `4012` до чтения тела; прореживается по арендатору, счётчик `client_input_rejected_total{reason="no_public_channel"}` |
| `курсор докачки не разобран, запрос обслуживается как подписка без курсора` | `warn` | `mid` не прошёл грамматику — подписка без курсора, как у оригинала; атрибуты `transport`, `cursor` (до 256 байт), `length`; прореживается по арендатору и транспорту, счётчик `client_input_rejected_total{reason="cursor"}` |
| `клиент не читает: кадр не записан в отведённый срок, соединение обрывается` | `warn` | запись кадра WebSocket не уложилась в 10 секунд; счётчик `websocket_errors_total{op="write"}` |
| `кадр клиента больше предела: соединение закрыто кодом 1009` | `warn` | кадр клиента больше `max_payload` арендатора (атрибут `limit`); счётчик `websocket_errors_total{op="too_big"}` считает каждый отказ, повторы по арендатору прореживаются |
| `публикация на шину не удалась` | `error` | пачка конвертов не отправлена (атрибут `envelopes` — сколько в ней было): межинстансная доставка этих сообщений потеряна, локальная состоялась ([ADR-0053](adr/0053-bus-publishes-batches.md)) |
| `конверт не отправлен на шину: очередь шины полна` | `error` | шина не успевает или зависла: очередь отправителя арендатора (10 000 конвертов, 64 МиБ) полна, конверт не ушёл остальным инстансам; запись и локальная доставка состоялись ([ADR-0039](adr/0039-write-before-broadcast.md)) |
| `фиксация партии упала с паникой`, `рассылка публикации упала с паникой`, `исполнение публикации упало с паникой`, `публикация на шину упала с паникой` | `error` | ошибка в драйвере или ядре: атрибуты `panic` и `stack`; паника внутри фиксации — исход `unknown` у всей партии, при рассылке — у одного сообщения (следом — запись «исход фиксации неизвестен»), вне их — отказ группам партии; у отправителя — отказ шины; конвейер и отправитель работают дальше |
| `предупреждение об остановке не разослано` | `error` | `SERVER_RESTART` не получил `mid` или исход его фиксации неизвестен — команда арендатору не ушла: выдуманный `mid` клиент запомнил бы курсором сессии |
| `связь с шиной потеряна` | `error` | разрыв межинстансной шины; переподключение — с растущей паузой, счётчик `bsetup_push_bus_disconnect_total`. Причина «пинг подписки шины без ответа …» — связь замолчала без закрытия TCP: маршрут до Redis исчез или сервер заморожен |
| `подписка на шину восстановлена после разрыва: локальные соединения закрыты, клиенты докачают пропущенное` | `warn` | процесс не доказал, что был в кластере один; атрибут `reason` — почему: реестр процессов не прочитан (и `error`), в нём другие инстансы (и `instances`), в нём нет записи этого процесса (стёрт тем же сбоем), до разрыва он не читался, до разрыва в нём был другой инстанс (и `instances_before`); атрибут `connections` — сколько соединений снято: WebSocket закрыт кодом `1012`, long-polling ответил `304` со своим курсором; клиенты с курсором переподключаются и докачивают конверты, потерянные за разрыв ([ADR-0044](adr/0044-bus-resync-closes-local-connections.md)) |
| `подписка на шину восстановлена после разрыва; других инстансов в реестре процессов нет — пропущенных конвертов нет, соединения не закрываются` | `info` | процесс доказанно один — реестр процессов до разрыва и после со своей записью и без других инстансов (режим `single` с шиной на Redis): чужих конвертов за разрыв не было, и соединения остаются (ADR-0044) |
| `реестр процессов прочитан без записи этого процесса сразу после её публикации: знание о других инстансах не обновлено` | `warn` | реестр, вероятно, стёрт между публикацией своей записи и чтением (перезапуск Redis без данных); прореживается, атрибут `instances` — сколько других записей в нём было (ADR-0044) |
| `реестр процессов не прочитан: знание о других инстансах не обновлено` | `warn` | чтение реестра после публикации своей записи отказало; прореживается; знание остаётся прежним, а `driver_errors_total{presence,processes}` считает каждый отказ (ADR-0044) |
| `сообщение go-redis` | `warn` | собственное сообщение библиотеки Redis (неудавшееся подключение, сброшенное соединение pub/sub) в атрибуте `message`; раньше оно шло в stderr мимо журнала |
| `ошибка HTTP-сервера` | `error` | запись самой `net/http`, а не обработчика, — текст целиком в атрибуте `message`, слушатель — в `listener`: `http: TLS handshake error …` — клиент бросил рукопожатие или пришёл открытым текстом на TLS-слушатель (сканер, сломанный клиент), `http: panic serving …` — паника обработчика (ошибка программы, со стеком), `http: Accept error …` — слушатель не принимает соединения (кончились дескрипторы); прореживается по слушателю и виду записи, счётчик `http_server_errors_total{kind}` считает каждую. Стек паники обработчика поэтому есть в журнале только у первой паники слушателя в окне прореживания (минута); остальные паники окна видит лишь счётчик `http_server_errors_total{kind="panic"}` и число `suppressed` в следующей записи |
| `ключ арендатора из таблицы короче допустимого` | `warn` | ключ подписи включённого арендатора из таблицы (`tenants.source` ∈ `{sql, both}`) короче 32 байт ([ADR-0060](adr/0060-signing-key-length.md)): портал работает, но короткий ключ подбирается по подписи канала любого его пользователя; атрибуты `tenant`, `min_bytes`, `reason`, значения ключа нет. Пишется один раз на арендатора и смену ключа, а не на каждое перечитывание таблицы; ключи файла предупреждает валидатор (§8.4) |
| `арендатор без hosts: при нескольких арендаторах браузеры найдут его только по префиксу пути, иначе 4025` | `warn` | среди двух и более арендаторов обычного режима в союзе файлов и таблицы у включённого нет `hosts`: браузер `clientId` не предъявляет, и подписка без префикса пути `/<id>/` получает `4025` (FR-64). Сосед считается и отключённый. Атрибуты `tenant`, `tenants` (сколько арендаторов в союзе), `reason` — совет с префиксом арендатора |
| `арендатор без hosts недостижим для браузера: …` | `warn` | то же, но `id` не из латинских букв: префиксом пути он не служит ([ADR-0078](adr/0078-tenant-path-prefix.md)), и браузер арендатора не назовёт ничем; атрибуты те же |
| `арендатор с publish_auth = "network" рядом с basic-арендаторами: …` | `warn` | в союзе есть `basic`-арендатор, а этот, включённый, — `network`: в него публикует любой, кто достаёт до `pub`, в том числе соседние порталы ([ADR-0075](adr/0075-publish-auth-per-tenant.md), FR-64); атрибуты те же. Эти три записи пишутся при загрузке, где причина появилась, — одна на арендатора и причину, пока она держится, а не на каждое перечитывание таблицы; новая причина у того же арендатора — своя запись. Облачных арендаторов они не касаются; о `[[tenant]]` файлов предупреждает и валидатор (§8.4, [configuration.md](configuration.md) §7) |
| `метки присутствия не обновлены`, `метки присутствия не продлены по pong` | `error` | `Presence` недоступен: `channelStats` неточен, доставка не затронута; счётчик `bsetup_push_driver_errors_total{driver="presence",op="touch"}` |
| `тело запроса больше предела` | `warn` | отказ `413`; атрибуты `limit`, `bytes` (объявленная длина, если была), `route`, `client`; прореживается по арендатору, счётчик `client_input_rejected_total{reason="body_too_large"}`; для запроса, подписанного `security.test_key`, запись подавляется ([ADR-0028](adr/0028-diagnostic-key-is-a-signing-key.md)) |
| `тело запроса не дочитано в отведённый срок` | `warn` | отказ `408`: тело не пришло за `server.read_body_timeout` ([ADR-0045](adr/0045-bounded-client-resources.md)); атрибуты `error`, `route`, `client`; прореживается по арендатору, счётчик `client_input_rejected_total{reason="body_timeout"}` |
| `драйвер недоступен` | `error` | проверка `/readyz` не прошла; порт назван атрибутом `port` |
| `копия базы снята перед миграцией схемы; она хранится, пока её не удалит администратор` | `info` | старт мигрирует существующую схему файла SQLite и сначала снял копию базы рядом с файлом ([ADR-0072](adr/0072-sqlite-copy-before-migration.md)); атрибуты `component` (`store`, `presence`, `tenants`), `from` и `to` — версии схемы до и после, `path` — файл копии, `bytes` — её размер. Копия — для отката на предыдущую версию (раздел 9); программа её не удаляет |
| `копия базы перед миграцией схемы не снимается: у базы нет файла` | `info` | база в памяти или временная: копировать нечего, миграция идёт; атрибуты `component`, `from`, `to` |
| `копия базы удалена: миграция схемы не выполнена, файл базы прежний` | `info` | миграция отказала до фиксации — следом отказ старта с причиной, — транзакция откатилась, и копия этой попытки не нужна: следующий старт снимет свою ([ADR-0072](adr/0072-sqlite-copy-before-migration.md)); атрибуты `component`, `path`. Перезапуски после отказа копий не копят |
| `копия базы удалена: схему во время копии мигрировал другой процесс` | `info` | второй процесс на том же файле (не поддерживается, §1.1) мигрировал схему, пока снималась копия, и копия могла снять уже новую схему под именем старой; атрибуты `component`, `from`, `now` — версия после копии, `path` |
| `копия базы не удалена: удалите её вручную` | `error` | копия, которая не годится или не нужна, — неполная после отказа копирования (следом старт отказывает «копия базы перед миграцией схемы … не снята», раздел 10), лишняя после отказа миграции или снятая с чужой версии, — не удалилась; атрибуты `path`, `reason`, `error`. По имени файл не отличим от годной копии |
| `каталог копии базы не сброшен на диск: файловая система этого не умеет` | `warn` | файловая система каталога базы (FUSE, 9p) отвечает на `fsync` каталога `EINVAL` или `ENOTSUP`; копия снята и сброшена, миграция идёт, но запись о копии в каталоге может не пережить сбой питания; атрибуты `path`, `error` |
| `доступ к pprof запрещён` | `warn` | адрес пира вне `observability.pprof_allow` — ответ `403` ([ADR-0015](adr/0015-debug-allowlist-cidr.md)); атрибуты `peer`, `path`; прореживается одним ключом на процесс, счётчик `client_input_rejected_total{reason="pprof_forbidden"}` считает каждый отказ |
| `остановка начата` → `остановка: предупреждение SERVER_RESTART разослано` → `остановка: соединения закрываются` → `остановка завершена` | `info` | последовательность мягкой остановки по `SIGTERM` ([ADR-0007](adr/0007-graceful-shutdown.md)); «остановка завершена» — последняя запись процесса, после неё драйверы уже закрыты ([ADR-0042](adr/0042-bounded-shutdown-and-signals.md)) |
| `конфигурация перечитана` | `info` | `SIGHUP` (`systemctl reload`, `kill -HUP`) применил арендаторов свежего набора файлов ([ADR-0070](adr/0070-reload-rereads-files-and-tenant-env.md)); атрибуты `added`, `removed`, `changed` — `id` добавленных, удалённых и изменённых арендаторов конфигурации (ключей в записи нет), `handoff` — передала ли окружение подкоманда `reload` (`false` — голый `kill -HUP`: окружение прежнее); счётчик `config_reloads_total{result="applied"}` |
| `изменения вне арендаторов не применены: нужен перезапуск` | `warn` | свежий набор файлов или переданное окружение меняет разделы вне арендаторов — атрибут `sections` (`server`, `listener`, `limits`, `log` и другие); арендаторы применены, а эти разделы вступят в силу только с `systemctl restart`. Запись повторяется на каждом перечитывании, пока процесс не перезапущен |
| `перечитывание конфигурации отвергнуто: действуют прежние арендаторы; пары TLS перечитываются отдельно` | `error` | `SIGHUP` не применил арендаторов; атрибут `error` — причина: отказ загрузки (называет файл), битая передача окружения в `/run/bsetup-pushd/reload.json`, арендатор, не годный настройкам работающего процесса, смена `tenants.source`, отказ базы арендаторов; счётчик `config_reloads_total{result="refused"}`. Пары TLS того же `SIGHUP` перечитываются отдельно — их итог в записях ниже |
| `пара TLS перечитана` | `info` | `SIGHUP` прочитал пару TLS-слушателя по пути, с которым процесс запущен ([ADR-0077](adr/0077-direct-tls-listener.md)); атрибуты `listener` (`listener[].address`), `cert_file`, `serial` — серийный номер, как его печатает `openssl x509 -serial`, `not_after` — конец срока, `changed` — подменена ли пара (`false` — файлы не менялись); новые рукопожатия получают её, открытые соединения живут на прежней; счётчик `tls_reloads_total{result="applied"}`. Пишется раньше записи об итоге арендаторов |
| `пара TLS не перечитана: действует прежняя` | `error` | пара по пути слушателя не загружается — файла нет, он не читается, сертификат не от ключа (файлы ещё от разных выпусков); атрибуты `listener`, `cert_file`, `key_file`, `error`; новые рукопожатия получают прежнюю пару, арендаторы того же перечитывания применяются; счётчик `tls_reloads_total{result="refused"}` |
| `пара TLS не перечитана: путь изменён, нужен перезапуск` | `warn` | в свежей конфигурации у слушателя другой `cert_file` или `key_file` (или на его месте другой слушатель), а по прежнему пути пары уже нет: путь меняет только перезапуск; атрибуты те же, что у записи выше; действует прежняя пара, счётчик `tls_reloads_total{result="refused"}`. Если прежний файл на месте, перечитывается он, и записи нет |
| `SIGHUP во время остановки: конфигурация не перечитывается` | `warn` | сигнал пришёл после начала мягкой остановки: процесс уходит и перечитывать для него незачем; остановка продолжается |
| `передача окружения прошлого запуска не удалена` | `error` | при старте не удалился остаток в `RUNTIME_DIRECTORY` — `reload.json`, забранный упавшим процессом `reload.json.taken` или временный `.reload.json-*` подкоманды `reload`; на его месте, например, каталог; атрибуты `file`, `error`. Пока на месте `reload.json` или `reload.json.taken`, перечитывание о них спотыкается и отказывает; убрать их руками |
| `перечитывание арендаторов упало с паникой` | `error` | ошибка в загрузке конфигурации или в источнике арендаторов внутри одного перечитывания — по `SIGHUP` или по расписанию таблицы; атрибуты `panic` и `stack`. Перечитывание не применено (`config_reloads_total{result="refused"}` или `driver_errors_total{tenants,reload}`), действует прежний набор, процесс обслуживает дальше |
| `передача окружения прошлого запуска удалена` | `warn` | при старте в `RUNTIME_DIRECTORY` нашёлся остаток прошлого запуска — `reload.json`, который прошлый процесс не прочёл (окружение, переданное ему, этому процессу никто не передавал), забранный, но не удалённый `reload.json.taken` или временный `.reload.json-*`; атрибут `file`. Если `SIGHUP` пришёл ещё до этой проверки, `reload.json` считается свежим — его могла оставить подкоманда `reload` перед сигналом — и остаётся перечитыванию. Под systemd не встречается — каталог создаётся заново на каждый запуск |
| `уведомление systemd не отправлено` | `error` | датаграмма в сокет `NOTIFY_SOCKET` не ушла за секунду; атрибуты `socket`, `state` — само уведомление (`READY=1`, `RELOADING=1`, `STOPPING=1`, `EXTEND_TIMEOUT_USEC=…`, строка `STATUS=`), `error`. Процесс обслуживает дальше, но systemd о его состоянии не знает: неотправленный `READY=1` при старте — отказ юнита по `TimeoutStartSec` (§2.3, раздел 10) |
| `NOTIFY_SOCKET — не сокет Unix: уведомления systemd не отправляются` | `error` | при старте: адрес сокета уведомлений — не путь и не абстрактный сокет (`@…`), например `vsock:` виртуальной машины; атрибут `socket`. systemd не дождётся готовности и остановит старт по сроку |
| `фоновые циклы не остановились в отведённый таймаут: драйвер не отвечает`, `драйвер не закрылся в отведённый таймаут` | `error` | последний шаг остановки не уложился в свой срок — остаток общего, но не меньше 250 мс от начала шага: драйвер висит, процесс завершается без него; атрибут `port` называет драйвер. Исправные драйверы рядом с зависшим закрываются в свой срок и сюда не попадают (ADR-0042) |
| `запись процесса не снята из реестра присутствия` | `error` | `Presence` недоступен на остановке: процесс исчезнет из реестра процессов по сроку `online_ttl` + `online_delta`, как после `kill -9`; счётчик `driver_errors_total{driver="presence",op="remove_stats"}` |
| `публикации не дождались в отведённый таймаут` | `error` | остановка не дождалась очереди в общем сроке `shutdown_delay` + `shutdown_timeout`; атрибут `error` называет чью: «очередь конвейера публикаций арендатора …» — висит хранилище, оставшиеся сообщения потеряны целиком; «очередь шины арендатора …» — висит шина, локально всё записано и разослано, потеряны конверты остальным инстансам |

### 8.3. `inspect`

Подкоманда `inspect` читает состояние через те же интерфейсы `Store`, `Presence` и `tenant.Source`,
которыми пользуется сам сервер, — и работает одинаково независимо от того, чем сейчас
сконфигурированы драйверы: sqlite-файл, Redis или СУБД (FR-50,
[ADR-0029](adr/0029-inspect-through-runtime-ports.md)). Знать внутреннюю схему хранилища не нужно.
Изменять данные подкоманда не умеет, сетевых портов не открывает и в реестр присутствия себя не
записывает: в реестре процессов от запуска `inspect` ничего не появляется. Базы она открывает только на
чтение ([ADR-0041](adr/0041-inspect-opens-stores-read-only.md)): файла SQLite, которого ещё нет,
не создаёт — отказывает с объяснением, что базу заводит `serve`, — схему не мигрирует, а лишь
сверяет её версию, и рядом с файлом ни журнала, ни файла общей памяти не оставляет. Поэтому её можно
запускать и от root: принадлежащих root файлов, которые сервис потом не откроет, не появится. Записи
процессов, мёртвые по её часам, она не показывает, но и не удаляет: запущенная с машины с убежавшими
часами, она иначе стёрла бы записи живых инстансов.

```bash
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenant default -channel <CHANNEL_ID>
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenant default -channel <CHANNEL_ID> -history
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenant default -channel <CHANNEL_ID> -history -since <mid>
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenant default -channel <CHANNEL_ID> -presence
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -processes
bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenants
```

`-channel` сам по себе — сводка: есть ли на канале подписчики где-нибудь в кластере и докуда доехала
его история. `CHANNEL_ID` принимается в грамматике клиента (`compatibility.md` §3.1), несколько
каналов — через `/`; подпись пары `private:public` проверяется, как и на маршруте публикации,
одиночный приватный канал принимается без неё. `-tenant` при `-channel` обязателен: пространство
ключей у каждого арендатора своё, и умолчания здесь нет намеренно.

`-history` — хранящиеся сообщения канала (`mid`, время создания, `expiry`, отправитель, тело), при
`-since` — строго после курсора. Удобно проверить, что сообщение действительно записалось, или где
проходит граница, за которую уже дотянулся сборщик мусора. Пределы те же, что у докачки подписчика:
не более 100 сообщений на канал и не более 200 суммарно (FR-30) — ровно двести записей означают, что
история ими не заканчивается, и продолжать надо `-since` по последнему показанному `mid`.

`-presence` — метка присутствия по каждой части канала отдельно: приватной и публичной. Обе части —
два ключа одной метки ([ADR-0009](adr/0009-presence-all-channels.md)), и расхождение между ними как
раз и видно здесь. Времени последнего обновления метки в выдаче нет: порт `Presence` отвечает на
единственный вопрос — жива ли метка прямо сейчас; срок её жизни известен и равен
`limits.online_ttl + limits.online_delta`.

`-processes` — реестр живых процессов: `uid`, `pid`, версия, число каналов и соединений WebSocket и
long-polling, признак кластера и время последней публикации записи. Реестр в памяти
(`presence.driver = "memory"`, режим `standalone` пакета и пресета) живёт в самом процессе сервера,
и `inspect` со стороны его не видит — показывает ноль процессов; там живость процесса показывают
`/readyz` и запись журнала «процесс запущен». `-tenants` — список арендаторов из всех источников
сразу, и из `[[tenant]]`, и из таблицы БД; ключ подписи в выдаче скрыт (NFR-22).

Порты открываются по надобности: `-tenants` читается и на машине, где хранилище недоступно, а шина
не поднимается вовсе — состояния она не хранит.

Вывод — текст, по строке на поле:

```
$ bsetup-pushd inspect -config /etc/bsetup-pushd/config.toml -tenant default \
      -channel 53579c023fc34a1fe22cb57a74ef5ae7 -history
арендатор: default
канал 1: приватный 53579c023fc34a1fe22cb57a74ef5ae7
  присутствие: онлайн
  последний mid: 17863560160000000000000001
история: 1 (с начала истории, не более 100 на канал и 200 суммарно)
  mid: 17863560160000000000000001
    создано: 2026-08-10T09:00:16Z
    expiry: 86400
    отправитель: BACKEND
    тело: "{\"module_id\":\"pull\",\"command\":\"message\",\"params\":{}}"
```

### 8.4. `config`

Подкоманда `config` разбирает конфигурацию, проверяет её и печатает, из каких файлов она собрана, и
итоговый набор источников состояния — то, что разрешилось из всех слоёв приоритета
(`configuration.md` §6), а не то, что записано в основном файле: адрес хранилища правят и фрагментом
`include`, и переменной окружения.
Сети здесь нет вовсе — ни биндинга слушателей, ни подключения к драйверам, — поэтому `config`
уместен и на машине, с которой Redis и СУБД недоступны. Пароль в строке подключения скрыт (NFR-22)
во всех трёх её формах — URL,
ключ=значение PostgreSQL (в том числе в кавычках) и нотации go-sql-driver; строка, в которой границу
пароля определить нельзя (например, URL с неэкранированными `/`, `?`, `#` или `%` в пароле — и
тогда, когда разбор её принимает, но `@` оказывается в пути, query или фрагменте; у `postgres://` и
`postgresql://` — и с неэкранированным `@` в пароле: pgx, как libpq, режет учётные данные по первому
`@`, а не по последнему), печатается как `[скрыто]` целиком. Параметр query скрывается по имени,
декодированному из процентов (`pass%77ord=` — это `password`), как его читает pgx. Тем же правилом живут отказы драйверов при старте `serve` и `inspect`:
неразобранная строка подключения — и URL PostgreSQL с двумя `@` до первого `/`, который pgx разобрал
бы с хвостом пароля вместо хоста, — даёт постоянный текст без цитат из неё: «символы `/ ? # @ %` в
пароле записываются как `%2F %3F %23 %40 %25`»; свой текст у формы ключ=значение PostgreSQL, — а строка PostgreSQL, которая разобралась, но с неверным параметром
(`sslmode=requir`), — причину pgx («sslmode is invalid») без самой строки. Строку, которую драйвер
отвергнет так до своего разборщика, `config` отвергает сам — тем же правилом и тем же постоянным
текстом с ключом (`store.dsn`, `bus.dsn`, `presence.dsn`, `tenants.dsn`): иначе проверка в
`ExecStartPre` была бы зелёной, а юнит уходил бы в перезапуски.

```
$ systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd \
    -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml
конфигурация корректна
файлы:
  /etc/bsetup-pushd/config.toml
  /etc/bsetup-pushd/conf.d/redis.toml
  /etc/bsetup-pushd/tenants.d/default.toml
  /etc/bsetup-pushd/tenants.d/portals.toml
режим: cluster
store: redis (dsn: redis://bspush:[скрыто]@10.0.0.10:6379/0)
bus: redis (dsn: redis://bspush:[скрыто]@10.0.0.10:6379/0)
presence: redis (dsn: redis://bspush:[скрыто]@10.0.0.10:6379/0)
арендаторы: config
арендатор default: /etc/bsetup-pushd/tenants.d/default.toml, публикация network
арендатор portal-b: /etc/bsetup-pushd/tenants.d/portals.toml, ключ из файла /etc/bsetup-pushd/keys/portal-b, публикация basic, секрет из файла /etc/bsetup-pushd/keys/portal-b.publish
арендатор portal-c: /etc/bsetup-pushd/tenants.d/portals.toml, публикация network, выключен
listener[0]: 127.0.0.1:8010 — sub
listener[1]: 127.0.0.1:9010 — pub, rest
observability: 127.0.0.1:9090
```

На машине с пакетом `config` запускается с окружением и пользователем юнита, как в примере:
переменные `BSPUSH_*` администратор держит в `/etc/default/bsetup-pushd` (§2.1), а голый вызов в
оболочке администратора их не видит и проверяет не ту конфигурацию, с которой стартует юнит.
`systemd-run -p EnvironmentFile=` читает файл тем же разбором, что `EnvironmentFile` юнита, —
значение с пробелами или кавычками не ломается, в отличие от `. /etc/default/bsetup-pushd` в
оболочке; `-` перед путём — тот же, что в юните: файл необязателен, пакет его не ставит, и без `-`
`systemd-run` отказал бы там, где юнит стартует. `-p User=bsetup-pushd` читает основной файл
(`0640 root:bsetup-pushd`), фрагменты, порталы (каталоги `2750`) и пару TLS правами пользователя
сервиса, как `ExecStartPre` юнита (§2.3): от root проверка прошла бы и там, где сервис файла не
прочтёт. Песочницу юнита команда не
воспроизводит: `ProtectHome` и `PrivateTmp` прячут от сервиса `/home`, `/root` и общий `/tmp`, и
пару TLS оттуда проверка прочтёт, а сервис — нет. Пару TLS держат в `/etc` (например,
`/etc/bsetup-pushd/tls/`, группа `bsetup-pushd`).

`файлы:` — каждый файл конфигурации в порядке чтения: основной, фрагменты `include`, файлы
арендаторов `[tenants] include` (`configuration.md`, «Файлы конфигурации»). Фрагмент, не подошедший
под шаблон, — `conf.d/50-log.conf` вместо `.toml` — виден по тому, что его в списке нет, а не только
по тому, что его настройка не действует.

За источником арендаторов — по строке на арендатора конфигурации в порядке объявления: `id` и файл,
который его объявил, — какой из файлов править. У арендатора с `key_file` в строке путь файла ключа,
затем способ защиты публикации — итоговый: у единственного арендатора без `publish_auth` это
`network`, — у `basic` с `publish_secret_file` — путь файла секрета, у выключенного
(`enabled = false`) — пометка `выключен`. Ни ключа подписи, ни секрета публикации в выводе нет ни в
каком виде — ни записанных значением, ни прочитанных из файла (NFR-22). Арендаторов таблицы БД
(`tenants.source` ∈ `{sql, both}`) `config` не показывает: базу он не открывает. Их вместе с
арендаторами файлов показывает `inspect -tenants` (§8.3). При `tenants.source = "sql"` строк
арендаторов нет вовсе: `[[tenant]]` основного файла тогда не действуют — о них предупреждение, — а
файлы арендаторов не читаются и в `файлы:` не попадают.

Следом за арендаторами печатаются адреса, которые процесс займёт, — каждый слушатель со своими
маршрутами (`TLS`, если слушатель терминирует его сам) и служебный слушатель, — тоже после всех
слоёв, в том числе переменных `BSPUSH_LISTENER_<n>_ADDRESS`.

Отказ называет файл, в котором его причина. Ошибка разбора и ключ, недопустимый в этом файле, —
путём файла в начале сообщения:
`config: /etc/bsetup-pushd/conf.d/50-log.toml: неизвестные ключи в конфигурации: log.levle`.
Нарушение у арендатора файла арендаторов — его `id` и файлом:
`арендатор "portal-b" (/etc/bsetup-pushd/tenants.d/portals.toml): key: ключ подписи пуст…`. Список
`файлы:` при отказе не печатается: stdout пуст.

Предупреждения валидатора уходят в stderr и кода выхода не меняют; неработоспособная конфигурация
даёт код 1 и перечень всех найденных проблем сразу. Код 2 — ошибка в самой командной строке:
неизвестный флаг, лишний позиционный аргумент, нет `-config`. `-h` у любой подкоманды и
`bsetup-pushd help [подкоманда]` печатают подсказку в stdout и завершаются нулём.

## 9. Обновление между версиями

Версия выпуска — тег `vX.Y.Z[-пре]`; одна строка в бинаре, пакетах и образе, и её печатают
`bsetup-pushd version`, запись журнала «процесс запущен», `inspect -processes` на общем реестре и
метка образа ([ADR-0047](adr/0047-release-from-tag.md)). Версия dpkg выводится из неё: `1.0.0` → `1.0.0-1~bookworm1`,
кандидат `1.0.0-rc.1` → `1.0.0~rc.1-1~bookworm1` — младше выпуска, поэтому кандидат обновляется
выпуском обычным апгрейдом. Что меняется в версии — заметки к выпуску на странице GitHub Releases
(раздел «[Где взять выпуск](#где-взять-выпуск)»); решения, которые меняют схему базы или
поведение, записываются в [ADR](adr/README.md). Известные ограничения — [раздел 11](#11-известные-ограничения).

**Пакет.** `apt install ./bsetup-pushd_<версия>_<дистрибутив>_<арх>.deb` (или `dpkg -i`). `prerm`
на апгрейде сервис не трогает, `postinst` перезапускает его только если он уже работал
(`deb-systemd-invoke try-restart`), и только после того, как новый бинарь принял конфигурацию
(§4.2, [ADR-0074](adr/0074-upgrade-checks-config-before-restart.md)): процесс уходит мягко —
`SERVER_RESTART` подписчикам, закрытие WebSocket кодом `1001`, — и клиенты переподключаются к новому
бинарю, докачивая пропущенное по `mid`. Перезапуск ждёт готовности нового процесса (§2.3): пока тот
мигрирует схему, апгрейд ждёт. Где `policy-rc.d` запрещает действия со службами (код 101 — образы и
chroot), апгрейд сервис не перезапускает, и новый бинарь начнёт работу после
`systemctl restart bsetup-pushd` — об этом говорит вывод апгрейда (§4.2).
Нетронутый conffile dpkg заменяет молча, а фрагменты `conf.d`, порталы `tenants.d` и
`/etc/default/bsetup-pushd` апгрейд не трогает; правивший conffile администратор на изменившей его
версии получит вопрос dpkg — неинтерактивный апгрейд тогда с `--force-confdef --force-confold`
(§4.2).

**Апгрейд пакета отказал.** apt и dpkg завершаются ошибкой, пакет недонастроен (`iF` в
`dpkg -l`), unattended-upgrades отмечает ошибку в журнале и письме отчёта. Что с сервисом — говорит
вывод `postinst`:

- **«новая версия bsetup-pushd не принимает конфигурацию»** — сервис не перезапускался, работает
  прежний процесс, и порталы обслуживаются. Причина — строками выше в выводе apt, как её печатает
  `config`. Исправить конфигурацию и проверить её той же командой, что апгрейд (§4.2), затем
  `dpkg --configure -a`: настройка проверит снова и перезапустит сервис на новой версии. Тянуть с
  исправлением не стоит: бинарь на диске уже новый, и любой перезапуск прежнего процесса — падение,
  перезагрузка, `systemctl restart` — упрётся в ту же конфигурацию;
- **«новая версия bsetup-pushd не запустилась»** — прежний процесс остановлен, новый не поднялся,
  сервис не работает. Причина — `journalctl -u bsetup-pushd -n 50 --no-pager` и
  `systemctl status bsetup-pushd`. Исправить причину, затем `dpkg --configure -a`: повтор снимает с
  юнита `failed` и запускает сервис; отключённый администратором юнит он не запускает и говорит,
  как запустить его вручную. Если новую версию вернуть в строй нельзя, а она уже мигрировала схему
  базы SQLite, — откат на прежнюю версию по копии базы, снятой перед миграцией (ниже, «Откат после
  миграции схемы SQLite»).

**Схема базы.** Версия с новой схемой мигрирует её при первом старте под блокировкой — одновременный
старт нескольких инстансов заводит её ровно один раз ([ADR-0034](adr/0034-schema-version-and-migrations.md)).
Миграции нужны права на DDL (§2.4): первый старт новой версии — с адресом владельца схемы. Схема,
заведённая более новой версией, — отказ при старте «схема базы новее, чем знает программа»: откат
`bsetup-pushd` после миграции требует восстановления базы из копии, снятой до апгрейда. Базу MySQL
и PostgreSQL копирует до апгрейда администратор их средствами; копию файла SQLite снимает сам
процесс (ниже).

**Копия файла SQLite.** Перед миграцией существующей схемы файла SQLite — хранилища, присутствия,
таблицы арендаторов — процесс снимает согласованную копию базы рядом с файлом и пишет в журнал её
путь и размер (§8.2, [ADR-0072](adr/0072-sqlite-copy-before-migration.md)). Имя копии называет
компонент, версию схемы до миграции и время UTC: `store.db.store-v1-20261115T093012Z.bak`. Новую
базу и схему, которая не меняется, процесс не копирует. Копии нужно место рядом с базой — около её
размера на каждый мигрирующий компонент файла; не снялась копия — нет места, каталог закрыт на
запись, база испорчена, — миграция не выполняется, и старт отказывает со схемой прежней версии
(раздел 10). Копия попытки, отказавшей до фиксации миграции, удаляется: перезапуски после отказа
копий не копят. Каталог базы пакета `/var/lib/bsetup-pushd`
юнит открывает на запись; база в другом каталоге требует дроп-ина с `ReadWritePaths=` — без него
отказывает уже копия. Копии лежат, пока их не удалит администратор: убедившись, что новая версия
работает, удалите их сами; `purge` пакета удаляет `/var/lib/bsetup-pushd` вместе с ними.

**Правила защиты публикации и режим процесса.** Версия, которая вводит правило проверки
конфигурации, отвергает файлы, нарушающие его, — апгрейд пакета тогда останавливается на проверке
перед перезапуском (выше, «Апгрейд пакета отказал»). Типичные случаи:

- **второй портал без `publish_auth`** (FR-62): при двух и более порталах обычного режима способ
  защиты публикации объявляется у каждого, `default` из установки тоже — `network` (публикацию
  защищает сеть) или `basic` (§12.4); исправляют файлы и повторяют проверку (`dpkg --configure -a`);
- **смена `server.cloud_mode`** — только перезапуском: `reload` меняет арендаторов, а не режим процесса, и
  файлы нового режима отвергает при работающем процессе старого. Порядок: подготовить файлы нового
  режима (арендаторы облачного режима — с `client_id`, ключом не короче 32 байт и без `publish_auth`;
  обычного — с `publish_auth`), проверить их `config` с окружением и пользователем юнита (§8.4),
  затем `systemctl restart bsetup-pushd`. Соединения оборвутся: клиенты переподключатся и докачают по
  `mid`, а портал придётся перенастроить на адреса нового режима (§12.1). Порталы разных режимов —
  разные процессы;
- **таблица арендаторов прежней сборки.** Таблицу `tenants`, заведённую сборкой до выпуска 1.0.0 (семь
  колонок, без `publish_auth` и `publish_secret`), процесс не дополняет: схема до тега правится на месте,
  и версия у такой таблицы прежняя ([ADR-0034](adr/0034-schema-version-and-migrations.md)). Чтение
  отказывает записью «таблица арендаторов создана сборкой до 1.0.0 … пересоздайте её». Пересоздайте
  таблицу по схеме [configuration.md](configuration.md) §5 (`[tenants]`) и перенесите строки или добавьте
  обе колонки сами: `ALTER TABLE tenants ADD COLUMN publish_auth TEXT NOT NULL DEFAULT ''` и так же
  `publish_secret` (у MySQL — `VARCHAR(255)`); перед правкой снимите копию базы.

**Откат после миграции схемы SQLite** — возврат копии на место базы. Всё, что записано после
миграции (история сообщений, строки арендаторов в таблице), теряется: клиенты докачают только то,
что есть в копии. Если в одном файле мигрировали несколько компонентов — хранилище и таблица
арендаторов в `store.db`, — копий у файла несколько: компоненты мигрируют по очереди (хранилище,
присутствие, арендаторы), и всё состояние до апгрейда несёт только самая ранняя копия — по времени в
имени. Проверить копию можно утилитой `sqlite3`: `sqlite3 <копия> 'SELECT * FROM schema_version'`
— все компоненты в ней обязаны быть прежних версий.

1. Остановить сервис: `systemctl stop bsetup-pushd`.
2. Вернуть копию на место базы. Журнал WAL мигрированной базы (`-wal`) и файл общей памяти
   (`-shm`) удаляются: их страницы относятся к мигрированной базе, и наложенные на копию они её
   испортят. Сначала журнал, затем копия:

   ```bash
   cd /var/lib/bsetup-pushd
   rm -f store.db-wal store.db-shm
   install -o bsetup-pushd -g bsetup-pushd -m 0640 store.db.store-v1-20261115T093012Z.bak store.db
   ```

   `install`, а не `cp -p`: файл базы обязан принадлежать пользователю сервиса, кем бы ни была
   снята копия, которую возвращают. Копия остаётся на месте — для повторной попытки. Копии других
   компонентов (присутствие и таблица арендаторов в своих файлах) возвращаются так же, каждая на
   место своего файла.
3. Поставить предыдущую версию: `dpkg -i ./bsetup-pushd_<прежняя версия>_<дистрибутив>_<арх>.deb`
   — понижение версии dpkg выполняет с предупреждением. Файл возвращён до установки: процесс,
   запущенный установкой, найдёт схему, которую знает.
4. `systemctl start bsetup-pushd`, если установка не запустила сервис сама, и проверка после
   обновления (ниже).

В Docker — то же в томе данных: остановить контейнер, любым контейнером с оболочкой, подключив к
нему тот же том, удалить `-wal` и `-shm` базы и вернуть копию на её место, затем запустить прежний
тег образа.

**Docker.** Новый тег образа и `docker compose up -d` пересоздают контейнер; `stop_grace_period: 45s`
даёт старому процессу остановиться мягко (§3.2). Том данных и смонтированный конфиг переживают
пересоздание.

**Кластер.** Инстансы обновляются по одному: сначала резервные для публикаций (`backup` в upstream
`pub`, §1.3), затем активный. Пока активный перезапускается, nginx переключает публикации на резерв —
в это короткое окно два инстанса могут выдавать `mid` вперемешку, как при любом отказе активного.
Подписчики остановленного инстанса получают `SERVER_RESTART` и переподключаются к соседям.

**Проверка после обновления** — та же, что после замены оригинала (раздел 7, шаг 5): `version`,
`/readyz`, последняя запись журнала «процесс запущен» с новой версией у каждого процесса (на общем
реестре — и `inspect -processes`), отсутствие `error` в журнале.

## 10. Типовые неисправности

| Признак | Причина | Что делать |
|---|---|---|
| Установка пакета отказывает: «сервис не запустился — установка не завершена», в журнале `address already in use` | порты `8010` и `9010` пакета заняты: на машине работает оригинальный `push-server` bitrix-env или другой сервис ([ADR-0073](adr/0073-package-generates-default-tenant-and-starts.md)) | остановить и отключить занявший порт сервис — `systemctl disable --now push-server` (раздел 7, шаг 1), затем `dpkg --configure -a` |
| Апгрейд пакета отказывает: «новая версия bsetup-pushd не принимает конфигурацию», пакет `iF` в `dpkg -l` | новый бинарь отверг конфигурацию — новое правило проверки или правка файла, которую работающий процесс ещё не читал; перезапуска не было, работает прежний процесс ([ADR-0074](adr/0074-upgrade-checks-config-before-restart.md)) | причина — строками выше в выводе apt; исправить, затем `dpkg --configure -a` (раздел 9). Ложный отказ на `key_file` из `LoadCredential=` — проверка его не видит: ключ держат в файле, который читает пользователь сервиса (§4.2) |
| Апгрейд пакета отказывает: «новая версия bsetup-pushd не запустилась», сервис не работает | новый процесс не поднялся после перезапуска: отказ миграции схемы, занятый порт, переменная `Environment=` дроп-ина юнита, которую проверка перед перезапуском не видит (§4.2) | `journalctl -u bsetup-pushd -n 50 --no-pager` и `systemctl status bsetup-pushd`; исправить, затем `dpkg --configure -a` — он снимает с юнита `failed` и запускает сервис. Новая версия мигрировала схему SQLite и вернуть её в строй нельзя — откат по копии базы (раздел 9) |
| Юнит не стартует, в журнале «арендатор "default" (…/tenants.d/default.toml): key: ключ подписи пуст» | ключ портала стёрт в `tenants.d/default.toml`; в Docker — не задан ни `BSPUSH_TENANT_DEFAULT_KEY`, ни `…_KEY_FILE` | ключ портала — `key` в `/etc/bsetup-pushd/tenants.d/default.toml` (§2.2); после пяти неудачных попыток за минуту юнит в `failed` — `systemctl reset-failed bsetup-pushd`, затем `systemctl start` (§2.3); в Docker — переменная (§3.2) |
| Юнит не стартует, в журнале «не задан ни один арендатор» или «ни один источник не дал арендатора» | первое — в конфигурации нет `[[tenant]]` при `tenants.source = "config"`; второе — при `sql` или `both` пуста таблица арендаторов, а при `both` ещё и `[[tenant]]` ([ADR-0067](adr/0067-explicit-tenants-only.md)) | при `config` — объявить `[[tenant]]`: у пакета портал — файл `tenants.d/default.toml`, который создаёт установка; удалённый возвращают файлом с `id = "default"` и ключом портала (§2.2), у однопортальных пресетов `[[tenant]]` есть в самом файле; при `sql` — добавить строку в таблицу `tenants`; при `both` — одно из двух; затем `systemctl reset-failed bsetup-pushd` и `systemctl start` (§2.3) |
| Юнит не стартует, в журнале «security.test_key короче 32 байт» | диагностический ключ подписывает каналы всех арендаторов, и короткий не принимается ([ADR-0060](adr/0060-signing-key-length.md)) | случайный ключ не короче 32 байт (`openssl rand -hex 16`) или пустой `test_key` — в бою он не нужен; затем `systemctl reset-failed bsetup-pushd` и `systemctl start` (§2.3) |
| Все подписки получают `4010`, команды браузера на `/bitrix/rest/` — `4012` | ключ или алгоритм подписи расходятся с `pull.signature_key`/`signature_algo` портала | сверить ключ (раздел 6); при нескольких порталах — ключ именно этого арендатора |
| `4036` или `4025` на всё — или `4025` у одного портала, когда другие работают | арендатор не определился по префиксу пути, `clientId` или `Host`. У одного портала — у его арендатора нет `hosts`, а арендаторов больше одного, например `default` из установки рядом с файлом второго портала: браузер `clientId` не предъявляет, и подписку без префикса пути назвать нечем; `config` и `reload` предупреждают «арендатор "default" (/etc/bsetup-pushd/tenants.d/default.toml) без hosts: при нескольких арендаторах браузеры найдут его только по префиксу пути, иначе 4025 …», процесс — записью `warn` «арендатор без hosts: …» (§8.2). Публикация с `4036` или `4025` пишет `warn` «публикация отвергнута: арендатор не определён» с кодом в `code` и причиной в `error`; атрибут `cause` есть только у `4036`, и только когда реестр отметил причину: `login` — логин Basic назвал не того, `cloud_client_id` — `clientId` облачного режима не принадлежит арендатору префикса; у `4025` и прочих `4036` его нет | `hosts` арендатора включает домен портала; публикация на внутренний адрес — с `?clientId=` или логином Basic (раздел 6); затем `systemctl reload bsetup-pushd` |
| Портал публикует, подписчики ничего не получают; растёт `bsetup_push_publish_auth_refused_total{tenant,reason}`, в журнале `warn` «публикация отвергнута: право публиковать в арендатора не доказано» | `4026`: портал код ответа не читает (§12.2). `no_password`/`wrong_password` — пароль Basic в `path_to_publish` не тот или его нет; `no_signature`/`malformed_signature`/`wrong_signature` — облачный режим: подпись, её формат (`signature_algo` ≠ `algo` арендатора) или ключ (`shared_server_key` ≠ `key`) | `reason` называет причину; сверить `path_to_publish` в базе портала (форма модуля перекрывает `.settings.php`, §6), секрет в файле и в адресе, ключ и `signature_algo` (§12.7). После смены секрета на кластере с таблицей — окно до `tenants.reload_interval` |
| Запросы по адресу с префиксом `/<id>/…` получают `404`; растёт `bsetup_push_tenant_prefix_unknown_total`, в журнале `warn` «префикс пути не называет ни одного арендатора» | первый сегмент пути — не `id` арендатора из действующего набора: опечатка в `shared_server_address` или `path_to_*`, регистр `id` не как в конфигурации, арендатор удалён или переименован (§12.7); на слушателе, открытом в интернет (сценарии 3–5, §12), — и сканер, перебирающий пути | сегмент — в атрибуте `prefix` записи; атрибут `client` сверить с адресом портала (публикация) и его пользователей (подписка): сканер приходит с постороннего адреса, и править нечего; иначе поправить адрес на портале или арендатора, затем `systemctl reload bsetup-pushd` |
| Облачный процесс не стартует: `config` отказывает «client_id не задан — в облачном режиме он обязателен» | в `tenants.d` остался портал `default` из установки пакета без `client_id`, либо `id`, `client_id` или ключ арендатора не подходят облачному режиму (хеш DEMO, ключ короче 32 байт, одинаковый у двух) | заменить `default.toml` порталом с хешем лицензии (`getPublicLicenseCode()`, §12.7) или удалить; правила — [configuration.md](configuration.md) §7 |
| Старт отказывает или перезагрузка таблицы арендаторов отвергается: в журнале `error` «перезагрузка арендаторов не удалась» каждый период, растёт `bsetup_push_driver_errors_total{driver="tenants",op="reload"}` | строка таблицы нарушает правила режима процесса (`publish_auth` не объявлен у второго портала, секрет `basic` короче 32 байт, `client_id` облачного арендатора пуст или не хеш), либо таблица заведена сборкой до 1.0.0 — отказ называет «пересоздайте её». `config`, `reload` и проверка апгрейда базу не открывают и такого не видят (§4.2); действует прежний набор | исправить строку (`UPDATE tenants …`) — следующее перечитывание применит набор; таблицу прежней сборки — пересоздать или дополнить колонками (§9) |
| Хук certbot завершается ошибкой, срок сертификата поджимает; в журнале хука отказ `systemctl reload` | `reload` проверяет конфигурацию целиком: файл портала с опечаткой (или второй портал без `publish_auth`) оставил новую пару на месте, но не применил её | применить пару одним сигналом — `systemctl kill -s HUP bsetup-pushd` (слушатель перечитывает пару независимо от арендаторов, §2.3), затем исправить конфигурацию и сделать `reload`; битую пару `reload` отвергает до сигнала, прежняя остаётся |
| Портал публикует, подписчики ничего не получают; в журнале сервера `warn` «публикация доверенного маршрута отвергнута» с кодом `4018` или `4016`, растёт `bsetup_push_publish_rejected_total` | пределы модуля `pull` выше серверных: `nginx_command_per_hit` (текстовый хит получает `200` до проверки), `limit_max_channels_per_request`, `limit_max_messages_per_request` (батч protobuf получает `400`, но PHP код ответа не читает) | вернуть их к значению не выше `[limits]` сервера или поднять предел сервера (раздел 6, [configuration.md](configuration.md) §8) |
| nginx отвечает `502` на `/bitrix/pub/`, `/bitrix/rest/` или подписку | слушатели не там, куда смотрят upstream'ы nginx: у nginx роли bitrix-env их восемь, на `WS_HOST`, а у пакета без фрагмента — пара на `127.0.0.1` | копия фрагмента `conf.d/bitrix-env.toml` с адресами `WS_HOST` (раздел 7, шаг 3), затем `systemctl restart bsetup-pushd`; итоговые адреса печатает `config` с окружением и пользователем юнита (§8.4): `systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml` |
| nginx отвечает `502` на публикации ещё несколько секунд после перезапуска сервиса, хотя `/readyz` уже `200` | upstream, отказавший при остановке, выведен воркером nginx на `fail_timeout` (умолчание — 10 с) | ждать: через `fail_timeout` после последнего отказа nginx снова пропускает; публикации этого окна PHP не повторяет (раздел 7, «После перезапуска nginx ещё до 10 с отвечает `502`») |
| nginx отвечает `413` в HTML, в журнале сервера ничего | `client_max_body_size` nginx не больше `limits.max_payload` | поднять его на `/bitrix/pub/` и `/bitrix/rest/` с запасом над `max_payload` (раздел 5) |
| В журнале и метриках все клиенты — с адреса nginx | `X-Forwarded-For` не выставлен или адрес nginx не в `security.trusted_proxies` | `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for` в каждом `location`, адрес nginx — в `trusted_proxies` (раздел 5) |
| За nginx роли bitrix-env у WebSocket и на 8893/8894 в журнале — адреса, которых нет в сети, или один адрес nginx на всех | `location /bitrix/subws/` и 8893/8894 роли не выставляют `X-Forwarded-For`, и сервер видит заголовок клиента как есть | при выключенном ограничителе частоты — только журнал, как у оригинала; включая его — `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for` в `location` `im_subscrider.conf` (раздел 7, «Адрес клиента за nginx роли выбирает клиент») |
| Апгрейд WebSocket через nginx — `400` или соединение не держится | нет `proxy_http_version 1.1` и заголовков `Upgrade`/`Connection`, либо путь апгрейда не равен `paths.subws` (сравнение точное) | блок `/bitrix/subws/` раздела 5; путь в `.settings.php` — `…/bitrix/subws/` |
| `/readyz` отвечает `503`, в журнале «… недоступно при старте» | хранилище недоступно; процесс работает и подхватит связь сам ([ADR-0035](adr/0035-unreachable-service-at-startup.md)) | восстановить СУБД или Redis; публикации до этого теряются с записью «публикация потеряна: mid не выдан» |
| Старт отказывает: «схема базы новее, чем знает программа» | откат на предыдущую версию после миграции схемы | восстановить базу из копии до апгрейда или вернуть новую версию (раздел 9) |
| Старт отказывает: «копия базы перед миграцией схемы … не снята: …; миграция не выполнена» | новая версия мигрирует существующую схему файла SQLite и не смогла снять копию базы рядом с файлом ([ADR-0072](adr/0072-sqlite-copy-before-migration.md)): нет места на диске (копии нужно около размера базы на каждый мигрирующий компонент), каталог базы закрыт на запись — база вне `/var/lib/bsetup-pushd` под песочницей юнита, — база испорчена (`VACUUM INTO` читает её целиком, причина — `database disk image is malformed`) или старт прерван | освободить место — в том числе удалить ненужные копии `*.bak` рядом с базой (§2.1) — или открыть каталог базы на запись дроп-ином юнита с `ReadWritePaths=`; испорченную базу — восстановить из резервной копии или `.recover` утилиты `sqlite3`. Затем `systemctl reset-failed bsetup-pushd` и `systemctl start bsetup-pushd`. Схема не тронута: миграция не начиналась (раздел 9) |
| Старт отказывает: схема не заведена или устарела, а прав на DDL нет | первый старт или версия с новой схемой под пользователем только с DML | первый старт — с адресом владельца схемы (§2.4) |
| Хранилище Redis отказывает при старте из-за `maxmemory-policy` | политика `allkeys-*` вытесняет счётчик `mid` (у Redis bitrix-env — `allkeys-lru`) | `noeviction` или `volatile-*`, отдельный экземпляр Redis под историю (§2.4, раздел 7) |
| SQLite: «database is locked», публикации отказывают через `busy_timeout` | в один файл пишут два процесса — не поддерживается | один процесс на файл; второй инстанс — на сетевом хранилище (§1.1, [configuration.md](configuration.md) §5) |
| После возврата Redis до 30 секунд не приходят сообщения с других инстансов, затем массово закрываются WebSocket с кодом `1012` | шина переподключается с удваивающейся паузой от 0,5 до 30 секунд и подписывается на следующей попытке; восстановив подписку, инстанс кластера снимает локальные соединения, и клиенты докачивают пропущенное за разрыв ([ADR-0044](adr/0044-bus-resync-closes-local-connections.md)) | ожидаемое поведение; растущая пауза бережёт Redis от шторма переподключений. Метрика `bsetup_push_bus_disconnect_total`, запись «связь с шиной потеряна» |
| Клиенты на медленной связи часто переподключаются, кадр закрытия `1013` | буфер писателя переполняется: клиент не успевает читать ([ADR-0043](adr/0043-writer-buffer-in-bytes.md)) | ожидаемо, клиент докачивает по `mid`; при крупных сообщениях — `server.max_buffer_bytes` |
| `systemctl start` или апгрейд пакета долго не возвращаются; `systemctl status` — `activating (start)` со строкой `Status: открытие хранилища, шины и присутствия` или `Status: загрузка арендаторов` | процесс открывает хранилище или базу арендаторов: идёт миграция схемы или СУБД отвечает медленно. Срок старта процесс на этих шагах продлевает сам (§2.3) | ждать; ход и отказы — `journalctl -u bsetup-pushd -f`. Отказ миграции или недоступная база арендаторов завершают старт ошибкой с причиной в журнале |
| Юнит не стартует: в журнале systemd «start operation timed out» и `Failed with result 'timeout'` | процесс не сообщил о готовности за `TimeoutStartSec` (90 с): завис вне открытия хранилищ и арендаторов, или до systemd не доходят его уведомления — тогда в журнале процесса `error` «уведомление systemd не отправлено» или «NOTIFY_SOCKET — не сокет Unix…» (§8.2) | последняя запись журнала процесса до таймаута называет шаг; при отказе уведомлений — дроп-ины юнита: `RestrictAddressFamilies` без `AF_UNIX` закрывает процессу сокет уведомлений. Старт, честно долгий вне миграций, — дроп-ин с `TimeoutStartSec=` |
| Юнит не стартует в непривилегированном контейнере LXC (например, Proxmox), `status=226/NAMESPACE` | ключам песочницы юнита (`PrivateTmp`, `PrivateDevices`, `ProtectSystem`, `ProtectHome`, `ProtectKernel*`, `ProtectControlGroups`, `ProtectProc`) нужны пространства имён и монтирования, которых контейнеру не дали. **На Proxmox не проверялось** — вывод по устройству systemd | сначала — вложенность контейнера (у Proxmox — `features: nesting=1`); если её дать нельзя — дроп-ин `/etc/systemd/system/bsetup-pushd.service.d/lxc.conf` с `[Service]` и строками `PrivateTmp=no`, `PrivateDevices=no`, `ProtectSystem=no`, `ProtectHome=no`, `ProtectKernelTunables=no`, `ProtectKernelModules=no`, `ProtectKernelLogs=no`, `ProtectControlGroups=no`, `ProtectProc=default`, `ProtectClock=no`, `ProtectHostname=no`, затем `systemctl daemon-reload`; ключи снимаются по одному, пока юнит не стартует, — песочница слабеет ровно на снятое (§2.3) |
| `systemctl reload` завершается ошибкой, процесс работает | подкоманда `reload` проверила набор файлов со свежим окружением и отвергла его — отказ называет файл и причину, как `config` | `systemctl status bsetup-pushd` или `journalctl -u bsetup-pushd` — текст отказа; исправить и повторить `systemctl reload` |
| `systemctl reload` прошёл, а правка не действует; растёт `bsetup_push_config_reloads_total{result="refused"}`, `systemctl status` показывает `Status: перечитывание конфигурации отвергнуто…` | процесс отверг набор уже после возврата `reload`: файл изменился между проверкой и `SIGHUP`, отказала база арендаторов или арендатор не годен настройкам работающего процесса — например, `max_payload` выше действующего `server.max_buffer_bytes` или `message_ttl` выше действующего общего | запись `error` «перечитывание конфигурации отвергнуто…» (§8.2) называет причину; правка общих настроек — `systemctl restart bsetup-pushd` |
| После замены сертификата и `systemctl reload` браузеры видят прежний сертификат; растёт `bsetup_push_tls_reloads_total{result="refused"}` | процесс не прочёл пару: файлы сменились после проверки `reload` (сертификат и ключ — от разных выпусков), путь пары изменён в конфигурации, или сигнал пришёл голым `kill -HUP` без проверки | запись `error` «пара TLS не перечитана: действует прежняя» или `warn` «…путь изменён, нужен перезапуск» (§8.2) называет файл и причину; файлы пары заменять переименованием, `systemctl reload` — после обоих; смена пути — `systemctl restart bsetup-pushd`. Срок действующей пары — `bsetup_push_tls_cert_not_after_seconds` (§8.1) |
| `systemctl reload` во время старта прошёл, а правка не действует; записи «конфигурация перечитана» нет | юнит был `activating`: systemd слил `reload` с запуском и `ExecReload` не запускал, процесс работает с файлами, прочитанными в начале старта (§2.3) | `systemctl reload bsetup-pushd` ещё раз, когда `systemctl is-active bsetup-pushd` отвечает `active` |
| После `systemctl reload` в журнале `warn` «изменения вне арендаторов не применены: нужен перезапуск» | правка вне арендаторов — слушатели, драйверы, `[limits]`, `[log]`, общая переменная `BSPUSH_` — перечитыванием не применяется (раздел 7) | `systemctl restart bsetup-pushd`, когда разрыв соединений допустим; до него действует прежнее значение |
| Переменная `BSPUSH_TENANT_<ID>_*` в дроп-ине юнита не действует после `systemctl reload` | systemd дал `reload` прежние `Environment=`: изменённый дроп-ин он читает только после `daemon-reload` | `systemctl daemon-reload`, затем `systemctl reload bsetup-pushd` |
| `kill -HUP` или `docker kill -s HUP` не применили изменённую переменную окружения | сигнал перечитывает файлы с прежним окружением процесса: новое приносит только `reload` из `ExecReload` (§2.3), а окружение контейнера неизменно до пересоздания (§3.2) | на хосте — `systemctl reload bsetup-pushd`; в контейнере — ключ через `key_file` или пересоздание контейнера |
| Контейнер: публикация с хоста на `9010` не доходит, код `000` | смонтирован фрагмент или конфиг, где публикация слушает `127.0.0.1` — loopback контейнера | в файлах контейнера слушатели — на `0.0.0.0`, наружу порт — на `127.0.0.1` хоста (§3.2) |
| Публикации отвергаются, `bsetup_push_publish_total{result="overflow"}` растёт | хранилище медленнее потока публикаций, очередь арендатора полна ([ADR-0039](adr/0039-write-before-broadcast.md)); растёт столько же и `bsetup_push_publish_untrusted_overflow_total`, а в журнале только записи с `trust=недоверенный` — очередь выше половины предела, недоверенные публикации (`/rest/`, WebSocket) отвергаются, а публикации портала ещё принимаются ([ADR-0054](adr/0054-untrusted-queue-quota.md)); `overflow` растёт быстрее `untrusted_overflow` — отвергаются и публикации портала (§8.1) | смотреть задержки `bsetup_push_store_op_duration_seconds`; быстрее хранилище или меньше поток; поток недоверенных публикаций одного клиента сдерживает ограничитель частоты (`limits.rate_limit_*`, [configuration.md](configuration.md) §5) |
| `bsetup_push_publish_total{result="unknown"}` растёт | хранилище не отвечает в `op_timeout` или теряет ответы ([ADR-0040](adr/0040-batch-commit.md)) | состояние СУБД или Redis; такие сообщения не разосланы никому (§8.1) |

## 11. Известные ограничения

Что `bsetup-pushd` не делает или делает с оговоркой. Пункты, раскрытые в других разделах и
документах, собраны здесь одной строкой со ссылкой.

- **Приёмка — на синтетическом стенде, а не на живом портале.** Стенд `make test/acceptance`
  собирает машину bitrix-env без портала: nginx из шаблонов роли, пакет под systemd в Debian 12,
  издатель в форме PHP-модуля `pull` и клиенты по правилам pull.js (раздел 7). Поведение на
  настоящем портале, в настоящем браузере и в мобильном приложении им не проверено — это
  остаточный риск замены, поэтому оригинал на время контрольного окна остаётся установленным
  (раздел 7, шаг 6).
- **Пакетов RPM для el9 нет, артефакты выпуска не подписаны.** Поставка — пакеты DEB для Debian 12
  и 13, образ и статический бинарь (раздел «Где взять выпуск»); целостность скачанного проверяет
  `SHA256SUMS`, а не подпись. На AlmaLinux и Rocky 9 — установка руками (раздел 2).
- **Уведомления на телефон идут не через push-сервер.** Их доставляет облако Bitrix
  (`cloud-messaging.bitrix24.com`), как и у оригинала; моста к GCM и APNS здесь нет, как не было и
  у него.
- **Не реализованы** лицензирование Bitrix24, регистрация (`/register-client/`, `/hostname`,
  `/servers`), `/systemctl/` и протокол v5 — запросы с его признаками отвергаются кодом `4001`
  ([ADR-0051](adr/0051-cloud-features-not-implemented.md), [ADR-0011](adr/0011-reject-protocol-v5.md)).
  Облачный режим модуля pull поддержан без регистрации — с опциями, выставленными вручную (раздел 12,
  [ADR-0076](adr/0076-pull-shared-mode-without-registration.md)).
  Смешанный кластер с оригиналом на одном Redis не поддерживается, история при замене не
  переносится ([ADR-0001](adr/0001-compatibility-boundary.md), раздел 7).
- **Волна переподключений стоит памяти**: кадр докачки в `server.max_buffer_bytes` не входит — §2.3,
  «Волна переподключений».
- **В кластере публикации — на один инстанс**, остальные — резерв; в окне переключения на резерв
  клиент long-polling может пропустить сообщение — §1.3.
- **Хранилище — единая точка отказа доставки**, как у оригинала: без него `mid` не выдаётся, а
  партия с неизвестным исходом фиксации не рассылается — [architecture.md §9](architecture.md#9-отказы-и-деградация).
- **SQLite** — один процесс на файл (§1.1); **MySQL** — 8.0.19 и новее, MariaDB не поддерживается;
  **Redis** — один узел, без Sentinel и Redis Cluster, под историю — только с `maxmemory-policy`
  `noeviction` или `volatile-*` (§2.4, [configuration.md §5](configuration.md#store-bus-presence)).
- **Две установки на одном Redis** разводятся только отдельным инстансом: имя канала шины и префикс
  ключей в конфигурации не задаются — [configuration.md §5](configuration.md#store-bus-presence).
- **Перечитывание применяет только арендаторов**: `systemctl reload` и `SIGHUP` меняют набор
  порталов без перезапуска, а слушатели, драйверы, общие `[limits]`, `[security]` и `[log]` — только
  перезапуском; живая WebSocket-сессия удалённого или сменившего ключ арендатора доживает до
  переподключения — раздел 7. Переменные окружения приносит только `systemctl reload`: голый
  `kill -HUP` и Docker их не меняют — §3.2.
- **Отказ публикации портал не видит**: `4026`, `4036` и `4025` на `pub` PHP не читает, и сообщения
  просто не доходят; искать — по метрике `bsetup_push_publish_auth_refused_total` и записям `warn`
  (раздел 12.2).
- **Защита публикации и режим процесса — на процесс.** Порталы обычного и облачного режима — разные
  процессы; смена режима — перезапуск; копия портала с общим ключом лицензии и DEMO-установка в
  облачный режим не встают (раздел 12.1).
- **Прямой TLS слушателя**: HTTP/1.1 без HTTP/2; один сертификат на слушатель (выбора по SNI нет);
  нет предела TLS-соединений до рукопожатия — его ставит файрвол; пара перечитывается по `SIGHUP`, а
  срок сертификата `/readyz` не отражает (§2.3, раздел 12.6, [ADR-0077](adr/0077-direct-tls-listener.md)).
- **Проверка сертификата публикации на портале** держится на внутреннем свойстве main и может
  перестать работать молча после обновления ядра: скрипт проверки — после каждого обновления main
  (раздел 12.7).
- **Публикации первых ~10 секунд после перезапуска теряются за nginx роли bitrix-env**: upstream
  отвечает `502` до `fail_timeout`, а модуль `pull` не повторяет; у оригинала так же — раздел 7,
  «После перезапуска nginx ещё до 10 с отвечает `502`».
- **Адрес клиента и `Host` за nginx роли bitrix-env**: на `/bitrix/subws/` и 8893/8894 адрес
  выбирает клиент, а порталы по `Host` не различаются — раздел 7, «Адрес клиента за nginx роли
  выбирает клиент», и раздел 6.
- **После разрыва с Redis** шина переподключается с паузой до 30 секунд, а восстановив подписку,
  инстанс кластера закрывает локальные WebSocket кодом `1012` — раздел 10,
  [ADR-0044](adr/0044-bus-resync-closes-local-connections.md).
- **Проверка конфигурации перед перезапуском на апгрейде** не видит дроп-инов юнита
  (`Environment=`, `User=`, свой `EnvironmentFile=` или `-config`), `LoadCredential=` и песочницы:
  отвергнутое юнитом, но принятое проверкой роняет уже перезапуск, а `key_file` из
  `$CREDENTIALS_DIRECTORY` отвергается ложно — §4.2,
  [ADR-0074](adr/0074-upgrade-checks-config-before-restart.md).
- **У `inspect` нет таймаута и отмены по сигналу**: на зависшем хранилище команда ждёт, пока её не
  прервут извне (Ctrl-C, `timeout`), — [ADR-0029](adr/0029-inspect-through-runtime-ports.md).

## 12. Сценарии эксплуатации

Шесть расстановок для порталов Битрикс: одна машина с одним порталом, несколько изолированных порталов
на одной машине, push на отдельной машине, облачный режим, кластер за балансировщиком и Docker.
Программа и ключи конфигурации одни; расстановки различаются двумя решениями — режимом процесса
(§12.1) и тем, чем браузер и PHP достают сервер. Справочник ключей — [configuration.md](configuration.md),
решения — [ADR-0075](adr/0075-publish-auth-per-tenant.md),
[ADR-0076](adr/0076-pull-shared-mode-without-registration.md),
[ADR-0077](adr/0077-direct-tls-listener.md) и [ADR-0078](adr/0078-tenant-path-prefix.md).

| № | Расстановка | Режим | Браузер | Публикация PHP | Арендатора находят по |
|---|---|---|---|---|---|
| 1 | одна машина, один портал (замена Node в bitrix-env) | обычный | nginx портала → loopback | `127.0.0.1`, `network` | единственному |
| 2 | одна машина, изолированные порталы; nginx передаёт `Host` | обычный | nginx портала → loopback, порты ниже 1024 | `127.0.0.1:890`, `basic` | `Host`; публикацию — по Basic-логину |
| 2б | то же, nginx `Host` не передаёт | обычный | nginx дописывает префикс `/<id>/` | как в 2 | префиксу и Basic-логину |
| 3 | push на отдельной машине, браузеры напрямую | обычный | `push.example.ru/<id>/bitrix/…` по TLS | внутренний адрес, `basic` | префиксу и Basic-логину |
| 4 | push на отдельной машине, облачный режим | облачный | `push.example.ru/<id>/subws/` | тот же хост, подпись | префиксу и `clientId` |
| 5 | кластер за балансировщиком, провайдер многих порталов | облачный | балансировщик → узлы | через балансировщик, подпись | префиксу и `clientId`; таблица арендаторов |
| 6 | Docker, compose рядом с порталом | обычный | nginx → контейнер | контейнер, `network` | единственному |

Блоки ```` ```toml ```` этого раздела проходит `config` (`cmd/bsetup-pushd/docs_test.go`); блоки nginx,
PHP и shell — образцы: nginx раздела 5 проверяет `make test/nginx`, остальное — приёмка
(`test/acceptance/CHECKLIST.md`) и прогон на своём портале. Имена `portal-a.example.ru` и
`push.example.ru` — условные. Ключ подписи и секрет публикации в блоках не пишутся: каждый лежит
отдельным файлом (`key_file`, `publish_secret_file`) с правами `0640 root:bsetup-pushd` в каталоге
`0750`, а `pull.signature_key` портала берёт то же значение:

```bash
install -d -m 0750 -o root -g bsetup-pushd /etc/bsetup-pushd/keys
umask 027
for f in portal-a.key portal-a.publish; do
  openssl rand -hex 32 >"/etc/bsetup-pushd/keys/$f"
  chgrp bsetup-pushd "/etc/bsetup-pushd/keys/$f"
done
```

Знаки такого значения — `0-9a-f`: годятся и ключу (не короче 32 байт для облачного режима), и секрету
публикации (`[A-Za-z0-9._~-]`, не короче 32 байт), и адресу без процентного кодирования (§12.2).
Конец строки в файле срезается. Нового ключа не нужно, если у портала он уже есть: в файл кладут
`pull.signature_key` как есть.

### 12.1. Режим процесса: обычный или облачный

`server.cloud_mode` (`false` по умолчанию, `BSPUSH_SERVER_CLOUD_MODE`) — **один на процесс**: все его
арендаторы одного режима, у режимов разные пути, разные селекторы и разная защита публикации.

| | Обычный (`false`) | Облачный (`true`) |
|---|---|---|
| Режим портала в форме модуля pull | «Использовать свой push-сервер» (`server_mode = personal`); адреса — `path_to_*` | «Использовать облачный сервер» (`server_mode = shared`); опции выставлены вручную (§12.7) |
| Пути слушателя | `/bitrix/sub/`, `/bitrix/subws/`, `/bitrix/pub/`, `/bitrix/rest/` | от корня: `/sub/`, `/subws/`, `/pub/`, `/rest/` — так портал строит адреса |
| Арендатора находят | префикс `/<id>/`; Basic-логин (только на `pub`); единственный арендатор — любой запрос; иначе `clientId`, затем `Host` | префикс; `clientId` — обязан совпасть, и у единственного арендатора; иначе `Host`; единственный арендатор |
| Защита публикации | `publish_auth`: `network` — защищает сеть; `basic` — логин `id` и пароль `publish_secret` | подпись `signature=` каждой публикации ключом и алгоритмом арендатора; `publish_auth` и секрета у арендатора нет |
| Что обязательно арендатору | при двух и более — `publish_auth` у каждого, `network` — только явно (FR-62) | `client_id` — хеш лицензии портала (32 знака `0-9a-f`, не DEMO), `key` не короче 32 байт и свой, `id` из латиницы, цифр, `.`, `_`, `-` |
| Порталы | любые, в том числе DEMO и копии с общим ключом лицензии | с лицензией; копия с тем же ключом и DEMO — нет |

Порталы разных режимов — разные процессы: вторая машина или контейнер. `systemctl restart` меняет
режим, `reload` — нет: перечитывание применяет арендаторов, а режим принадлежит процессу (запись
`warn` «изменения вне арендаторов не применены: нужен перезапуск», §8.2). Порядок смены — §9.

Выбор следует за порталом. Портал, настроенный своим push-сервером (`path_to_*`), — обычный режим,
сценарии 1, 2, 3 и 6. Портал, которому адреса строит модуль из одного имени (`shared_server_address`),
— облачный, сценарии 4 и 5: несколько порталов на одном имени различает префикс пути. Копия портала с
тем же ключом лицензии (стенд) получает тот же `client_id`, а DEMO-установка — общий для всех DEMO хеш
`9300e3d70f5eb313b91e90b11fe0bdea`: ни та, ни другая в облачном режиме рядом с боевым порталом не
работает, их подключают по сценариям 1–3.

**Пока в `tenants.d` лежит портал `default` без `client_id`**, созданный установкой пакета, облачный
режим не стартует: арендатору облачного режима нужен `client_id` (§2.2). Файл `default.toml` заменяют
порталом с настоящим `client_id` или удаляют вместе с остальными порталами обычного режима.

### 12.2. Публикация: Basic, подпись и отказ, которого не видит портал

**Basic в `path_to_publish`.** PHP-клиент Битрикса сам шлёт `Authorization: Basic` из `userinfo`
адреса (main 26.1000, `lib/web/httpclient.php:858` — `base64(rawurlencode(логин):rawurlencode(пароль))`),
поэтому портал не настраивают ничем, кроме адреса:
`http://portal-a:<секрет А>@127.0.0.1:890/bitrix/pub/`. Логин — `id` арендатора, он называет портал;
пароль доказывает право публиковать в него. Знаки секрета выбраны так, чтобы кодирование не меняло их
(`[A-Za-z0-9._~-]`): в main 21.400 заголовок собирается из `userinfo` как введён, и оба варианта дают
один результат. Условия:

- **Адрес — прямой.** Без редиректа: клиент следует ему и собирает заголовок заново из нового адреса
  (`httpclient.php:313-364`), а в нём пароля нет. Без HTTP-прокси в `http_client_options`
  (`.settings.php`): прокси увидит пароль и, как правило, не достанет до внутреннего адреса.
- **Сервер разбирает Basic только на доверенном маршруте `pub` и только если в наборе есть
  `basic`-арендатор.** `auth_basic` перед `pub` в сценарии 1 или `Authorization` в браузерном запросе
  ничего не меняют.
- **Утечки — на стороне портала.** Пароль виден тем, кто читает `.settings.php` и опцию модуля (форма
  настроек pull показывает адрес администратору); адрес без маскировки уходит в сведения, которые
  модуль security (26.200) отправляет в Битрикс при подключении «Облачного монитора»
  (`security/classes/general/tests/cloud_monitor_request.php:160-161`,
  `security/classes/general/system_information.php:229`); запись `Pull send error; remote endpoint:
  <адрес>` модуля pull 26.100 (`pull/lib/event.php:410`) и скрытый журнал `pull_log_196916_enable`
  (`pull/lib/protobuftransport.php:53`) пишут его в журналы PHP. После подключения облачного монитора
  секрет меняют. Портал, у которого эти каналы недопустимы, подключают в облачном режиме: подпись не
  открывает ключа.
- **Смена секрета — с двух сторон.** Новый секрет — файл `publish_secret_file` и `systemctl reload`,
  затем новый адрес на портале; между двумя шагами публикации получают `4026`. Двойного секрета нет.

**Подпись в облачном режиме.** Портал подписывает тело `POST` (схема №4) и `CHANNEL_ID` `GET` (схема
№5) ключом `shared_server_key` и алгоритмом `signature_algo`; сервер проверяет её ключом и `algo`
арендатора, `security.test_key` подпись публикации не проходит. Подпись не содержит времени:
перехваченную публикацию можно повторить, защиты от повтора нет (ADR-0076).

**Отказ портал не видит.** PHP ждёт ответа публикации не дольше секунды и не разбирает его
([ADR-0004](adr/0004-unconfirmed-publish.md)): сообщения просто не доходят, и ни опечатка в пароле,
ни неверный префикс на портале ничем не заметны. Искать нужно на сервере:

| Где | Что |
|---|---|
| метрика `bsetup_push_publish_auth_refused_total{tenant,reason}` | `4026`; рост — отказы защиты публикации (§8.1) |
| метрика `bsetup_push_tenant_prefix_unknown_total` | первый сегмент пути похож на `id`, а арендатора нет — опечатка в префиксе или, на слушателе из интернета, сканер путей (§8.1) |
| `warn` «публикация отвергнута: право публиковать в арендатора не доказано» | `4026`, атрибуты `tenant`, `reason` |
| `warn` «публикация отвергнута: арендатор не определён» | `4036` или `4025` на `pub`, атрибуты `code`, `error` — текст отказа — и `cause`, если причину отметил реестр: `login` или `cloud_client_id` (§8.2) |
| `warn` «префикс пути не называет ни одного арендатора» | атрибут `prefix` называет сегмент |

Записи прореживаются, метрики считают каждый отказ. Запись о `4026` — одна на окно по арендатору и
причине (ключ `publish-auth/<id>/<причина>`); ни пароля, ни логина, ни подписи, ни `clientId` в ней
нет. Запись о `4036` и `4025` — одна на окно по маршруту (ключ `publish-tenant/<маршрут>`); пароля и
логина нет и в ней, а `clientId`, если отказ из-за него, атрибут `error` цитирует, обрезанным до
256 байт. Сигнал для мониторинга — `increase(bsetup_push_publish_auth_refused_total[5m]) > 0`.
Причины отказа:

| `reason` | Почему | Что проверить |
|---|---|---|
| `no_password` | в адресе нет `логин:пароль@`, или клиент заголовок не послал | опцию `path_to_publish` в базе портала: форма модуля перекрывает `.settings.php` (§6); редирект и прокси между PHP и сервером |
| `wrong_password` | пароль не равен `publish_secret` | секрет в адресе и в файле; у кластера с таблицей арендаторов — окно после смены до `tenants.reload_interval` |
| `no_signature` | облачный процесс получил публикацию без `signature=` | портал не в режиме `shared`, или адрес — не облачный |
| `malformed_signature` | подпись не строчный hex длины дайджеста алгоритма арендатора | `signature_algo` портала равен `algo` арендатора (§12.7); «Восстановить умолчания» сбросило его в `sha1` |
| `wrong_signature` | подпись не сошлась | `shared_server_key` портала равен `key` арендатора; тело на пути не менялось |

`4036` на публикацию с `cause = login` значит, что логин назвал не того арендатора или неизвестного
(опечатка в логине), с `cause = cloud_client_id` — `clientId` облачного портала не принадлежит
арендатору префикса (расхождение `client_id` с хешем лицензии портала); `4036` без `cause` — `clientId`
обычного режима не называет арендатора или арендатор отключён. `4025` — признака нет вовсе: второй
портал публикует на общий адрес без логина, `clientId` и префикса. Отказ подписки видит браузер, и
записи о нём нет.

### 12.3. Сценарий 1: одна машина, один портал

Замена Node в bitrix-env; порядок — раздел 7. Пакет с фрагментом `conf.d/bitrix-env.toml` (слушатели
`127.0.0.1:8010–8015` — `sub`, `127.0.0.1:9010–9011` — `pub` и `rest`, пути `/bitrix/…`) и
`tenants.d/default.toml` с ключом `SECURITY_KEY` из `/etc/sysconfig/push-server-multi`. Способ защиты
публикации не объявляется: единственному арендатору он не нужен, публикацию защищает сеть
(`network`). nginx роли не меняется — `portal.example.ru/bitrix/sub/`, `/bitrix/subws/` и
`/bitrix/rest/` идут на upstream'ы, внутренний `127.0.0.1:8895/bitrix/pub/` — на `nodejs_pub` (раздел
5). `.settings.php` портала не меняется:

```php
'path_to_listener_secure'    => 'https://portal.example.ru/bitrix/sub/',
'path_to_websocket_secure'   => 'wss://portal.example.ru/bitrix/subws/',
'path_to_publish'            => 'http://127.0.0.1:8895/bitrix/pub/',
'path_to_publish_web_secure' => 'https://portal.example.ru/bitrix/rest/',
'nginx_version' => '4', 'nginx' => 'Y', 'websocket' => 'Y',
'signature_key' => '<SECURITY_KEY>', 'signature_algo' => 'sha1',
```

**Остаточный риск.** Публиковать в портал может любой локальный пользователь машины, который достаёт до
`pub` — `127.0.0.1:9010` или внутреннего `127.0.0.1:8895` за nginx: подписи у публикации нет, и это
принятый компромисс одного владельца на машине (NFR-21). Если на машине живут чужие пользователи или
второй портал — сценарий 2.

### 12.4. Сценарий 2: изолированные порталы на одной машине

Несколько порталов, у каждого свой пользователь и пул php-fpm. Изоляция держится и для публикации:
портал B не публикует в A (нужен пароль A) и не читает его статистику (служебный слушатель закрыт от
пользователей порталов, ниже). Режим обычный, способ защиты — `basic` у каждого арендатора: при двух
и более `config` и `reload` без явного `publish_auth` отказывают (FR-62).

**Порты ниже 1024.** Слушатели `sub` и `pub` сидят на портах ниже 1024 — `880` и `890`, —
которые непривилегированный пользователь не займёт, пока сервис остановлен или перезапускается.
Порт `1024` и выше сосед по машине занимает в окне перезапуска и получает пароль Basic, события и
подписанные `CHANNEL_ID`. Право слушать такие порты даёт дроп-ин `CAP_NET_BIND_SERVICE` (§2.3, блок
`privileged-ports.conf`), `systemctl daemon-reload` и `systemctl restart bsetup-pushd`; в
`path_to_publish` пишут литерал `127.0.0.1`, не `localhost`. `config` предупреждает о портах loopback
от 1024 при двух и более `basic` (NFR-35).

```toml
# conf.d/50-listeners.toml — порты ниже 1024: sub — 880, pub и rest — 890
[[listener]]
address = "127.0.0.1:880"
routes  = ["sub"]

[[listener]]
address = "127.0.0.1:890"
routes  = ["pub", "rest"]
```

Порталы — файлы `tenants.d` (`0640 root:bsetup-pushd`, каталог читает только группа сервиса — пользователи
порталов в ней не состоят). Ключ и секрет — файлами из вводной части раздела; `hosts` — домен портала,
по которому nginx с `proxy_set_header Host $host` назовёт арендатора браузера:

```toml
# tenants.d/portal-a.toml — портал А; portal-b.toml — так же со своими id, hosts и файлами
[[tenant]]
id                  = "portal-a"
hosts               = ["portal-a.example.ru"]
key_file            = "/etc/bsetup-pushd/keys/portal-a.key"
algo                = "sha256"
publish_auth        = "basic"
publish_secret_file = "/etc/bsetup-pushd/keys/portal-a.publish"
```

После `systemctl reload bsetup-pushd` порталы вступают в силу без разрыва соединений; слушатели
меняются только перезапуском (раздел 7).

**nginx** — блоки раздела 5 с `proxy_set_header Host $host` в каждом `location`, а upstream'ы смотрят на
новые порты. Внутренний `server`-блок раздела 5 (`8895`, `/bitrix/pub/`) не нужен — его убирают:
публикация идёт мимо nginx. Общий nginx на два портала различает их по `server_name`, и `Host`
доходит до сервера; в `tenants.d` у каждого арендатора — свои `hosts`:

```nginx
upstream nodejs_sub {
    keepalive 1024;
    server 127.0.0.1:880;
}

upstream nodejs_pub {
    keepalive 1024;
    server 127.0.0.1:890;
}
```

Публикация идёт мимо nginx: `/bitrix/pub/` у nginx нет вовсе (внутреннего блока `8895` тоже) — PHP
портала пишет сразу на `890` с логином `id` и паролем. Логин называет арендатора, пароль доказывает
право. `.settings.php` портала А (файл читает только пользователь портала):

```php
'path_to_listener_secure'    => 'https://portal-a.example.ru/bitrix/sub/',
'path_to_websocket_secure'   => 'wss://portal-a.example.ru/bitrix/subws/',
'path_to_publish'            => 'http://portal-a:<секрет А>@127.0.0.1:890/bitrix/pub/',
'path_to_publish_web_secure' => 'https://portal-a.example.ru/bitrix/rest/',
'signature_key' => '<ключ А>', 'signature_algo' => 'sha256',
```

**Что разделено.** Портал B с логином `portal-b` публикует только в B. Назвав A другим признаком —
`?clientId=` (если у A задан `client_id`) или `Host` A без пароля A, — он получает `4026`: A — `basic`,
и признак права не даёт. Логин B вместе с `clientId`, который B не принадлежит, — `4036`; `Host` при
логине не учитывается. Публикация `GET /bitrix/pub/?CHANNEL_ID=…` проходит те же проверки.
Статистика каждого арендатора — метка `tenant` в `/metrics` служебного слушателя, а не маршрут портала.

**Служебный слушатель** `127.0.0.1:9090` отдаёт `/metrics` с меткой `tenant` каждому локальному
пользователю, а при `pprof_enabled` с loopback в `pprof_allow` — ещё и дампы кучи; `config`
предупреждает о втором при двух и более `basic`. Доступ закрывают правилом nftables по пользователю,
который открывает сокет: мониторингу (`prometheus` — пример) и `root` разрешено, остальным
соединение сбрасывается.

```
# /etc/nftables.d/bsetup-pushd.nft — подключается в /etc/nftables.conf строкой include
table inet bsetup_pushd {
    chain output {
        type filter hook output priority filter; policy accept;
        ip daddr 127.0.0.1 tcp dport 9090 meta skuid != { root, prometheus } reject with tcp reset
    }
}
```

**Остаточные риски** (приняты, [ADR-0075](adr/0075-publish-auth-per-tenant.md)):

- **Подмена слушателя** в окне перезапуска — закрыта портами ниже 1024 и литералом `127.0.0.1`; порт
  `9090` непривилегированный, но на нём нет ни секретов, ни публикации: занявший его оставляет сервис
  без служебного слушателя, и старт отказывает (`address already in use`).
- **`trusted_proxies = ["127.0.0.1/32"]`** (nginx на той же машине) делает соседа «доверенным прокси»:
  он подменяет `X-Forwarded-For`. На предел адреса и `rate_limit_pub` для разделения порталов не
  опираются.
- **Служебный слушатель** без правила nftables открыт всем локальным пользователям.

**Проверка.** С машины, где работает сервис: публикация верным паролем доходит до подписчика, чужим —
отвечена кодом `4026`, а логин портала B вместе с `clientId`, который B не принадлежит, — `4036`. Ответ —
тело и код `400`:

```bash
# чужой пароль: «4026: Wrong request signature.»
curl -s -w '\n%{http_code}\n' -u portal-a:wrong -X POST --data-binary '{}' \
  'http://127.0.0.1:890/bitrix/pub/?CHANNEL_ID=x'

# логин B с чужим clientId — любым, кроме client_id портала B: «4036: Wrong Client Id.»
curl -s -w '\n%{http_code}\n' -u portal-b:<секрет B> -X POST --data-binary '{}' \
  'http://127.0.0.1:890/bitrix/pub/?CHANNEL_ID=x&clientId=someone-else'
```

И `bsetup_push_publish_auth_refused_total{tenant="portal-a",reason="wrong_password"}` вырос (§12.2).
При остановленном сервисе посторонний не займёт порт ниже 1024: непривилегированный
`nc -l 127.0.0.1 890` получает `Permission denied`.

### 12.5. Сценарий 2б: nginx не передаёт `Host`

nginx роли bitrix-env `Host` не передаёт (§6, §7), и порталы по `Host` не различаются. Тогда nginx
каждого портала дописывает его префикс: `proxy_pass` с URI заменяет путь совпавшего `location`, и сервер
срезает сегмент `/<id>/` до сопоставления маршрута ([ADR-0078](adr/0078-tenant-path-prefix.md)):

Блоки — по образцу раздела 5 (`map $http_upgrade $connection_upgrade` — оттуда же):

```nginx
location ^~ /bitrix/subws/ {
    proxy_pass http://127.0.0.1:880/portal-a/bitrix/subws/;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 43800s;
    proxy_send_timeout 43800s;
}

location ^~ /bitrix/sub/ {
    proxy_pass http://127.0.0.1:880/portal-a/bitrix/sub/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_read_timeout 60s;
}

location ^~ /bitrix/rest/ {
    proxy_pass http://127.0.0.1:890/portal-a/bitrix/rest/;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    client_max_body_size 2m;
    proxy_read_timeout 10s;
}
```

`hosts` у арендаторов не нужны: подписку и `/bitrix/rest/` называет префикс. `.settings.php` и
публикация — как в сценарии 2: `path_to_publish` идёт мимо nginx с логином `id` и паролем.
Конфигурацию nginx роли bitrix-env меню роли может перегенерировать при обновлении — правки ведут своим
файлом и возвращают после обновления роли (§7). `id` арендатора — латиница, цифры, `.`, `_`, `-`:
не-латинский `id` префиксом недостижим, и `config` предупреждает об этом (FR-64).

### 12.6. Сценарий 3: push на отдельной машине, браузеры напрямую

Портал на ВМ `10.0.0.10`, push на `10.0.0.5`; наружу `push.example.ru` → `10.0.0.5:443`; порталы
различает префикс пути `/<id>/` — браузеры ходят на одно имя и один сертификат. Режим обычный: порталы
со своими `path_to_*`, публикация — `basic` по закрытой сети. Порт `443` ниже 1024: дроп-ин §2.3.
Пара TLS — `/etc/bsetup-pushd/tls/` (§2.3, сертификат — certbot с хуком оттуда).

```toml
# conf.d/50-listeners.toml — 443: подписка и rest по TLS; публикация — на внутреннем адресе
[[listener]]
address = "0.0.0.0:443"
routes  = ["sub", "rest"]

[listener.tls]
cert_file = "/etc/bsetup-pushd/tls/fullchain.pem"
key_file  = "/etc/bsetup-pushd/tls/privkey.pem"

# Файрвол: к 9010 допущены только ВМ порталов.
[[listener]]
address = "10.0.0.5:9010"
routes  = ["pub"]
```

```toml
# conf.d/60-edge.toml — прямой выход в интернет: пределы адреса и частоты, прокси нет
[security]
trusted_proxies = []

[limits]
max_connections          = 20000
max_connections_per_addr = 50
rate_limit_enabled       = true
rate_limit_sub_rps       = 5
rate_limit_sub_burst     = 20
rate_limit_pub_rps       = 50
rate_limit_pub_burst     = 200
```

Арендаторы — как в сценарии 2, без `hosts`. `config` предупредит о двух вещах, и обе ожидаемы:
предел адреса при пустом `trusted_proxies` («на прямом слушателе без прокси предупреждение можно не
учитывать») и арендатор без `hosts` («браузеры найдут его только по префиксу пути» — так и задумано,
FR-64). `.settings.php` портала А:

```php
'path_to_listener_secure'        => 'https://push.example.ru/portal-a/bitrix/sub/',
'path_to_modern_listener_secure' => 'https://push.example.ru/portal-a/bitrix/sub/',
'path_to_websocket_secure'       => 'wss://push.example.ru/portal-a/bitrix/subws/',
'path_to_publish'                => 'http://portal-a:<секрет А>@10.0.0.5:9010/bitrix/pub/',
'path_to_publish_web_secure'     => 'https://push.example.ru/portal-a/bitrix/rest/',
'signature_key' => '<ключ А>', 'signature_algo' => 'sha256',
```

**Префикс в `path_to_*` — только при прямом подключении к слушателю** или за nginx со своим `location` на
`/<id>/…`: `location /bitrix/…` роли bitrix-env префикса не пропустит. Незащищённые адреса
(`path_to_listener`, `path_to_websocket`, `path_to_publish_web`) нужны порталу, который отдаётся и по
HTTP; у слушателя порта `80` нет. Слушатель отвечает только по HTTP/1.1: HTTP/2 на нём выключен, он нужен
перехвату соединения WebSocket.

**Публикация идёт по закрытой сети открытым HTTP.** `basic` защищает от соседей по сети и от публикации
в чужой портал; сам пароль в сети открыт тому, кто её слушает, поэтому `10.0.0.0/24` — закрытая сеть, а
не интернет. `network` — только если файрвол пускает к `10.0.0.5:9010` ВМ одного владельца. Портал, для
которого пароль в открытой сети недопустим, подключают в облачном режиме (сценарий 4).

**Остаточные риски** (приняты, [ADR-0077](adr/0077-direct-tls-listener.md)):

- **Нет предела TLS-соединений до рукопожатия:** `max_connections` считает принятые, а простой
  keep-alive держит `server.idle_timeout` (120 с). Закрывают файрвол (предел одновременных соединений
  с адреса на `443`, `ct count` в nftables) и короткий `idle_timeout`.
- **Оракул.** Префикс неизвестного `id` отвечает `404` против прочих ответов, `4036` у отключённого
  арендатора — подписка из интернета узнаёт существующие `id`. Принято: в облачном режиме `id` и так
  лежит в конфигурации каждого браузера, а `4036` нужен для диагностики.
- **Сертификат один на слушатель** (выбора по SNI нет, [ADR-0077](adr/0077-direct-tls-listener.md)):
  порталам на разных именах — wildcard или список имён в сертификате, либо отдельный слушатель на своём
  IP. С префиксом имя одно, и вопрос не встаёт.

**Проверка TLS.** До и после замены пары и `systemctl reload` — разные серийные номера при прежнем
`MainPID` (`openssl s_client -connect 127.0.0.1:443 -servername push.example.ru </dev/null 2>/dev/null |
openssl x509 -noout -serial`; без `-servername` отдаётся та же пара, SNI не нужен).

### 12.7. Сценарий 4: push на отдельной машине, облачный режим

Портал настроен облачным режимом модуля pull с опциями, выставленными вручную, — без регистрации и
сервера лицензий ([ADR-0076](adr/0076-pull-shared-mode-without-registration.md)). Порталы различает
префикс `/<id>/` и `clientId`, один хост и один сертификат — на всех. Публикацию защищает подпись, и сеть
для неё закрывать не нужно: подделка без ключа невозможна, а перехват закрыт проверкой сертификата на
стороне портала (ниже). Порт `443` ниже 1024 — дроп-ин §2.3; пара TLS — `/etc/bsetup-pushd/tls/`.

```toml
# conf.d/50-cloud.toml — облачный режим: пути от корня, подписка, публикация и rest на 443
[server]
cloud_mode = true

[[listener]]
address = "0.0.0.0:443"
routes  = ["sub", "pub", "rest"]

[listener.tls]
cert_file = "/etc/bsetup-pushd/tls/fullchain.pem"
key_file  = "/etc/bsetup-pushd/tls/privkey.pem"

[limits]
max_connections_per_addr = 50
rate_limit_enabled       = true
rate_limit_pub_rps       = 50
rate_limit_pub_burst     = 200
rate_limit_sub_rps       = 5
rate_limit_sub_burst     = 20
```

Пути слушателя в облачном режиме по умолчанию — от корня (`/sub/`, `/subws/`, `/pub/`, `/rest/`), как их
строит портал; явные `[paths]` допустимы за nginx, который переписывает пути, и `config` о них
предупреждает. `id` — префикс пути, поэтому только латиница, цифры, `.`, `_`, `-`, начало — буква или
цифра. Портал `default`, созданный установкой, удаляют или заменяют (§12.1).

```toml
# tenants.d/portal-a.toml — облачный арендатор: хеш лицензии, ключ не короче 32 байт
[[tenant]]
id        = "portal-a"
client_id = "0123456789abcdef0123456789abcdef"
key_file  = "/etc/bsetup-pushd/keys/portal-a.key"
algo      = "sha256"
```

`client_id` — не образец: это `md5('BITRIX' . ключ лицензии . 'LICENCE')` (`getPublicHashKey()`), его
называет сам портал — первая строка сниппета ниже. Ключ `DEMO` и пустой ключ лицензии дают общий для
всех DEMO-установок хеш `9300e3d70f5eb313b91e90b11fe0bdea`, который `config` отвергает. Копия портала с
тем же ключом лицензии получит тот же `client_id`: на одном облачном процессе с боевым порталом её не
объявить.

**Опции портала** выставляют методами модуля — теми, которыми регистрация записывает свой результат
(здесь и ниже файлы модуля pull — по версии 26.100: `pull/lib/sharedserver/client.php:26-40`), в порядке
формы настроек (`pull/options.php:60-76`), — в «Командной PHP-строке»
(`/bitrix/admin/php_command_line.php`), один раз от администратора:

```php
echo \Bitrix\Pull\SharedServer\Client::getPublicLicenseCode(), "\n";   // → client_id арендатора
\CPullOptions::SendConfigDie();
\CPullOptions::SetQueueServerMode(\CPullOptions::SERVER_MODE_SHARED);
\Bitrix\Pull\SharedServer\Config::setServerAddress('push.example.ru/portal-a');
\Bitrix\Pull\SharedServer\Config::setSignatureKey('<ключ А>');
\Bitrix\Pull\SharedServer\Config::setRegistered(true);
\Bitrix\Main\Config\Option::set('pull', 'signature_algo', 'sha256');
\CPullOptions::SetQueueServerStatus('Y');
\CPullOptions::SetConfigTimestamp();
```

- **Адрес** `push.example.ru/portal-a` — хост (и порт, если не `443`) и `id` арендатора **без схемы, без
  завершающего `/`, без `?` и `#`**, регистр `id` — как в конфигурации: модуль склеивает адреса строкой
  (`pull/lib/sharedserver/config.php:60-102`), и лишний `/` даёт `//` и `400`. Адреса портала становятся
  `https://push.example.ru/portal-a/pub/`, `wss://push.example.ru/portal-a/subws/`, `…/subws/` для
  long-polling и `https://push.example.ru/portal-a/rest/`; pull.js и мобильный клиент берут их из
  конфигурации как есть.
- **Ключ** подписи в облачном режиме — `shared_server_key` (`Config::setSignatureKey`), а не
  `CPullOptions::SetSignatureKey`: модуль берёт его через `SharedServer\Config::getSignatureKey()`
  (`pull/lib/config.php:265-275`). Он равен `key` арендатора.
- **Алгоритм** — `signature_algo`, значение из `sha1` … `sha512`, равное `algo` арендатора; умолчание
  у обоих — `sha1`. Другой алгоритм у портала даёт `malformed_signature` на каждую публикацию (§12.2).
- **Форму настроек модуля** при `registered_on_shared_server != Y` не сохраняют: форма в облачном
  режиме пытается зарегистрироваться на `https://<адрес>/register-client/`
  (`pull/lib/sharedserver/config.php:50-53`), которого у сервера нет (`options.php:67-77`).
  **«Восстановить умолчания»** не нажимают: кнопка стирает опции из `default_option.php` — среди них
  `server_mode` и `signature_algo` (`options.php:39-46`; `default_option.php:42` и `:35`) — и портал
  возвращается в обычный режим с `sha1`.
- **Обратный путь** — форма: «Использовать свой push-сервер» возвращает режим `personal` и снимает
  регистрацию (`options.php:84-94`); адреса `path_to_*` — прежние.

**Проверка сертификата на портале.** PHP при публикации выключает проверку сертификата
(`disableSslVerification()` — `pull/classes/general/pull_channel.php:678`,
`pull/lib/protobuftransport.php:44`), и посредник в сети читает события и повторяет публикации. На
стороне портала это нейтрализуется в main 26.150, 26.700 и 26.1000 (в 21.400 события нет, промежуточные
версии не проверены): `HttpClient` шлёт событие `main:OnHttpClientBuildRequest` в `buildRequest()`
(`main/lib/web/httpclient.php:901`) до `createHandler()`, где читается `sslVerify` (`:1012`).
Обработчик включает флаг обратно. Регистрировать его можно только через
`\Bitrix\Main\EventManager::getInstance()->addEventHandler`; значение возврата — `null`. В
`local/php_interface/init.php`:

```php
use Bitrix\Main\EventManager;
use Bitrix\Main\Web\Http\RequestEvent;
use Bitrix\Main\Web\HttpClient;

if (!function_exists('bsetupRequireTls')) {
    /**
     * Включает проверку сертификата у запросов HttpClient к хосту $host.
     */
    function bsetupRequireTls(string $host): void
    {
        EventManager::getInstance()->addEventHandler(
            'main',
            'OnHttpClientBuildRequest',
            function (RequestEvent $event) use ($host): void {
                if ($event->getRequest()->getUri()->getHost() !== $host) {
                    return;
                }
                $enable = function (): void {
                    $this->sslVerify = true;
                };
                \Closure::bind($enable, $event->getClient(), HttpClient::class)();
            }
        );
    }
}

bsetupRequireTls('push.example.ru');
```

Запросы `HttpClient` к другим хостам не меняются. Две оговорки. Флаг `sslVerify` — внутреннее
свойство main, и обновление ядра может перестать его читать: обработчик тогда молча перестанет
работать. Если в `.settings.php` стоит `http_client_options['sendEvents'] = false`, событие не
шлётся вовсе. Подписочная часть «Проверки системы» ходит собственным сокетом (`fsockopen`, main 26.1000,
`main/classes/general/site_checker.php:442`) и обработчика не видит; публикация проверки — тот же
`CPullChannel::Send` через `HttpClient`, и сертификат при ней проверяется.

**Проверка наличия события и работы обработчика** — после установки и после каждого обновления main:

```bash
grep -n OnHttpClientBuildRequest /var/www/portal/bitrix/modules/main/lib/web/httpclient.php
```

Строка, где `new Http\RequestEvent($this, $request, 'OnHttpClientBuildRequest')`, должна быть; в
версии без неё обработчик не сработает, и защитой остаётся сеть. Работу проверяет скрипт на
самоподписанном хосте: запрос с выключенной проверкой, как у pull, к хосту под обработчиком обязан
отказать, а к хосту без обработчика — пройти.

```php
<?php
// check-push-tls.php — обработчик TLS из init.php действует.
// Запуск от пользователя портала: php check-push-tls.php /var/www/portal
// Нужен самоподписанный сервер на этой же машине:
//   openssl s_server -accept 8443 -www -cert /tmp/self.pem -key /tmp/self.key
use Bitrix\Main\Web\HttpClient;

$_SERVER['DOCUMENT_ROOT'] = $argv[1] ?? '/var/www/portal';
const NO_KEEP_STATISTIC = true;
const NOT_CHECK_PERMISSIONS = true;
require $_SERVER['DOCUMENT_ROOT'] . '/bitrix/modules/main/include/prolog_before.php';

if (!function_exists('bsetupRequireTls')) {
    fwrite(STDERR, "FAIL: init.php не подключён, функции bsetupRequireTls нет\n");
    exit(1);
}
bsetupRequireTls('127.0.0.1');   // та же функция, что защищает push.example.ru

// Запрос так, как его делает pull: проверка сертификата выключена.
$probe = function (string $url): array {
    $client = new HttpClient(['socketTimeout' => 5, 'streamTimeout' => 5]);
    $client->setPrivateIp(true);
    $client->disableSslVerification();
    return [$client->get($url) !== false, implode('; ', $client->getError())];
};

[$plainOk, $plainError] = $probe('https://localhost:8443/');     // хост без обработчика
[$guardedOk, $guardedError] = $probe('https://127.0.0.1:8443/'); // хост под обработчиком

if (!$plainOk) {
    fwrite(STDERR, "FAIL: тестовый сервер не отвечает: $plainError\n");
    exit(1);
}
if ($guardedOk) {
    fwrite(STDERR, "FAIL: самоподписанный сертификат принят — обработчик не включил проверку\n");
    exit(1);
}
echo "OK: хост без обработчика принят, хост под обработчиком отвергнут ($guardedError)\n";
```

```bash
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -keyout /tmp/self.key -out /tmp/self.pem
openssl s_server -accept 8443 -www -cert /tmp/self.pem -key /tmp/self.key &
sudo -u portal-a php check-push-tls.php /var/www/portal    # пользователь php-fpm портала
kill %1; rm /tmp/self.key /tmp/self.pem
```

Скрипт печатает `OK` или `FAIL` и завершается кодом `0` или `1`. Его гоняют после установки обработчика и
после каждого обновления main — второй рубеж, раз обработчик опирается на внутреннее свойство. Вторая
проверка — живая: публикация на `push.example.ru` с подменённым сертификатом (самоподписанный на тестовом
хосте под именем из `bsetupRequireTls`) падает на проверке, с действительным — проходит.

**Остаточные риски** (приняты, [ADR-0076](adr/0076-pull-shared-mode-without-registration.md)):

- **Без обработчика TLS** (main без события или `sendEvents = false`) посредник читает события,
  повторяет публикации, а текстовую перенаправляет в любой канал арендатора: `CHANNEL_ID` текстового
  `POST` вне подписи. Мера — обработчик; на main без события — ограничение сети.
- **Обработчик опирается на внутреннее свойство main** и может перестать работать молча — скрипт
  проверки после каждого обновления main.
- **Повтор.** Подпись не содержит ни времени, ни одноразового значения: перехваченную публикацию
  можно повторить; защиты от повтора нет.
- **Подпись канала равна подписи тела.** Пользователь портала знает подпись своего канала (HMAC ключа
  арендатора над строкой канала) и может прислать её текстовым `POST` с телом-строкой канала в любой
  канал арендатора. Тело — не JSON, и клиент такое событие отбросит; принято, отклонение текстового
  режима сломало бы «Проверку системы».
- **Тело читается до проверки HMAC:** неаутентифицированный клиент заставляет дочитать тело до
  `max_payload` арендатора. Меры — `server.read_body_timeout`, `rate_limit_pub_rps` (предупреждение
  NFR-35, если не задан).
- **Оракул.** `4036` против `4026` на публикацию с чужим `clientId` говорит, есть ли арендатор с таким
  `client_id`; `404` на подписку с неизвестным префиксом — есть ли такой `id`. Принято: хеш лицензии
  портал и так отдаёт каждому браузеру в подписке, `id` лежит в адресе каждого браузера, а `4036` нужен
  для диагностики. Прочие риски прямого TLS — как в сценарии 3 (§12.6).
- **Копии и DEMO** на облачный процесс не встают (§12.1).

Приёмка на живом портале: «Проверка системы» проходит; звонок (пинги участникам) и набор текста в
виджете открытых линий доходят через `/<id>/rest/`; подмена подписи даёт `4026` в журнале сервера;
опечатка в `<id>` — `warn` «префикс пути не называет ни одного арендатора»; портал с ключом DEMO
конфигурацией не принимается (`test/acceptance/CHECKLIST.md`).

### 12.8. Сценарий 5: кластер за балансировщиком

Провайдер многих порталов или установка, которой одного процесса мало. Балансировщик `10.0.1.2`
терминирует TLS `push.example.ru`, узлы `10.0.1.11–13` слушают открытый HTTP в закрытой сети, Redis —
`10.0.1.20`, PostgreSQL — `10.0.1.21`. Портал настраивается как в сценарии 4 (master и slave Битрикс
читают одни опции из общей базы; `init.php` с обработчиком TLS — одинаковый на обоих).

Подписки распределяются по всем узлам, а публикации — **на один активный узел**, остальные — резерв
(`backup`): порядок публикаций портала держит конвейер одного процесса (§1.3). Пути `pub` и `rest`
начинаются после префикса `/<id>/`, поэтому балансировщик различает их регулярным `location`:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream bsetup_push_sub {
    server 10.0.1.11:8080;
    server 10.0.1.12:8080;
    server 10.0.1.13:8080;
}

upstream bsetup_push_pub {
    server 10.0.1.11:8080;
    server 10.0.1.12:8080 backup;
    server 10.0.1.13:8080 backup;
}

server {
    listen 443 ssl;
    server_name push.example.ru;

    ssl_certificate     /etc/nginx/tls/push.example.ru.crt;
    ssl_certificate_key /etc/nginx/tls/push.example.ru.key;

    location ~ ^/[^/]+/(pub|rest)/ {
        proxy_pass http://bsetup_push_pub;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_ignore_client_abort on;
        client_max_body_size 2m;
        proxy_read_timeout 10s;
    }

    location / {
        proxy_pass http://bsetup_push_sub/;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;
        proxy_read_timeout 1h;
    }
}
```

Регулярный `location` nginx не принимает URI в `proxy_pass` и отдаёт серверу сырой путь — в отличие от
`location /`, где `proxy_pass …/` передаёт нормализованный. Это не дыра: сервер сам отвергает
неканонический путь (`400`, [ADR-0033](adr/0033-canonical-request-target.md)), и `/<id>/sub/../pub/` до
маршрута не дойдёт.

Узел `10.0.1.11` (остальные — со своим адресом); общие настройки одинаковы на всех узлах:

```toml
# conf.d/50-cluster.toml — узел 10.0.1.11: облачный режим, общие база, Redis и таблица арендаторов
[server]
mode       = "cluster"
cloud_mode = true

[[listener]]
address = "10.0.1.11:8080"
routes  = ["sub", "pub", "rest"]

[security]
trusted_proxies = ["10.0.1.2/32"]

# Файрвол: балансировщик и мониторинг.
[observability]
address = "10.0.1.11:9090"

[tenants]
source  = "sql"
include = []                     # файлы tenants.d при source = "sql" не действуют
dsn     = "postgres://bsetup:secret@10.0.1.21:5432/bsetup_push?sslmode=require"

[store]
driver = "postgres"
dsn    = "postgres://bsetup:secret@10.0.1.21:5432/bsetup_push?sslmode=require"

[bus]
driver = "redis"
dsn    = "redis://10.0.1.20:6379/0"

[presence]
driver = "redis"
dsn    = "redis://10.0.1.20:6379/1"

[limits]
max_connections_per_addr = 50
rate_limit_enabled       = true
rate_limit_pub_rps       = 50
rate_limit_pub_burst     = 200
rate_limit_sub_rps       = 5
rate_limit_sub_burst     = 20
```

Пароли строк подключения — не в файле, а переменными окружения (`BSPUSH_STORE_DSN`,
`BSPUSH_TENANTS_DSN`, `BSPUSH_BUS_DSN`, `BSPUSH_PRESENCE_DSN`) в `/etc/default/bsetup-pushd`
(§2.1): `secret` в блоке — образец.

Подключение портала — строка таблицы, без перезапуска: узлы видят её через `tenants.reload_interval`
(по умолчанию 30 с). Облачному арендатору `publish_auth` и `publish_secret` пусты, `hosts` — тоже:

```sql
INSERT INTO tenants (id, name, sign_key, algo, hosts, client_id, enabled, publish_auth, publish_secret)
VALUES ('portal-a', 'Портал А', '<ключ А>', 'sha256', '', '<хеш лицензии А>', 1, '', '');
```

Отключение — `enabled = 0`, а не удаление строки ([configuration.md](configuration.md) §5,
«`[tenants]`»). Строка, нарушающая правила режима (ключ короче 32 байт, `client_id` не хеш,
`publish_auth` у облачного арендатора), `config` и `reload` не видны: её отвергает процесс — при старте и
при каждой перезагрузке таблицы (§10).

Что держать в уме:

- **Участок балансировщик → узел — закрытая сеть** или TLS до узла. `basic` при TLS только на
  балансировщике допустим лишь в закрытой сети.
- **Балансировщик L7** дописывает `X-Forwarded-For`; его `/32` — в `trusted_proxies`, иначе предел адреса
  и `rate_limit` считают весь интернет одним клиентом. **Балансировщик L4** заголовка не дописывает:
  пределы адреса и `rate_limit` не включают.
- **`observability.address`** — доступный балансировщику и мониторингу, закрытый файрволом от
  остальных.
- **`/readyz` не отражает** ни отказ перечитывания таблицы или файлов, ни срок сертификата: следить за
  `bsetup_push_config_reloads_total{result="refused"}`, `bsetup_push_driver_errors_total{driver="tenants",
  op="reload"}` и (у узла с TLS) `bsetup_push_tls_cert_not_after_seconds` на каждом узле; срок
  сертификата балансировщика — мониторингом самого nginx.
- **Ротация секрета и ключа** — окно рассинхрона узлов до `reload_interval`: пока не прочитала таблицу
  последний узел, публикации и подписи на нём идут со старым значением. Двойного секрета нет:
  ключ меняют строкой таблицы и новым значением на портале одновременно; окно — отказы
  `wrong_signature` (§12.2).
- **Обычный режим в кластере** — так же, но `pub` слушает внутренний балансировщик, а порталы
  публикуют на `http://portal-a:<секрет>@push-int.example.ru/bitrix/pub/` (`basic`, без префикса: он
  нужен браузеру, а не публикации).
- **Публикации — на один активный узел**; при отказе активного — окно, в котором клиент long-polling
  может пропустить сообщение (§1.3).

### 12.9. Сценарий 6: Docker рядом с порталом

Образ слушает `8080` (`sub`) и `9010` (`pub`, `rest`); ключ — переменная `BSPUSH_TENANT_DEFAULT_KEY` или
файл (`…_KEY_FILE`, Docker secret, §3.5). Режим обычный, портал один: способ защиты публикации ему не
нужен (`network` — порт публикации публикуют на `127.0.0.1` хоста, §3.2). Браузеру сервер отдают двумя
способами.

**Через nginx портала.** nginx проксирует `/bitrix/sub/` и `/bitrix/subws/` на `push:8080`,
`/bitrix/rest/` — на `push:9010`; `path_to_publish = 'http://push:9010/bitrix/pub/'`, если PHP и
контейнер в одной сети compose, или `http://127.0.0.1:9010/bitrix/pub/` на хосте. Блоки раздела 5 те же,
меняются только upstream'ы.

**Прямой TLS без nginx.** Браузеру нужны `sub`, `subws` и `rest` по одному адресу с TLS, поэтому
слушатель `0` переезжает на порт `8443` образа вместе с `rest` (`BSPUSH_LISTENER_0_ROUTES=sub,rest`), а
слушатель `1` остаётся одной публикацией (`BSPUSH_LISTENER_1_ROUTES=pub`): иначе `/bitrix/rest/` — звонки
и открытые линии — оказался бы на `9010`, опубликованном только на `127.0.0.1` хоста. `-p 443:8443`,
пара TLS — каталогом: файл, смонтированный поодиночке, атомарную замену (`mv`) не увидит. Ключ —
файлом:

```bash
docker run -d --name bsetup-pushd \
  -e BSPUSH_TENANT_DEFAULT_KEY_FILE=/run/secrets/default-key \
  -e BSPUSH_LISTENER_0_ADDRESS=0.0.0.0:8443 \
  -e BSPUSH_LISTENER_0_ROUTES=sub,rest \
  -e BSPUSH_LISTENER_0_TLS_CERT_FILE=/etc/bsetup-pushd/tls/fullchain.pem \
  -e BSPUSH_LISTENER_0_TLS_KEY_FILE=/etc/bsetup-pushd/tls/privkey.pem \
  -e BSPUSH_LISTENER_1_ROUTES=pub \
  -v /srv/push/secrets:/run/secrets:ro \
  -v /etc/bsetup-pushd/tls:/etc/bsetup-pushd/tls:ro \
  -p 443:8443 -p 127.0.0.1:9010:9010 \
  --stop-timeout 45 bsetup-pushd:local
```

`.settings.php` портала: `path_to_listener_secure` и `path_to_modern_listener_secure` —
`https://push.example.ru/bitrix/sub/`, `path_to_websocket_secure` —
`wss://push.example.ru/bitrix/subws/`, `path_to_publish_web_secure` —
`https://push.example.ru/bitrix/rest/`, `path_to_publish` — `http://127.0.0.1:9010/bitrix/pub/` (PHP на
том же хосте или в сети compose — `http://push:9010/…`). Без `basic`: один портал, публикацию защищает
сеть; второй портал на этом контейнере потребует `publish_auth` у каждого (§12.1) и префикс `/<id>/`
(сценарий 3). `config` предупредит о пределах адреса и частоты на слушателе с TLS (§12.6): их задают
переменными `BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR`, `BSPUSH_LIMITS_RATE_LIMIT_ENABLED`,
`BSPUSH_LIMITS_RATE_LIMIT_SUB_RPS` и `BSPUSH_LIMITS_RATE_LIMIT_PUB_RPS`.

**Облачный режим в контейнере.** Портал строит все адреса из одного `shared_server_address` со схемами
`https://` и `wss://` — один хост и порт и нужен TLS (§12.7). Образ разводит `sub` на `8080` и `pub`,
`rest` на `9010`, а облачному порталу нужен один адрес: слушатель `0` берёт все три маршрута и TLS, порт
`9010` не публикуют (`-p 127.0.0.1:9010:9010` не нужен). `server.cloud_mode` — переменная процесса, а
`client_id` — арендатора `default` (хеш лицензии портала, не DEMO; ключ — не короче 32 байт):

```bash
docker run -d --name bsetup-pushd \
  -e BSPUSH_SERVER_CLOUD_MODE=true \
  -e BSPUSH_TENANT_DEFAULT_KEY_FILE=/run/secrets/default-key \
  -e BSPUSH_TENANT_DEFAULT_CLIENT_ID=<хеш лицензии портала> \
  -e BSPUSH_LISTENER_0_ADDRESS=0.0.0.0:8443 \
  -e BSPUSH_LISTENER_0_ROUTES=sub,pub,rest \
  -e BSPUSH_LISTENER_0_TLS_CERT_FILE=/etc/bsetup-pushd/tls/fullchain.pem \
  -e BSPUSH_LISTENER_0_TLS_KEY_FILE=/etc/bsetup-pushd/tls/privkey.pem \
  -v /srv/push/secrets:/run/secrets:ro \
  -v /etc/bsetup-pushd/tls:/etc/bsetup-pushd/tls:ro \
  -p 443:8443 \
  --stop-timeout 45 bsetup-pushd:local
```

Адрес портала — `push.example.ru/default` (`id` арендатора — префикс пути), остальное — как в сценарии 4
(§12.7): `shared_server_key`, `signature_algo`, обработчик TLS для самоподписанного сертификата.
Публикацию портала защищает подпись, и порт публикации открыт в интернет вместе с подпиской; второй,
нетронутый слушатель образа (`9010`) в этом запуске никому не отдаётся. Вместо прямого TLS можно
поставить перед контейнером nginx с TLS по образцу §12.8: `/<id>/pub/` и `/<id>/rest/` — на `9010`,
остальное — на `8080`; переменные слушателей тогда не нужны, образ разводит маршруты сам.

Новая пара в `/etc/bsetup-pushd/tls/` — и `docker kill -s HUP bsetup-pushd`: слушатель отдаёт её новым
рукопожатиям, контейнер не перезапускается (FR-63). `SIGHUP` перечитывает файлы, но **не переменные
окружения**: окружение контейнера неизменно до пересоздания, поэтому ключ (и секрет публикации у
`basic`-портала), которые меняют без пересоздания, лежат файлами (`…_KEY_FILE`, `…_PUBLISH_SECRET_FILE`).
Порты ниже 1024 контейнеру не нужны: `443` публикует Docker.

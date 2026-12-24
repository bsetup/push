# Запуск в Docker и Docker Compose

Для установки используйте версионный образ `ghcr.io/bsetup/push:<версия>`:
[как загрузить образ](release.md#загрузить-образ-oci). В командах `docker run` ниже подставьте
это имя вместо `bsetup-pushd:local`. Локальное имя и команда `make package/docker` из корня
репозитория нужны только при работе с исходниками. Конфигурация и публикация портов ниже —
для одного процесса.

[Dockerfile](../../../../build/package/Dockerfile) использует distroless/static на Debian 13 с
корнями
TLS; в контейнере нет shell. Процесс работает от uid 65532. Пустой `conf.d` и файл
[портала `default`](../../../../build/package/config/docker-default.toml) лежат под
`/etc/bsetup-pushd`.
Ключ в образ не включён.

Четыре вещи в образе отличаются от установки пакетом:

- **`BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090`.** Умолчание конфигурации — `127.0.0.1:9090`, и
  проба
  `/healthz` из оркестратора до него не дошла бы вовсе. Переменная сильнее файла
  ([`configuration/params.md`](../configuration/params.md#переменные-окружения)), поэтому
  переопределение действует и на смонтированный конфиг; разрешившийся адрес всегда печатает
  `bsetup-pushd config`.
- **Свой основной файл** —
  [`build/package/config/docker.toml`](../../../../build/package/config/docker.toml):
  режим `standalone`, но подписка слушает `0.0.0.0:8080`, а публикация и `rest` — `0.0.0.0:9010`:
  внутри контейнера `127.0.0.1` — его собственный loopback, и ни браузер, ни PHP-бэкенд снаружи до
  него не достали бы. Закрывает маршрут публикация порта: `9010` — только на `127.0.0.1` хоста или
  во внутреннюю сеть (см. «Запуск и тома», NFR-21). Адреса заданы файлом, а не переменной
  `BSPUSH_LISTENER_<n>_ADDRESS`, которая адресует слушатель по индексу и переписала бы чужой у
  смонтированного конфига (у `cluster.toml` `pub` молча переехал бы с `9000`). Слушателей во
  фрагменте `conf.d` для контейнера задают на `0.0.0.0` или адресе контейнера.
- **Ключа портала в образе нет**: `tenants.d/default.toml` образа — скелет, ключ задаёт переменная
  ([запуск и тома](#запуск-и-тома)) или Docker secret ([Docker
  secrets](#ключ-подписи-из-docker-secrets)). При `BSPUSH_TENANTS_SOURCE=sql` файлы порталов не
  читаются вовсе, и образ стартует без ключа `default`, но
  на каждом
  старте
  предупреждает, что `tenants.d/default.toml` не действует. Переменной предупреждение не убрать:
  `[tenants] include` — массив, а не скаляр. Убирает его пустой каталог на месте каталога образа —
  `--tmpfs /etc/bsetup-pushd/tenants.d` (в compose — `tmpfs:`), — или смонтированный каталог
  фрагментов, `-v /srv/push/conf.d:/etc/bsetup-pushd/conf.d:ro`, с фрагментом
  `[tenants] include = []`.
- **Каталог `/var/lib/bsetup-pushd` приезжает в образе** и принадлежит `65532:65532`. Именованный
  том
  Docker наследует владельца и права из образа: без этого каталога том создавался бы пустым и
  принадлежал `root`, и драйвер `sqlite` не создал бы в нём файла базы. `VOLUME` не объявлен
  сознательно: анонимный том на каждый `docker run` без `-v` остаётся висеть после `docker rm`, а
  каталог нужен только `store.driver = "sqlite"`.

## Запуск и тома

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
([сетевой периметр](nginx.md), NFR-21). Внутри контейнера все три слушают `0.0.0.0`: иначе
не достал бы ни хост, ни соседний контейнер. PHP-бэкенд на другой машине —
повод опубликовать `9010` на внутреннем адресе хоста (`-p 10.0.0.5:9010:9010`), а не на всех.
`config` и `serve` при этом предупреждают, что `pub` слушает все адреса, и что `pub` вне loopback
работает без ограничителя частоты публикации (NFR-35): внутри контейнера это ожидаемо, закрывает
маршрут публикация порта; второе снимает `BSPUSH_LIMITS_RATE_LIMIT_ENABLED=true` с
`BSPUSH_LIMITS_RATE_LIMIT_PUB_RPS`.

Настраивается контейнер прежде всего окружением. Ключ подписи — переменной
`BSPUSH_TENANT_DEFAULT_KEY` из окружения того, кто запускает (`-e` без значения берёт её оттуда): у
портала `default` в `tenants.d/default.toml` образа ключ пуст, и без ключа процесс откажет при
старте. Значение, вписанное прямо в команду,
оседает в
истории шелла и в `docker inspect`. Ключ, которого не должно быть ни в окружении контейнера, ни в
`docker inspect`, задаёт файл — Docker secret и переменная `BSPUSH_TENANT_DEFAULT_KEY_FILE` ([Docker
secrets](#ключ-подписи-из-docker-secrets)).
Прочие настройки — [переменные `BSPUSH_*`](../configuration/params.md#переменные-окружения).

Файлы конфигурации монтируют редко — когда окружения мало: несколько порталов — свой каталог
порталов, `-v /srv/push/tenants.d:/etc/bsetup-pushd/tenants.d:ro`; общие настройки, которых
переменной не задать, — фрагменты, `-v /srv/push/conf.d:/etc/bsetup-pushd/conf.d:ro`. Каталог
порталов на месте каталога образа прячет его `default.toml`: портал `default` тогда — файл каталога,
если он нужен. [Раскладка файлов](debian.md#где-править-настройки) та же, что у пакета, но права
чтения задайте для uid контейнера. Слушатели во фрагменте для контейнера — на
`0.0.0.0` (или адресе контейнера): `127.0.0.1` внутри контейнера — его собственный loopback, и
публикация с хоста до такого слушателя не дойдёт; поэтому conffile пакета и пресеты
`standalone`/`single` (публикация на `127.0.0.1:9010`) в контейнер как есть не годятся.

Тома: каталог данных `/var/lib/bsetup-pushd` нужен только когда `store.driver = "sqlite"`
(сценарии standalone/single) — при `store.driver` ∈ `{redis, mysql, postgres}` он не используется,
том можно не подключать. Копии SQLite перед [миграцией схемы](upgrade.md) ложатся в тот же том;
заложите место под них. Каталог сертификатов TLS нужен только когда `[[listener]]`
сам терминирует HTTPS/WSS.

Память — парой, [как у юнита](systemd.md): `--memory` и `GOMEMLIMIT` около 90 % от него;
`GOMEMLIMIT` без
предела контейнера только гоняет сборщик мусора. Остановка — `SIGTERM` (`STOPSIGNAL` образа) и до
`shutdown_delay` + `shutdown_timeout` плюс три последних шага по 250 мс, поэтому `--stop-timeout 45`
(или `docker stop -t 45`, `stop_grace_period: 45s` в compose): по умолчанию Docker ждёт 10 секунд и
добивает процесс `SIGKILL` посреди рассылки `SERVER_RESTART`.

**Перечитывание.** `docker kill -s HUP bsetup-pushd` перечитывает файлы конфигурации и ключи
`key_file` и применяет
[настройки арендаторов](../configuration/README.md#перечитывание-конфигурации).
Переменные окружения сигнал не
меняет: окружение контейнера неизменно до его пересоздания, а подкоманда `reload` — команда
`ExecReload` юнита systemd — в контейнере не работает: ей нужны `RUNTIME_DIRECTORY` и `MAINPID`,
которые задаёт systemd. Ключ, который меняют без пересоздания контейнера, задают файлом ([Docker
secrets](#ключ-подписи-из-docker-secrets)).

`HEALTHCHECK` в образе нет: в `distroless` нет ни шелла, ни `curl`, а подкоманды «проверь себя» у
бинаря нет. Пробы `/healthz` и `/readyz` выполняет
оркестратор снаружи, HTTP-запросом на порт `9090`.

## Compose: standalone

Для обоих примеров Compose выберите способ запуска:

- **Из опубликованного образа.** Сохраните выбранный `compose.yaml` в любом рабочем каталоге.
  У сервиса `push` замените `image: bsetup-pushd:local` на `image: ghcr.io/bsetup/push:<версия>`
  (подставьте версию) и удалите весь блок `build:` этого сервиса.
- **Из исходников.** Сохраните выбранный `compose.yaml` в корне репозитория и оставьте у `push`
  оба поля, `image` и `build`: Compose соберёт образ из этого каталога.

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

## Compose: связка с Redis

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
вытеснения Redis по умолчанию — `noeviction`, хранилищу она годится ([политика
Redis](redis.md#политика-вытеснения)); `allkeys-*` — отказ при
старте. Присутствие — в базе `1`, отдельно от ключей истории; шина — поток в базе `0`, рядом с
историей ([configuration/dsn.md](../configuration/dsn.md#redis-store-bus-presence)).

Образ принимает те же [переменные `BSPUSH_*`](../configuration/params.md#переменные-окружения), что
и пакет.

В каталоге выбранного `compose.yaml` задайте `BSPUSH_TENANT_DEFAULT_KEY` из окружения
или защищённого `.env`. Для обоих способов запуска выполните `docker compose config --quiet`, затем
`docker compose up -d --wait`. Проверьте `/healthz` и `/readyz` на `http://127.0.0.1:9090`
и доставку через `9010` → `8080`. `docker compose down` останавливает службу и сохраняет тома;
`down -v` удалит и данные. `make test/compose` извлекает оба файла и проверяет доставку живьём
и докачкой.

## Ключ подписи из Docker secrets

Значение `BSPUSH_TENANT_DEFAULT_KEY` видно каждому, кто может выполнить `docker inspect`, и лежит в
`.env` рядом с файлом compose. Ключ, которого там быть не должно, отдают Docker secret: секрет
монтируется в контейнер файлом `/run/secrets/<имя>`, а переменная `BSPUSH_TENANT_DEFAULT_KEY_FILE`
называет арендатору `default` этот файл вместо ключа — в `docker inspect` виден только путь
([`tenant[].key_file`](../configuration/params.md#tenantkey_file)). В одном из файлов Compose
удалите строку
`BSPUSH_TENANT_DEFAULT_KEY: ${…}` и вместо неё задайте путь к секрету, как ниже. Сохраните
остальные поля сервиса, включая его `environment`, порты, тома и `build` (если он нужен).

```yaml
# Изменения в compose.yaml, не отдельный файл
services:
  push:
    secrets:
      - push-key
    environment:
      BSPUSH_TENANT_DEFAULT_KEY_FILE: /run/secrets/push-key
secrets:
  push-key:
    file: ./push-key.txt   # pull.signature_key портала одной строкой
```

- **Файл ключа** — ключ портала одной строкой. Один концевой перевод строки (`\n` или `\r\n`)
  срезается; вторая строка или `\r` — отказ при старте; остальные байты — ключ как есть: пробелы по
  краям не обрезаются. Путь в переменной — только абсолютный.
- **Права.** Compose без swarm монтирует файл секрета как есть, с владельцем и правами хоста, а
  процесс образа работает от uid 65532 и обязан файл прочитать:
  `sudo chown 65532 push-key.txt && sudo chmod 0400 push-key.txt`. Совет верен для Docker без
  `userns-remap` и не в режиме rootless: с переназначением пользователей uid 65532 контейнера —
  другой
  uid на хосте, и владельцем файла ставят его. Поля `uid`, `gid` и `mode` длинной записи секрета
  compose вне swarm не применяет — права задаёт только сам файл. Нечитаемый файл — отказ при старте
  `арендатор "default": key_file = "/run/secrets/push-key": файл не читается: permission denied`;
  отказ называет путь и причину, но не содержимое файла. В swarm секрет создают
  `docker secret create` и объявляют `external: true`; читать его процессу swarm даёт по умолчанию.
- **Одно из двух.** `BSPUSH_TENANT_DEFAULT_KEY` вместе с `BSPUSH_TENANT_DEFAULT_KEY_FILE` — отказ
  при старте, а не выбор одной из них: у портала `default` образа ключ пуст, и ключ задаёт ровно
  одна переменная.
- **Арендатор не `default`** — переменная `BSPUSH_TENANT_<ID>_KEY_FILE` по его `id` (по `id`); файл
  порталов в смонтированном `tenants.d` может назвать файл ключа и сам — `key_file` в `[[tenant]]`.
- **Смена ключа без пересоздания** — новый ключ в файл секрета и `docker kill -s HUP` ([запуск и
  тома](#запуск-и-тома)):
  `key_file` читается заново при каждом перечитывании. Compose вне swarm монтирует файл секрета
  привязкой к самому файлу, поэтому его правят на месте: файл, заменённый переименованием (так
  сохраняют многие редакторы), в контейнер не доходит — там остаётся прежний.

## Подключение портала

Образ слушает `8080` (`sub`) и `9010` (`pub`, `rest`); ключ — переменная `BSPUSH_TENANT_DEFAULT_KEY`
или
файл ([Docker secret](#ключ-подписи-из-docker-secrets)). Режим обычный, портал один:
защита публикации — сеть, порт доступен на `127.0.0.1` хоста. Браузеру сервер отдают двумя
способами.

**Через nginx портала.** nginx проксирует `/bitrix/sub/` и `/bitrix/subws/` на `push:8080`,
`/bitrix/rest/` — на `push:9010`; `path_to_publish = 'http://push:9010/bitrix/pub/'`, если PHP и
контейнер в одной сети compose, или `http://127.0.0.1:9010/bitrix/pub/` на хосте. Блоки
[nginx](nginx.md) те же,
меняются только upstream'ы.

**Прямой TLS без nginx.** Браузеру нужны `sub`, `subws` и `rest` по одному адресу с TLS, поэтому
слушатель `0` переезжает на порт `8443` образа вместе с `rest`
(`BSPUSH_LISTENER_0_ROUTES=sub,rest`), а
слушатель `1` остаётся одной публикацией (`BSPUSH_LISTENER_1_ROUTES=pub`): иначе `/bitrix/rest/` —
звонки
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
`https://push.example.ru/bitrix/rest/`, `path_to_publish` — `http://127.0.0.1:9010/bitrix/pub/` (PHP
на
том же хосте или в сети compose — `http://push:9010/…`). Без `basic`: один портал, публикацию
защищает
сеть; второй портал на этом контейнере потребует `publish_auth` у каждого ([несколько
порталов](multitenancy.md)) и префикс `/<id>/`
([прямой TLS](direct-tls.md)). `config` предупредит о пределах адреса и частоты на слушателе с TLS
([прямой TLS](direct-tls.md)): их задают
переменными `BSPUSH_LIMITS_MAX_CONNECTIONS_PER_ADDR`, `BSPUSH_LIMITS_RATE_LIMIT_ENABLED`,
`BSPUSH_LIMITS_RATE_LIMIT_SUB_RPS` и `BSPUSH_LIMITS_RATE_LIMIT_PUB_RPS`.

**Облачный режим в контейнере.** Портал строит все адреса из одного `shared_server_address` со
схемами
`https://` и `wss://` — один хост и порт и нужен TLS ([облачный режим](cloud-mode.md)). Образ
разводит `sub` на `8080` и `pub`,
`rest` на `9010`, а облачному порталу нужен один адрес: слушатель `0` берёт все три маршрута и TLS,
порт
`9010` не публикуют (`-p 127.0.0.1:9010:9010` не нужен). `server.cloud_mode` — переменная процесса,
а
`client_id` — арендатора `default` (хеш лицензии портала, не DEMO; ключ — не короче 32 байт):

```bash
docker run -d --name bsetup-pushd \
  -e BSPUSH_SERVER_CLOUD_MODE=true \
  -e BSPUSH_TENANT_DEFAULT_KEY_FILE=/run/secrets/default-key \
  -e BSPUSH_TENANT_DEFAULT_CLIENT_ID='<хеш лицензии портала>' \
  -e BSPUSH_LISTENER_0_ADDRESS=0.0.0.0:8443 \
  -e BSPUSH_LISTENER_0_ROUTES=sub,pub,rest \
  -e BSPUSH_LISTENER_0_TLS_CERT_FILE=/etc/bsetup-pushd/tls/fullchain.pem \
  -e BSPUSH_LISTENER_0_TLS_KEY_FILE=/etc/bsetup-pushd/tls/privkey.pem \
  -v /srv/push/secrets:/run/secrets:ro \
  -v /etc/bsetup-pushd/tls:/etc/bsetup-pushd/tls:ro \
  -p 443:8443 \
  --stop-timeout 45 bsetup-pushd:local
```

Адрес портала — `push.example.ru/default` (`id` арендатора — префикс пути). Остальные опции —
по [облачному сценарию](cloud-mode.md). Отдельно настройте
[проверку сертификата в PHP](direct-tls.md#проверка-сертификата-в-php).
Публикацию портала защищает подпись, и порт публикации открыт в интернет вместе с подпиской; второй,
нетронутый слушатель образа (`9010`) в этом запуске никому не отдаётся. Вместо прямого TLS можно
поставить перед контейнером nginx с TLS по [образцу кластера](cluster.md): `/<id>/pub/` и
`/<id>/rest/` — на `9010`,
остальное — на `8080`; переменные слушателей тогда не нужны, образ разводит маршруты сам.

Новая пара в `/etc/bsetup-pushd/tls/` — и `docker kill -s HUP bsetup-pushd`: слушатель отдаёт её
новым
рукопожатиям, контейнер не перезапускается (FR-63). `SIGHUP` перечитывает файлы, но **не переменные
окружения**: окружение контейнера неизменно до пересоздания, поэтому ключ (и секрет публикации у
`basic`-портала), которые меняют без пересоздания, лежат файлами (`…_KEY_FILE`,
`…_PUBLISH_SECRET_FILE`).
Порты ниже 1024 контейнеру не нужны: `443` публикует Docker.

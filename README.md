# bsetup-push

Совместимая замена push-сервера Bitrix на Go. Один статический бинарник `bsetup-pushd` вместо
Node.js-приложения из нескольких процессов под самописным супервизором.

Push-сервер — это шина доставки коротких сообщений в браузер: клиент держит открытое соединение
(WebSocket или long-polling) и слушает свой канал, PHP-модуль `pull` публикует сообщения
HTTP-запросом во внутренней сети, доступ разграничивают HMAC-подписи на общем ключе.

**Клиенты подмены не замечают.** Маршруты, формат подписей, protobuf-схема, легаси-текстовый формат,
коды ошибок, таймауты и лимиты воспроизведены точно — правки в браузерном клиенте, PHP-модуле или
конфигурации портала не требуются.

> **Статус: 1.0.0.** Первый выпуск: реализация полна, внешний контракт оригинала воспроизведён и
> сверен тестами, поставка — статический бинарь, пакеты DEB для Debian 12 и 13, образ Docker. Что
> изменилось относительно оригинала и какие ограничения известны — в [CHANGELOG.md](CHANGELOG.md).

## Три режима работы

| Режим | Что нужно рядом | Для чего |
|---|---|---|
| `standalone` | ничего | Низконагруженная установка: один бинарник, SQLite внутри, ни Redis, ни сервера очередей |
| `single` | Redis, при желании внешняя СУБД | Один инстанс поверх уже имеющейся инфраструктуры, в том числе кластерной или облачной |
| `cluster` | Redis и СУБД (MySQL или PostgreSQL) | Несколько инстансов за балансировщиком |

Режим — это пресет трёх независимых драйверов: хранилища истории, шины между инстансами и хранилища
меток присутствия. Любой из них можно задать точечно.

## Быстрый старт

Собрать бинарь и поднять сервер на пресете `standalone` — SQLite внутри, без внешних сервисов
(нужны Go 1.26 и `make`):

```bash
make build
export BSPUSH_SECURITY_KEY=$(openssl rand -hex 32)   # на портале — тот же pull.signature_key
export BSPUSH_STORE_DSN=./data/quickstart.db         # пресет хранит базу в /var/lib/bsetup-pushd
./bin/bsetup-pushd config -config configs/standalone.toml   # проверить конфигурацию
./bin/bsetup-pushd serve  -config configs/standalone.toml
```

Единственное, что обязательно настроить, — ключ подписи: он должен совпадать с `pull.signature_key`
в `.settings.php` портала. Без ключа сервер не стартует, а не работает с неверными подписями. Пресет
слушает подписку на `0.0.0.0:8080`, публикацию — на `127.0.0.1:9010`, `/healthz` и метрики — на
`127.0.0.1:9090`.

Во втором терминале, с теми же `BSPUSH_SECURITY_KEY` и `BSPUSH_STORE_DSN`, — опубликовать сообщение в
приватный канал, как это делает PHP-модуль, и забрать его подписчиком, как браузер (канал подписчик
предъявляет с подписью HMAC):

```bash
curl -s http://127.0.0.1:9090/healthz
CHANNEL=0123456789abcdef0123456789abcdef
SIGNATURE=$(printf '%s' "$CHANNEL" | openssl dgst -sha1 -hmac "$BSPUSH_SECURITY_KEY" | awk '{print $NF}')
curl -s -X POST -H 'message-expiry: 3600' --data '{"module_id":"demo","command":"hello","params":{}}' \
  "http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$CHANNEL"
curl -s "http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$CHANNEL.$SIGNATURE&mid=00000000010000000000000000"
```

Подписчик получает сообщение в легаси-формате `#!NGINXNMS!#{…"text":{"module_id":"demo",…}}#!NGINXNME!#`.
Что лежит в хранилище и кто сейчас онлайн, видно и без похода в сервер — подкомандой `inspect`; она
только читает и работает одинаково на любом наборе драйверов
([docs/deployment.md](docs/deployment.md), §8.3):

```bash
./bin/bsetup-pushd inspect -config configs/standalone.toml -tenants
./bin/bsetup-pushd inspect -config configs/standalone.toml -tenant default -channel "$CHANNEL" -history
```

Быстрый старт исполняет `make test/quickstart` (job `audit` в CI): команды берутся из этого раздела
как есть. Развёртывание рядом с существующим bitrix-env, блоки nginx и systemd-юнит — в
[docs/deployment.md](docs/deployment.md).

## Артефакты поставки

```bash
make build/linux      # статические бинари linux/amd64 и linux/arm64 в dist/
make package/deb      # пакеты для Debian 12 и 13, обе архитектуры, в dist/
make package/docker   # образ bsetup-pushd:local
```

Пакет ставится без доступа в сеть (`dpkg -i`), заводит системного пользователя и каталоги, но
сервис не включает: сперва задайте ключ подписи в `/etc/bsetup-pushd/config.toml` либо
`BSPUSH_SECURITY_KEY` в `/etc/default/bsetup-pushd`, затем `systemctl enable --now bsetup-pushd`.
Исходники артефактов — в [build/package/](build/package), подробности — в
[docs/deployment.md](docs/deployment.md), разделы 2–4.

## Чем отличается от оригинала

Коротко — установка не требует Node.js и доступа в сеть; один процесс вместо пяти и без внешнего
супервизора; работает вообще без Redis; останавливается мягко, а не обрывая все соединения; чинит
несколько давних дефектов оригинала (докачка истории у активных каналов, показания «кто онлайн» при
подписке на несколько каналов, поломка докачки после очистки хранилища); отдаёт метрики Prometheus;
обслуживает несколько порталов одним процессом.

Полный разбор — что улучшено, что намеренно оставлено как было, что не поддерживается и на что
обратить внимание при переходе — в [docs/differences.md](docs/differences.md).

## Документация

| Тема | Файл |
|---|---|
| Устройство: порты, режимы, потоки данных, конкурентность | [docs/architecture.md](docs/architecture.md) |
| Требования — проверяемые утверждения | [docs/requirements.md](docs/requirements.md) |
| Внешний контракт до последнего байта | [docs/compatibility.md](docs/compatibility.md) |
| Отличия от оригинального push-сервера | [docs/differences.md](docs/differences.md) |
| Справочник конфигурации | [docs/configuration.md](docs/configuration.md) |
| Развёртывание и интеграция с nginx и PHP, замена оригинала, обновление, неисправности | [docs/deployment.md](docs/deployment.md) |
| Изменения по версиям и известные ограничения | [CHANGELOG.md](CHANGELOG.md) |
| Разработка: команды, структура, тесты | [docs/development.md](docs/development.md) |
| Зависимости и обоснование выбора | [docs/dependencies.md](docs/dependencies.md) |
| Порядок работ | [docs/plans/00-roadmap.md](docs/plans/00-roadmap.md) |
| Принятые решения | [docs/adr/](docs/adr/README.md) |

## Стек

Go 1.26, сборка `CGO_ENABLED=0` — статический бинарник без внешних библиотек.
`net/http` и `log/slog` из стандартной библиотеки, `coder/websocket`, `google.golang.org/protobuf`,
`modernc.org/sqlite` (чистый Go, без CGO), `redis/go-redis/v9`, `go-sql-driver/mysql`, `jackc/pgx/v5`,
`BurntSushi/toml`, `prometheus/client_golang`.

## Лицензия

[MIT](LICENSE).

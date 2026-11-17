# bsetup-push

Совместимая замена push-сервера Bitrix на Go. Один статический бинарник `bsetup-pushd` вместо
Node.js-приложения из нескольких процессов под самописным супервизором.

Push-сервер — это шина доставки коротких сообщений в браузер: клиент держит открытое соединение
(WebSocket или long-polling) и слушает свой канал, PHP-модуль `pull` публикует сообщения
HTTP-запросом во внутренней сети, доступ разграничивают HMAC-подписи на общем ключе.

**Клиенты подмены не замечают.** Маршруты, формат подписей, protobuf-схема, легаси-текстовый формат,
коды ошибок, таймауты и лимиты воспроизведены точно — правки в браузерном клиенте, PHP-модуле или
конфигурации портала не требуются.

> **Статус: в разработке, выпуска ещё не было.** Что отличается от оригинала — в
> [docs/differences.md](docs/differences.md), какие ограничения известны — в
> [docs/deployment.md](docs/deployment.md#11-известные-ограничения), раздел «Известные ограничения».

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
(нужны Go 1.27 и `make`):

```bash
make build
export BSPUSH_TENANT_DEFAULT_KEY=$(openssl rand -hex 32)   # на портале — тот же pull.signature_key
export BSPUSH_STORE_DSN=./data/quickstart.db               # пресет хранит базу в /var/lib/bsetup-pushd
./bin/bsetup-pushd config -config configs/standalone.toml   # проверить конфигурацию
./bin/bsetup-pushd serve  -config configs/standalone.toml
```

Единственное, что обязательно настроить, — ключ подписи портала: он должен совпадать с
`pull.signature_key` в `.settings.php`. Портал в пресете — арендатор `default`, и ключ ему задаёт
переменная `BSPUSH_TENANT_DEFAULT_KEY`. Без ключа сервер не стартует, а не работает с неверными
подписями. Пресет слушает подписку на `0.0.0.0:8080`, публикацию — на `127.0.0.1:9010`, `/healthz` и
метрики — на `127.0.0.1:9090`.

Во втором терминале, с теми же `BSPUSH_TENANT_DEFAULT_KEY` и `BSPUSH_STORE_DSN`, — опубликовать
сообщение в приватный канал, как это делает PHP-модуль, и забрать его подписчиком, как браузер
(канал подписчик предъявляет с подписью HMAC):

```bash
curl -s http://127.0.0.1:9090/healthz
CHANNEL=0123456789abcdef0123456789abcdef
SIGNATURE=$(printf '%s' "$CHANNEL" | openssl dgst -sha1 -hmac "$BSPUSH_TENANT_DEFAULT_KEY" | awk '{print $NF}')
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

## Где взять выпуск

Выпуски публикуются на странице [GitHub Releases](https://github.com/bsetup/push/releases) под
тегом `v<версия>`: статические бинари `bsetup-pushd-<версия>-linux-amd64` и `…-linux-arm64`, пакеты
`bsetup-pushd_<версия>_bookworm_<арх>.deb` (Debian 12) и `…_trixie_<арх>.deb` (Debian 13), архив
образа OCI, SBOM, `THIRD_PARTY_LICENSES` и `SHA256SUMS`. Скачанное сверяется с `SHA256SUMS`:

```bash
version=1.0.0 arch=amd64                   # arm64 — для ARM
base=https://github.com/bsetup/push/releases/download/v$version
curl -fLO "$base/SHA256SUMS"
curl -fLO "$base/bsetup-pushd_${version}_trixie_${arch}.deb"
sha256sum -c --ignore-missing SHA256SUMS
dpkg -i "bsetup-pushd_${version}_trixie_${arch}.deb"
```

Образ — `docker pull ghcr.io/bsetup/push:1.0.0` (`linux/amd64` и `linux/arm64`; у выпуска — ещё и
тег `latest`). Состав набора и установка бинаря руками, без пакета, — в
[docs/deployment.md](docs/deployment.md#где-взять-выпуск).

Пакет ставится без доступа в сеть (`dpkg -i`), заводит системного пользователя и каталоги, создаёт
портал `default` со случайным ключом в `/etc/bsetup-pushd/tenants.d/default.toml`, включает и
запускает сервис: подписка — `127.0.0.1:8010`, публикация — `127.0.0.1:9010`, перед ними — nginx
([docs/deployment.md](docs/deployment.md), раздел 5). Ключ из файла вписывается в настройки модуля
pull портала (`pull.signature_key`) — либо в файл вписывается ключ портала и делается
`systemctl reload bsetup-pushd`. Основной файл `/etc/bsetup-pushd/config.toml` не правится: общие
настройки — фрагменты `conf.d/*.toml`, порталы — файлы `tenants.d/*.toml`. Порты `8010` и `9010`
заняты — оригинальный push-сервер останавливают до установки ([docs/deployment.md](docs/deployment.md),
раздел 7).

Это путь одного портала на одной машине. Изолированные порталы на общей машине (публикация
паролем Basic), push на отдельной машине с прямым TLS и префиксом пути `/<id>/`, облачный режим
модуля pull без регистрации, кластер за балансировщиком и Docker — образцы конфигураций, nginx и
настроек портала в [docs/deployment.md](docs/deployment.md#12-сценарии-эксплуатации), раздел 12.

## Артефакты поставки

Те же артефакты собираются из репозитория:

```bash
make build/linux      # статические бинари linux/amd64 и linux/arm64 в dist/
make package/deb      # пакеты для Debian 12 и 13, обе архитектуры, в dist/
make package/docker   # образ bsetup-pushd:local
make release          # полный набор выпуска из тега vX.Y.Z[-пре] в dist/release/<версия>/
```

Исходники артефактов — в [build/package/](build/package), подробности — в
[docs/deployment.md](docs/deployment.md), разделы 2–4, и [docs/development.md](docs/development.md),
§10.

## Чем отличается от оригинала

Коротко — установка не требует Node.js и доступа в сеть; один процесс вместо восьми и без внешнего
супервизора; работает вообще без Redis; останавливается мягко, а не обрывая все соединения; чинит
несколько давних дефектов оригинала (докачка истории у активных каналов, показания «кто онлайн» при
подписке на несколько каналов, поломка докачки после очистки хранилища); отдаёт метрики Prometheus;
обслуживает несколько порталов одним процессом и защищает публикацию каждого паролем или подписью,
а не только сетью; терминирует TLS сам и перечитывает сертификат без перезапуска.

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
| Известные ограничения | [docs/deployment.md, раздел 11](docs/deployment.md#11-известные-ограничения) |
| Разработка: команды, структура, тесты | [docs/development.md](docs/development.md) |
| Зависимости и обоснование выбора | [docs/dependencies.md](docs/dependencies.md) |
| Принятые решения | [docs/adr/](docs/adr/README.md) |

## Стек

Go 1.27, сборка `CGO_ENABLED=0` — статический бинарник без внешних библиотек.
`net/http` и `log/slog` из стандартной библиотеки, `coder/websocket`, `google.golang.org/protobuf`,
`modernc.org/sqlite` (чистый Go, без CGO), `redis/go-redis/v9`, `go-sql-driver/mysql`, `jackc/pgx/v5`,
`BurntSushi/toml`, `prometheus/client_golang`.

## Лицензия

[MIT](LICENSE).

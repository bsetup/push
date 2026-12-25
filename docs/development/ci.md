# CI и локальный повтор

Что проверяет GitHub Actions и как воспроизвести его задания. [К разработке](README.md).

## 11. CI и его повтор на этой машине

В [ci.yml](../../.github/workflows/ci.yml) задания на `ubuntu-24.04` с Go 1.27.5 (тот же патч, что в
`go.mod` и Makefile): **audit** — `make audit`, `make build/harness`,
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
[реестре образов](../dependencies/tools.md#51-инструменты-выпуска). Их сверяет
`build/package.TestServiceImagesArePinnedByDigest`.
`.github/workflows/nightly.yml` — по расписанию то, что зависит от баз, пополняемых без нашего
участия: `make vuln`; job `image` — `make package/docker` и `make scan/base`, trivy по пакетам базы
образа **без порога по степени** (исправленное любой степени — красный прогон: у DSA-6572-1,
отозванных корней `ca-certificates`, степень UNKNOWN, и гейт `scan/image` с порогом HIGH/CRITICAL её
не видел); и job `fuzz` — `make fuzz FUZZTIME=60s`. В гейт каждого коммита (`image` в `ci.yml`) скан
базы без порога не входит сознательно: база обновляется сама по себе, и вчерашний DSA красил бы
любую правку, к образу не относящуюся, — ночной прогон говорит о нём в течение суток, а выпуск без
него не выходит.

[Workflow выпуска](../../.github/workflows/release.yml) запускается по тегу `v*` или вручную для
репетиции на `main`. Для всех тегов действует общая группа `release-publication` без отмены
текущего запуска; репетиции используют отдельную группу `release-rehearsal`. После checkout
`scripts/publish-release.sh state` запрашивает все страницы выпусков. Для нового тега и черновика
выполняются `make audit`, `make release`, `make lint/release` (lintian по `.deb` выпуска) и оба
скана архива (`make scan/oci` и `make scan/oci/base`). Сбой API или несоответствие флага
`prerelease` у опубликованного тега останавливает job. `GH_TOKEN` экспортируется в окружение
только двух shell-шагов: определения состояния и выкладки. Права токена заданы для всего job;
`checkout` и `setup-go` также могут получать токен job через входы действий.

Ручная репетиция принимает только тег пререлиза, создаёт аннотированный тег локально на HEAD и
проверяет его существующим `scripts/release.sh`. Затем она выполняет ту же сборку и сканы, что
публикация, проверяет CLI с зафиксированным порядком и десять строк `SHA256SUMS`. У job только
`contents: read`: он не публикует тег, выпуск, образ или артефакты. Сборка обоих режимов использует
общий action; `make audit` откажет, если `RELEASE_TAG` или `GH_TOKEN` присутствуют в его окружении.
Репетиция проверяет сборку на раннере GitHub, но не проверяет права записи и API публикации.
Локальный `scripts/ci-local.sh audit` не выполняет workflow выпуска и не заменяет репетицию.

`scripts/publish-release.sh publish` повторно проверяет состояние. Новый выпуск создаёт черновик,
прибавляя ручные заметки к сгенерированным, если есть файл заметок тега. Повтор черновика заменяет
вложения (`--clobber`), не меняя заметок. Список имён, состояние загрузки и SHA-256 всех вложений
сверяются с локальными файлами. Тег образа в GHCR создаётся только при подтверждённом отсутствии;
существующий индекс должен байт в байт совпасть с архивом. До публикации Skopeo скачивает обе
платформы без учётных данных и снова сверяет индекс. При отказе релиз остаётся черновиком;
порядок действий — в [руководстве выкладки](release.md#публичная-выкладка).

Оба `latest` продвигаются только для наибольшей опубликованной стабильной версии по SemVer.
Сначала GitHub Release, затем OCI `latest`, причём источником служит digest проверенного индекса.
Повтор опубликованного тега не заменяет вложения или версионный образ. Для наибольшей стабильной
версии пропускаются сборка и сканы: скачивается и проверяется опубликованный OCI-архив, а если
индекс версии совпал и GitHub `latest` всё ещё указывает на этот тег, исправляется только GHCR
`latest`. Для остальных опубликованных версий job ничего не меняет. Поведение проверяет
`build/package.TestPublishRelease` настоящим Bash с подменными `gh` и `skopeo`, без сети и Docker.

`actions/checkout` во всех трёх workflow — с `persist-credentials: false`: токен не лежит в
`.git/config` на время сборки, git с правами после checkout не нужен ни одному job'у
(`build/package.TestCheckoutKeepsNoCredentials`); `setup-go` выпуска — без кеша. Действия закреплены
по SHA коммита с версией в комментарии. Копирование OCI-архива можно проверить локально без реестра:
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
У каждой job с сервисами свой префикс: `${BSPUSH_CI_PREFIX:-bspush-ci}` со случайным суффиксом,
затем `-<сервис>`. Docker публикует порты на `127.0.0.1` с динамическими номерами; скрипт
подставляет в `TEST_*_DSN` адрес, выданный для порта из workflow (у двух Redis порт контейнера
один и тот же). Шаги `uses:` (checkout, setup-go) пропускаются: дерево уже здесь, а тулчейн
закрепляет Makefile. Разбор YAML рассчитан ровно на формат наших файлов (отступы 2, 4, 6, 8); job
с иным отступом не найдётся, и скрипт откажет явно; строка с `run:` не в форме «отступ 8, `run:
команда`» (многострочный `run: |`, `- run:` без `name`), переменная окружения не в форме «ключ:
значение», порт сервиса не в форме «хост:контейнер» и job без единого шага `run:` — тоже отказ, а не
молча пропущенный шаг (`build/package.TestCILocalRefusesWhatItCannotParse`).

Значения `BSPUSH_*_PREFIX` и имена-основы проектов Redis HA и SQL HA должны начинаться с
`[a-z0-9]` и содержать только `[a-z0-9_-]`. Из основы берётся до 43 знаков, затем добавляются
дефис и 12 случайных знаков. Дочерние цели используют ту же основу, если она им передана, но
выбирают свои суффиксы. Контейнеры с томами удаляются по ID, записанным до `start`; чужие
контейнеры по имени не удаляются. `INT` и `TERM` дают 130 и 143. Compose снимается только если
начался `up`, в том числе если он поднял лишь часть проекта. Ошибка уборки называет ресурс,
не отменяет уборку остальных и делает успешный прогон красным, сохраняя исходный ненулевой
код при отказе. После `SIGKILL` или остановки Docker автоматическая уборка не гарантируется.

Job **nginx** сервисов не объявляет: `test/nginx/run.sh` сам поднимает один контейнер
`<префикс>-edge`, где основа — `${BSPUSH_NGINX_PREFIX:-bspush-nginx}`. В контейнере
`nginx:1.30-alpine` (`--network none`) работают nginx и `bsetup-pushd` в раскладке пакета —
conffile и портал `default` в `tenants.d`. Сценариев два. **docs** — конфиг
[nginx](../../site/content/docs/deployment/nginx.md) перед конфигурацией пакета как есть: блоки
```` ```nginx ```` извлекаются из документа по первой строке-комментарию, а не держатся копией, —
правка документа меняет и проверяемый конфиг, а
исчезнувший блок — явный отказ; `nginx -t` их принимает, pull.js и PHP через домен портала,
мобильные 8893/8894 и внутренний 8895 доходят до сервера, обходы `..` nginx нормализует сам (путь
в `proxy_pass`), `X-Forwarded-For` несёт адрес клиента (запрос с `127.0.0.2`), тело сверх
`max_payload` отвергает сервер, а не nginx.
**bitrix-env** — конфиг роли `push-server` bitrix-env (`test/nginx/bitrix-env*.conf`, сервер портала
на 80 — с серверными `proxy_set_header` `s1.conf`) перед сервером, перезапущенным с фрагментом
`configs/conf.d/bitrix-env.toml` в `conf.d`: regex-`location` без пути в `proxy_pass` передают
сырой путь, и обходы (`/bitrix/pub/../rest/`, `%2e%2e`, `//`) обязан отвергнуть сам сервер — `400` с
его CORS-заголовком и пустым телом ([ADR-0033](../adr/0033-canonical-request-target.md));
`X-Forwarded-For` клиента с подложным адресом: `/bitrix/rest/` на 80 наследует заголовок `s1.conf` —
сервер видит настоящий адрес, а `/bitrix/subws/` и 8893 передают заголовок клиента как есть
([замена в bitrix-env](../../site/content/docs/deployment/migration.md)). `BSPUSH_NGINX_BINARY`
подставляет готовый
бинарь
вместо сборки. Без Docker правила nginx сверяет
`build/package.TestDeploymentNginxBlocksKeepTheTrustBoundary` в `make audit`.

Job **compose** сервисов не объявляет: `test/compose/run.sh` извлекает файлы
из [главы Docker](../../site/content/docs/deployment/docker.md) по их первой строке. Основа
имени проекта — `${BSPUSH_COMPOSE_PROJECT:-bspush-compose}`; у прогона свой случайный суффикс,
сценарии добавляют `-standalone` и `-redis`. Стенд один раз собирает образ под свободным тегом
`bsetup-pushd:<проект>` и использует свой каталог и файл окружения, не `.env` рабочей копии.
Compose проверяет исходную карту портов из документа, выбор образа и отказ при пустом образе
или ключе. Перед `up --wait` стенд заменяет только публикации портов: Docker назначает номера
на `127.0.0.1`, а скрипт читает их через `docker compose port`. Свободные порты из примеров
не нужны. Скрипт проверяет `/healthz`, `/readyz`, публикацию и доставку докачкой и живьём.
Ожидающий long-poll проверяется по метрике `bsetup_push_connections`, а не по часам.
Проекты снимаются `down -v`.
Затем `make test/compose` запускает [стенд HA](../../site/content/docs/deployment/compose-ha.md)
с уже собранным образом, отдельным именем проекта и такими же динамическими loopback-портами.
Проверяются межузловая доставка и переключения push и Redis Sentinel. При отмене родитель
останавливает HA и ждёт уборки его проекта, прежде чем удалить общий образ. Отдельный
`make test/compose-ha` собирает и удаляет собственный образ. Обоим стендам нужны `python3`,
`timeout` или `gtimeout` и Docker Compose ≥ 2.23.1; стенду HA — Docker Engine ≥ 28.0.0
со стандартной изоляцией bridge.

Job **redis-ha** сервисов не объявляет: `test/redis-ha/run.sh` собирает тесты пакета
`internal/backend/redis` с тегом `backends` под Linux архитектуры Docker (`go test -c`, без `-race`
— следствие схемы: бинарь тестов идёт в образе `redis`, а детектору гонок нужен cgo; подключение
проверки политики к одному узлу идёт под `-race` в `make test/backends`), поднимает проект
Compose с основой `${BSPUSH_REDIS_HA_PROJECT:-bspush-redis-ha}` из `test/redis-ha/compose.yaml` —
мастер, реплика, три Sentinel и шесть узлов кластера на образе `redis:7` с тем же digest, что у
job **backends**. Пароль Redis и пароль Sentinel разные. Скрипт собирает кластер
(`redis-cli --cluster create`, три мастера с репликами, `cluster-node-timeout` 3 с: мастер
голосует за реплики одного мастера не чаще раза в два срока узла, а тесты переключают один
мастер подряд) и запускает тесты в контейнере
его сети с `TEST_REDIS_SENTINEL_DSN` и `TEST_REDIS_CLUSTER_DSN`: сначала контрактные наборы, затем
тесты переключения `BSPUSH_REDIS_HA_FAILOVERS` раз подряд. Мастера Sentinel и узлы кластера
называют IP сети стенда, с хоста (на macOS — снаружи виртуальной машины Docker Desktop)
недоступные, поэтому тесты идут внутри сети `<проект>_default`, в контейнере `<проект>-test`.

Job **sql-ha** сервисов не объявляет: `test/sql-ha/run.sh` собирает штатной целью `make build`
бинарь serve живого процесса и компилирует `test/sql-ha` с тегом `backends` и `-race` в
исполняемый файл для хоста (PostgreSQL не объявляет внутренние адреса; для `-race` нужны cgo и
компилятор C). Проект Compose с основой `${BSPUSH_SQL_HA_PROJECT:-bspush-sql-ha}` поднимает
primary и standby из `test/sql-ha/compose.yaml` на образе `postgres:16` с тем же digest, что у
job **backends**. Оба порта Docker назначает динамически на `127.0.0.1`. После
`state=streaming` скрипт включает синхронную репликацию и передаёт тесту
`TEST_POSTGRES_HA_PRIMARY_DSN`, `TEST_POSTGRES_HA_STANDBY_DSN` (адреса опубликованных портов,
`connect_timeout=1`) и фактическое имя проекта в `TEST_POSTGRES_HA_PROJECT`. Тест и его serve
идут отдельной группой процессов. При отмене уборка гасит эту группу, затем снимает проект и
удаляет рабочий каталог. Зелёным прогон считается только по строке
`--- PASS: TestPostgresHAFailover`: пропуск — отказ.

Job **backends** после `make test/backends` идёт `make test/redis-cluster`: service-контейнеру
GitHub Actions команду запуска (`--cluster-enabled yes`) задать нельзя. Цель сама создаёт
одноузловой кластер на динамическом порту и проверяет, что клиент находит объявленный узлом
адрес. `BSPUSH_REDIS_CLUSTER_NAME` задаёт точное имя, а не основу: если оно занято, создание
отказывает, не снимая чужой контейнер и не читая его журнал.

Job **acceptance** сервисов не объявляет: `test/acceptance/stand/run.sh` поднимает проект Compose
`<префикс>-stand` с основой `${BSPUSH_CI_PREFIX:-bspush-acceptance}`. Три контейнера на
внутренней сети без выхода наружу: `push` (Debian 12 под systemd), `nginx` (`nginx:1.30-alpine`)
и `client` (`python3` и `curl`). Для `push` и `client` Compose требует теги текущего прогона
`BSPUSH_STAND_SYSTEMD_IMAGE` и `BSPUSH_STAND_CLIENT_IMAGE`, которые задаёт раннер. Порядок —
раздел «Б» `test/acceptance/CHECKLIST.md`: пакет `ACCEPT_OLD` ставится без сети,
запускается установкой и заводится по
[руководству замены](../../site/content/docs/deployment/migration.md) (ключ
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
lintian и Trivy идут с `--rm` без заданных имён; запечатывание пакета использует
`-deb-seal-<pid>`. Жизненный цикл пакета и проверка образа используют `<префикс>-deb` и
`<префикс>-image*` с основой `${BSPUSH_CI_PREFIX:-bspush-acceptance}`. Проверка образа
проверяет версию, метки OCI, доставку с разными источниками ключа, reload и мягкую остановку;
входной образ не удаляет. Каталог секрета — временный в `.cache/` репозитория: временный
каталог macOS Docker Desktop не монтирует. Шаг `setup-buildx-action` локально пропускается,
как и остальные `uses:`: Docker Desktop с хранилищем образов containerd экспортирует OCI
нескольких платформ и штатным builder'ом.

Фикстуры собираются с временными тегами: `bspush-lintian:<имя>` для lintian,
`bspush-systemd:<имя>-debian12` или `-debian13` для жизненного цикла пакета, а для
приёмочного стенда — `bspush-systemd:<проект>-debian12` и `bspush-stand-client:<проект>-debian12`.
Занятый тег — отказ до сборки. После контейнеров снимаются только теги, сборку которых
прогон начал; кеш сборки остаётся.

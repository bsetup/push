# Инструменты сборки, выпуска и стендов

Что не входит в `go.mod`, где закреплены версии и какие образы используются стендами.
[К реестру зависимостей](../dependencies.md).

- [Инструменты вне go.mod](#5-инструменты-вне-gomod)
- [Инструменты выпуска и образы сервисов](#51-инструменты-выпуска)
- [Стенды документации](#52-стенды-документации)

## 5. Инструменты вне `go.mod`

`golangci-lint` (v2.16.0), `bufbuild/buf` (v1.76.0), `govulncheck` (`golang.org/x/vuln` v1.11.0) и
`actionlint` (`github.com/rhysd/actionlint` v1.7.12) запускаются через `go run модуль@версия` из
`Makefile` (цели `lint`, `proto`, `vuln` и `lint/workflows`) и в `go.mod` не попадают: `go run` с
явной версией не требует записи в `require`, тянет модуль напрямую из кеша сборки. Это даёт
зафиксированную версию инструмента без разрастания графа зависимостей продукта и без обязанности
обновлять их при `go mod tidy`. protoc в систему не ставится — buf несёт собственную реализацию
компилятора. Собираются инструменты тем же закреплённым тулчейном go1.27.5. Версия
`golangci-lint` идёт за тулчейном: линтер разбирает данные экспорта стандартной библиотеки той
версии
Go, которой собран, и выпуск, не знающий нового формата, на ней не работает вовсе (v2.5.0 на go1.27
—
[§4.3](compatibility.md#43-подъём-до-go-127-2026-11-12)). Инструменты закреплены на конкретных
версиях и обновляются вместе с остальными зависимостями.

### 5.1. Инструменты выпуска

Анализ зависимостей идёт под `GOOS=linux`, поэтому эти два инструмента ставятся `go install` в
`bin/tools` (закреплённая версия — в Makefile), а не зовутся `go run`: тот собрал бы сам инструмент
под linux, и на macOS он не запустился бы.

- **`github.com/google/go-licenses/v2` v2.0.1** (2025-09-08) — определяет лицензии библиотек,
  вкомпилированных в бинарь, по `go list` настоящей сборки; из его отчёта `scripts/licenses`
  собирает
  `THIRD_PARTY_LICENSES` (цель `licenses`). Рассмотрены: `github.com/mitchellh/golicense` —
  читает собранный бинарь, последний выпуск v0.2.0 от 2019-11-03; `github.com/uw-labs/lichen` —
  последний выпуск v0.1.7 от 2022-05-04; свой разбор `go list -m -json` плюс поиск файлов `LICENSE`
  — классификация
  текста лицензии (у go-licenses — `licenseclassifier/v2`) свелась бы к сравнению с образцами
  руками. Уведомления `NOTICE` go-licenses в отчёт не кладёт — их добавляет `scripts/licenses`.
- **`github.com/CycloneDX/cyclonedx-gomod` v1.12.0** (2026-08-21) — SBOM выпуска в формате
  CycloneDX (`cyclonedx-gomod app` по платформе, без серийного номера и метки времени, без
  эвристических лицензий; хеши самого генератора, зависящие от машины сборки, убирает
  `scripts/sbom normalize` — SBOM одного тега воспроизводим на любой машине, `make test/sbom`).
  Рассмотрены: `syft` (Anchore, v1.55.0) — строит SBOM образа по
  его слоям и файлам, а не по модулям сборки конкретной платформы; `spdx-sbom-generator` —
  последний выпуск v0.0.15 от 2022-07-12.
- **`aquasec/trivy` 0.77.0** — образ по digest, только в контейнере (`make scan/image` — образ в
  Docker, `make scan/oci` — каждая платформа архива выпуска своим макетом OCI), сканирует образ на
  уязвимости с исправлением; кеш базы — `.cache/trivy` под `.gitignore`. Сама база уязвимостей
  скачивается при каждом прогоне и плавает — так и задумано: вопрос «есть ли исправленная HIGH на
  дату выпуска». Пакеты базы образа те же цели сканируют и без порога по степени — `make scan/base`
  (ночной прогон) и `make scan/oci/base` (выпуск): у исправления DSA бывает степень UNKNOWN, как у
  DSA-6572-1 (отозванные корни `ca-certificates`), и порог HIGH/CRITICAL такую запись не видит.
- **`docker/setup-buildx-action` v4.4.1** (SHA `f87e5991…`) — в job'ах `image` и `release` заводит
  builder `docker-container`: экспорт OCI нескольких платформ драйверу `docker` без хранилища
  containerd недоступен. Образ BuildKit builder'а закреплён по digest — `moby/buildkit:v0.35.2`
  (`driver-opts`): порядок и сжатие слоёв архива OCI пишет он, а без закрепления действие брало
  плавающий `buildx-stable-1`, и повторная сборка тега могла дать другие байты (ADR-0047). Локально
  не
  нужен — Docker Desktop с containerd экспортирует штатным builder'ом, со своей версией BuildKit:
  архив, собранный локально, байт в байт совпадает с собранным в CI, только если совпали версии.
- **`skopeo`** — в `release.yml` выкладывает архив OCI в ghcr.io (`copy --all`). Берётся с раннера
  `ubuntu-24.04` и его версия плавает вместе с образом раннера; закрепить нечем, кроме собственного
  образа, а копирование архива в реестр от версии не зависит. Локальная проверка пути выкладки —
  `quay.io/skopeo/stable:v1.25.1@sha256:b6fcd74a47da9bedeca19330976e5251790b2397990e6d3dc972c40de106ff10`.
- **`lintian`** — ставится из архива trixie при сборке образа стенда
  (`test/acceptance/lintian.Dockerfile`, база по digest) и плавает вместе с архивом: новый тег
  завтрашнего lintian покраснит `make lint/deb` — это и нужно, но прогон не детерминирован.

Базовые образы закреплены по digest: `golang:1.27.5` и `gcr.io/distroless/static-debian13:nonroot`
(`Dockerfile`), `debian:12-slim` и `debian:13-slim` (запечатывание `.deb` и запуск бинаря в
`make release`), `debian:12` и `debian:13` (стенд systemd), `debian:13` (стенд lintian),
`aquasec/trivy:0.77.0`. Обновление базы — правка digest тем же коммитом, что проверяет сборку;
повод — красный ночной `make scan/base` (исправленная уязвимость пакета базы) или новый патч Go.

Образы сервисов job'а `backends` (`ci.yml`, а за ним `scripts/ci-local.sh`, который читает их из
workflow), стенда Sentinel и Redis Cluster `make test/redis-ha` (`test/redis-ha/compose.yaml`:
мастер, реплика, три Sentinel и шесть узлов кластера на том же `redis:7`; его же берёт из этого
файла одноузловой кластер `make test/redis-cluster`), стенда PostgreSQL primary/standby
`make test/sql-ha` (`test/sql-ha/compose.yaml`: оба сервера — `postgres:16` с тем же digest, что у
job `backends`; новых образов стенд не заводит) и `redis:7` замера `make bench/linux`
(`test/bench/linux.sh`, он же в `test/bench/buslag.sh`) — по digest, индексом всех платформ:
тег плавает, и прогон одного коммита шёл бы на разных сборках СУБД. Сервер и нагрузка замера —
в контейнерах на `alpine:3`: тег, а не digest — внутри только статический бинарь
(`CGO_ENABLED=0`) и оболочка (`sh`, `wget`); переопределяется `BSPUSH_BENCH_IMAGE`. Ссылки —
дословно те, что в `ci.yml` и файле стенда (`build/package.TestServiceImagesArePinnedByDigest`):

- `redis:7@sha256:19f8c410eb398a34e767a57c9fd37cb9fb6e8c7b34439db8e8b856d861c10669`
- `mysql:8.4@sha256:40cbe63f35f4ebcf8261d4bf3eceabce8a7d0043fef38b36315206a0c91a60ea`
- `postgres:16@sha256:8c56a5f8982cf54400049fdfa1887ac6c3894f9a3c2e1c96646a69a7b9751084`

### 5.2. Стенды документации

Сайт документации собирается в контейнере **Hugo 0.173.0** с темой
**Hugo Book 0.16.0**; версии закреплены в `site/Dockerfile`. Это инструменты документации,
а не зависимости Go-продукта.

- **`nginx:1.30-alpine`** — образ стенда `test/nginx/run.sh` (`make test/nginx`): nginx из
  [руководства nginx](../../site/content/docs/deployment/nginx.md) и конфиг роли bitrix-env перед
  сервером, `nginx -t`.
  Тег:
  стабильной ветки проверке не мешает; переопределяется `BSPUSH_NGINX_IMAGE`. Какую версию nginx
  ставит bitrix-env (его собственный пакет `bx-nginx`), исследование оригинала не зафиксировало;
  конфиг роли на том же образе гоняет и стенд приёмки (`make test/acceptance`).
- **`redis:7-alpine`** — образ Redis в [Compose](../../site/content/docs/deployment/docker.md).
  `test/compose/run.sh`
  поднимает его из файла документа. Тег — пример для читателя, а
  не закреплённый артефакт поставки.
- **Docker Compose ≥ 2.23.1** (`make test/compose`) и **`curl`, `openssl`** на машине,
  гоняющей стенды: подпись канала и запросы клиентов в сценариях `test/nginx` и `test/compose`.
  Для [стенда HA](../../site/content/docs/deployment/compose-ha.md) также нужны Docker Engine
  ≥ 28.0.0 со стандартной изоляцией bridge и свободные порты `18080`, `18082`, `19010`, `19091`,
  `19092` на `127.0.0.1`.
- **`moby/buildkit:v0.35.2`** по digest — образ builder'а `docker-container`, который заводит
  `setup-buildx-action` в CI (§5.1).

.DEFAULT_GOAL := help

BIN  := bin/bsetup-pushd
CMD  := ./cmd/bsetup-pushd
DIST := dist

# Версия сборки (NFR-30): тег vX.Y.Z[-пре] без «v»; вне тега —
# git describe (dev-сборка), без git — dev. Одна строка уходит в бинарь,
# пакеты и образ; make release берёт её только из тега на чистом дереве
# (scripts/release.sh, ADR-0047).
VERSION ?= $(shell git describe --tags --always --dirty --match 'v[0-9]*' 2>/dev/null | sed 's/^v//' | grep . || echo dev)

# Воспроизводимость: момент сборки — время коммита HEAD. Им датируются
# changelog пакета, mtime файлов .deb и слои образа; двойная сборка одного
# коммита даёт те же байты.
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
REVISION          ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
export SOURCE_DATE_EPOCH

# Тулчейн Go закреплён на одном патче для всего, что запускает make: audit,
# сборка, линтер и govulncheck идут на той же версии, что записана в go.mod
# директивой toolchain. Иначе локальный Go другого патча перехватывал бы
# сборку. golangci-lint собирается этим же тулчейном и должен знать формат
# данных экспорта его стандартной библиотеки: версия линтера идёт за
# тулчейном (docs/dependencies/tools.md §5).
GOTOOLCHAIN ?= go1.27.4
export GOTOOLCHAIN

# Поставка. Версию пакета из VERSION выводит build/package/deb/build.sh
# (пререлиз — «~», ревизия с кодовым именем дистрибутива); это единственное
# место, где она считается.
DEB_SCRIPT  := build/package/deb/build.sh
DEB_DISTS   ?= bookworm trixie
ARCHS       ?= amd64 arm64
IMAGE       ?= bsetup-pushd:local
DOCS_IMAGE        ?= bsetup-push-docs:local
DOCS_PORT         ?= 1313
DOCS_PREVIEW_PORT ?= 4173
DOCS_BASE_URL     ?= http://127.0.0.1:$(DOCS_PREVIEW_PORT)/

# Фаззинг: срок поиска на одну цель; ночной прогон CI задаёт свой
# (.github/workflows/nightly.yml).
FUZZTIME ?= 30s

LDFLAGS = -s -w -X bsetup-push/internal/version.Version=$(VERSION)

# Бинари поставки собираются без отметки VCS: в сборке образа её нет (контекст
# без .git), и бинарь dist/, пакета и образа одной архитектуры совпадают байт
# в байт (ADR-0047).
GOBUILD_DIST = CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$(LDFLAGS)"

GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0
BUF           := go run github.com/bufbuild/buf/cmd/buf@v1.47.2
GOVULNCHECK   := go run golang.org/x/vuln/cmd/govulncheck@v1.8.0
ACTIONLINT    := go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

# Инструменты выпуска ставятся go install в bin/tools, а не зовутся
# go run: анализ идёт под GOOS=linux, а go run собрал бы сам инструмент под
# linux, и на macOS он не запустился бы.
TOOLS               := $(abspath bin/tools)
GO_LICENSES_VERSION := v2.0.1
CYCLONEDX_VERSION   := v1.12.0

.PHONY: help
help: ## показать список целей
	@awk 'BEGIN{FS=":.*?## "} /^[a-zA-Z_\/\-]+:.*?## / {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## собрать бинарь в bin/bsetup-pushd
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN) $(CMD)

.PHONY: build/linux
build/linux: ## кросс-собрать статические бинари linux/amd64 и linux/arm64 в dist/ (NFR-27)
	@mkdir -p $(DIST)
	@set -e; for arch in $(ARCHS); do \
	  echo "linux/$$arch $(VERSION)"; \
	  GOOS=linux GOARCH=$$arch $(GOBUILD_DIST) -o $(DIST)/bsetup-pushd-linux-$$arch $(CMD); \
	done

.PHONY: run
run: ## запустить локально в dev-режиме (text-логи, standalone)
	go run $(CMD) serve -config configs/dev.toml

.PHONY: docs/image
docs/image: ## собрать образ Hugo для документации (нужен Docker BuildKit)
	docker buildx build --load -t $(DOCS_IMAGE) -f site/Dockerfile site

# Общий Git-каталог монтируется с сохранением относительного пути checkout:
# linked worktree разрешает commondir относительно своего Git-каталога.
define docs_git
	git_dir="$$(git rev-parse --absolute-git-dir)" || { echo "Нужен checkout Git" >&2; exit 1; }; \
	git_common_dir="$$(git rev-parse --path-format=absolute --git-common-dir)" || { echo "Нужен checkout Git" >&2; exit 1; }; \
	case "$$git_dir" in \
	  "$$git_common_dir") git_container_dir=/git/common ;; \
	  "$$git_common_dir"/*) git_container_dir="/git/common/$${git_dir#"$$git_common_dir"/}" ;; \
	  *) echo "Git-каталог checkout вне общего Git-каталога: невозможно сохранить относительный путь" >&2; exit 1 ;; \
	esac;
endef

.PHONY: docs/build
docs/build: docs/image ## собрать сайт документации в dist/site/
	@$(docs_git) \
	out="$$(sh scripts/docs-output.sh '$(subst ','"'"',$(DIST))/site' "$$git_dir" "$$git_common_dir")" || exit 1; \
	mkdir -p "$$out" || exit 1; \
	docker run --rm --init --user "$$(id -u):$$(id -g)" --tmpfs /project --network none \
	  --mount type=bind,src="$(abspath site)",dst=/repo/site,readonly \
	  --mount type=bind,src="$$git_common_dir",dst=/git/common,readonly \
	  --mount type=bind,src="$$out",dst=/out \
	  -e GIT_DIR="$$git_container_dir" -e GIT_COMMON_DIR=/git/common -e GIT_WORK_TREE=/repo \
	  $(DOCS_IMAGE) build --config /repo/site/hugo.toml --themesDir /opt/themes \
	  --noBuildLock --cacheDir /tmp/hugo-cache --destination /out --baseURL "$(DOCS_BASE_URL)" \
	  --environment production --minify --cleanDestinationDir --printPathWarnings

.PHONY: docs/dev
docs/dev: docs/image ## запустить сервер документации с обновлением при изменениях
	@$(docs_git) \
	docker run --rm --init --user "$$(id -u):$$(id -g)" --tmpfs /project \
	  -p 127.0.0.1:$(DOCS_PORT):1313 \
	  --mount type=bind,src="$(abspath site)",dst=/repo/site,readonly \
	  --mount type=bind,src="$$git_common_dir",dst=/git/common,readonly \
	  -e GIT_DIR="$$git_container_dir" -e GIT_COMMON_DIR=/git/common -e GIT_WORK_TREE=/repo \
	  $(DOCS_IMAGE) server --config /repo/site/hugo.toml --themesDir /opt/themes \
	  --noBuildLock --cacheDir /tmp/hugo-cache --bind 0.0.0.0 --port 1313 \
	  --baseURL "http://127.0.0.1:$(DOCS_PORT)/" --appendPort=false \
	  --liveReloadPort $(DOCS_PORT) --renderToMemory --disableFastRender --poll 700ms

.PHONY: docs/preview
docs/preview: ## просмотреть собранный сайт документации
	@out="$$(CDPATH= cd -P '$(subst ','"'"',$(DIST))/site' 2>/dev/null && pwd -P)" && \
	test -f "$$out/index.html" || { echo "Сначала выполните make docs/build" >&2; exit 1; }; \
	docker run --rm --init -p 127.0.0.1:$(DOCS_PREVIEW_PORT):80 \
	  --mount type=bind,src="$$out",dst=/usr/share/nginx/html,readonly nginx:1.26-alpine

.PHONY: test
test: ## прогнать тесты с -race в случайном порядке
	go test -race -count=1 -shuffle=on ./...

.PHONY: test/cover
test/cover: ## тесты + HTML-отчёт покрытия
	go test -race -coverprofile=cover.out ./...
	go tool cover -html=cover.out

# Пакеты идут параллельно, как в make test: схему на общей базе заводит
# миграция под блокировкой (ADR-0034), а пространства данных тестов
# различаются меткой прогона.
.PHONY: test/backends
test/backends: ## тесты против живых redis/mysql/postgres (нужны DSN в окружении)
	go test -race -count=1 -tags backends ./...

# Драйвер redis на одноузловом Redis Cluster (ADR-0082): контейнер со всеми
# слотами на одном узле и тесты драйвера с -race на этой машине — CROSSSLOT
# ловится по слоту, а не по узлу.
.PHONY: test/redis-cluster
test/redis-cluster: ## драйвер redis на одноузловом Redis Cluster: контрактные наборы с -race (нужен Docker)
	bash test/redis-cluster/run.sh

# Драйвер redis на Redis Sentinel (ADR-0081) и Redis Cluster (ADR-0082): стенд
# compose — мастер, реплика, три Sentinel и кластер из трёх мастеров с
# репликами — и тесты драйвера в контейнере его сети: контрактные наборы и
# переключение мастера, BSPUSH_REDIS_HA_FAILOVERS раз подряд (умолчание 3).
.PHONY: test/redis-ha
test/redis-ha: ## драйвер redis на Sentinel и Redis Cluster: контрактные наборы и переключение мастера на стенде compose (нужен Docker)
	bash test/redis-ha/run.sh

# PostgreSQL primary/standby (ADR-0083): стенд compose с потоковой репликацией
# и тест выбора writer обеими формами многоадресной строки подключения на
# хосте, с -race.
.PHONY: test/sql-ha
test/sql-ha: ## PostgreSQL primary/standby: репликация и выбор writer обеими формами DSN на стенде compose (нужен Docker)
	bash test/sql-ha/run.sh

.PHONY: test/nginx
test/nginx: ## nginx из site/content/docs/deployment/nginx.md и шаблонов bitrix-env перед сервером: nginx -t, граница доверия, клиенты (нужен Docker)
	bash test/nginx/run.sh

.PHONY: test/compose
test/compose: ## одиночные Compose и кластер HA из документации: готовность, доставка и переключение (нужен Docker)
	bash test/compose/run.sh
	$(MAKE) --no-print-directory test/compose-ha

.PHONY: test/compose-ha
test/compose-ha: ## кластер из site/content/docs/deployment/compose-ha.md: доставка после остановки push-a и мастера Redis (нужен Docker)
	bash test/compose/ha.sh

.PHONY: test/load
test/load: ## нагрузка WebSocket (NFR-23) и медленные клиенты (NFR-26); BSPUSH_LOAD_CONNS, BSPUSH_LOAD_TRANSPORT=tcp|pipe, BSPUSH_LOAD_SLOW, BSPUSH_LOAD_BUFFER
	go test -count=1 -tags load -timeout 30m -run TestWebSocketHoldsManyConnections -v ./internal/transport/
	go test -count=1 -tags load -timeout 30m -run TestSlowClientsKeepMemoryBounded -v ./internal/transport/

# Linux-замеры приёмки выпуска: живой процесс и нагрузка в контейнерах одной
# сети — цена соединения по метрикам процесса, рассылка, медленные клиенты,
# волна переподключений с докачкой, доставка на sqlite и redis, make test/load.
.PHONY: bench/linux
bench/linux: ## Linux-замеры в контейнерах: 10 000 WS и LP, рассылка, медленные клиенты, волна докачки, доставка sqlite/redis (нужен Docker)
	bash test/bench/linux.sh

# Задержка межинстансной шины: два инстанса cluster на общем Redis и харнесс
# test/stress/buslag в контейнерах одной сети (site/content/docs/deployment/capacity.md).
.PHONY: bench/buslag
bench/buslag: ## задержка шины в контейнерах: два инстанса cluster на Redis, test/stress/buslag; BSPUSH_BUSLAG_RUNS (нужен Docker)
	bash test/bench/buslag.sh

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: lint
lint: ## golangci-lint (через go run, конфиг — .golangci.yml; сперва схема конфига)
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) run ./...

.PHONY: tidy
tidy: ## привести go.mod в актуальный вид
	go mod tidy -v

.PHONY: filesize
filesize: ## проверить NFR-03: файл рабочего кода не длиннее 300 строк
	go run ./scripts/filesize

.PHONY: docwidth
docwidth: ## новые строки Markdown (от ответвления от main) не длиннее 100 знаков вне таблиц и блоков кода
	go run ./scripts/docwidth

.PHONY: trace
trace: ## сверить трассируемость требований: строка docs/requirements/traceability.md на каждый FR/NFR, тесты существуют
	go run ./scripts/trace

.PHONY: links
links: ## проверить ссылки документации без сети: файлы, якоря, домены внешних адресов
	go run ./scripts/links

.PHONY: audit
audit: vet lint test filesize docwidth trace links mutate/check ## vet + lint + test + filesize + docwidth + trace + links + mutate/check + go mod tidy -diff (перед коммитом)
	go mod tidy -diff

.PHONY: vuln
vuln: ## govulncheck по известным уязвимостям (нужна сеть; в audit не входит)
	$(GOVULNCHECK) ./...

.PHONY: licenses
licenses: ## пересобрать THIRD_PARTY_LICENSES go-licenses (нужна сеть): после любого изменения go.mod
	GOBIN=$(TOOLS) go install github.com/google/go-licenses/v2@$(GO_LICENSES_VERSION)
	go run ./scripts/licenses -tool $(TOOLS)/go-licenses -out THIRD_PARTY_LICENSES

# SBOM выпуска — по платформе, без серийного номера и метки времени, и без
# хешей самого генератора (scripts/sbom normalize): тот собран go install под
# ОС сборщика с путями его кеша модулей, и SBOM одного тега на двух машинах
# расходился только в них (ADR-0047, поправка). Без -licenses: генератор
# определяет лицензии эвристически и у части модулей ошибается (ADR-0047);
# лицензии выпуска — THIRD_PARTY_LICENSES.
.PHONY: sbom
sbom: ## SBOM CycloneDX бинарей linux/amd64 и linux/arm64 в dist/ (cyclonedx-gomod; нужна сеть при установке)
	GOBIN=$(TOOLS) go install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@$(CYCLONEDX_VERSION)
	@mkdir -p $(DIST)
	@set -e; for arch in $(ARCHS); do \
	  GOOS=linux GOARCH=$$arch CGO_ENABLED=0 $(TOOLS)/cyclonedx-gomod app -json -std \
	    -noserial -notimestamp -main cmd/bsetup-pushd -output $(DIST)/bsetup-pushd-$(VERSION)-linux-$$arch.cdx.json; \
	  go run ./scripts/sbom normalize $(DIST)/bsetup-pushd-$(VERSION)-linux-$$arch.cdx.json; \
	done

# Воспроизводимость SBOM: два make sbom — с кешами машины и с пустыми
# GOMODCACHE и GOCACHE — дают одинаковые байты.
.PHONY: test/sbom
test/sbom: ## SBOM при двух разных сборках генератора (кеш модулей машины и пустой) совпадают байт в байт (нужна сеть)
	bash test/sbom/run.sh

.PHONY: lint/workflows
lint/workflows: ## actionlint по .github/workflows
	$(ACTIONLINT)

.PHONY: build/harness
build/harness: ## собрать харнессы test/ (тег harness): компилируются, чтобы не сгнить
	go build -tags harness ./test/...

.PHONY: fuzz
fuzz: ## фаззинг: каждая фазз-цель FUZZTIME (умолчание 30s); находка — в testdata/fuzz пакета
	FUZZTIME=$(FUZZTIME) bash scripts/fuzz.sh

.PHONY: mutate
mutate: ## мутационная проверка: MUTANTS=core|transport|sabotage [IDS="C06 R01"]
	python3 -I scripts/mutate/mutate.py $(MUTANTS) $(IDS)

.PHONY: mutate/check
mutate/check: ## наборы мутантов применимы к коду: каждая подмена находится ровно один раз (без прогона тестов)
	python3 -I scripts/mutate/mutate.py --check

.PHONY: ci-local
ci-local: ## повторить job'ы CI локально: audit и backends на временных контейнерах
	bash scripts/ci-local.sh

.PHONY: proto
proto: ## сгенерировать Go-код из api/proto (buf через go run, protoc в системе не нужен)
	$(BUF) generate

# Пакет несёт тот же бинарь, что build/linux кладёт в dist/: один артефакт на
# архитектуру для обоих дистрибутивов, выпуска и образа (ADR-0047).
.PHONY: package/deb
package/deb: build/linux ## собрать .deb для Debian 12 и 13 (amd64, arm64) в dist/ с версией VERSION
	@set -e; for dist in $(DEB_DISTS); do for arch in $(ARCHS); do \
	  echo "$$dist/$$arch: $$(bash $(DEB_SCRIPT) debversion --version $(VERSION) --dist $$dist)"; \
	  bash $(DEB_SCRIPT) deb --out $(DIST) --version $(VERSION) \
	    --dist $$dist --arch $$arch --binary $(DIST)/bsetup-pushd-linux-$$arch; \
	done; done

# Файлы пакетов текущей VERSION: в dist/ могут лежать пакеты других версий.
DEB_FILES = $(foreach d,$(DEB_DISTS),$(foreach a,$(ARCHS),$(DIST)/bsetup-pushd_$(shell bash $(DEB_SCRIPT) debversion --version $(VERSION) --dist $(d))_$(a).deb))

.PHONY: lint/deb
lint/deb: package/deb ## lintian по пакетам VERSION (нужен Docker): замечание сверх подавленных — отказ
	bash test/acceptance/lintian.sh $(DEB_FILES)

# Жизненный цикл пакета: два пакета архитектуры этой машины, кандидат и
# выпуск одной версии (апгрейд заодно доказывает «~» в версии dpkg), и
# харнесс под systemd на каждом дистрибутиве. Пакеты прочих апгрейдов
# харнесс пересобирает из выпуска сам (docs/development/release.md).
DEB_TEST_ARCH ?= $(shell go env GOARCH)
DEB_TEST_OLD  := 0.0.1-rc.1
DEB_TEST_NEW  := 0.0.1

.PHONY: test/deb
test/deb: ## жизненный цикл .deb под systemd без сети на Debian 12 и 13 (нужен Docker)
	@$(MAKE) --no-print-directory package/deb VERSION=$(DEB_TEST_OLD) DIST=$(DIST)/deb-test/old ARCHS=$(DEB_TEST_ARCH)
	@$(MAKE) --no-print-directory package/deb VERSION=$(DEB_TEST_NEW) DIST=$(DIST)/deb-test/new ARCHS=$(DEB_TEST_ARCH)
	@set -e; for d in $(DEB_DISTS); do \
	  bash test/acceptance/deb-lifecycle.sh $$d \
	    $(DIST)/deb-test/old/bsetup-pushd_$$(bash $(DEB_SCRIPT) debversion --version $(DEB_TEST_OLD) --dist $$d)_$(DEB_TEST_ARCH).deb \
	    $(DIST)/deb-test/new/bsetup-pushd_$$(bash $(DEB_SCRIPT) debversion --version $(DEB_TEST_NEW) --dist $$d)_$(DEB_TEST_ARCH).deb \
	    $(DEB_TEST_OLD) $(DEB_TEST_NEW); \
	done

# Стенд приёмки выпуска: машина bitrix-env без живого портала — nginx роли
# push-server, пакет под systemd с фрагментом bitrix-env, издатель PHP-формой и
# клиенты pull.js; под трафиком — перечитывание без обрывов подписки, мягкая
# остановка и апгрейд ACCEPT_OLD → ACCEPT_NEW. Пакеты — Debian 12, архитектура
# этой машины, из рабочего дерева; кандидат выпуска гоняется теми же скриптами
# на пакетах его тега (test/acceptance/CHECKLIST.md).
ACCEPT_OLD ?= 0.0.1-rc.1
ACCEPT_NEW ?= 0.0.1

.PHONY: test/acceptance
test/acceptance: ## стенд bitrix-env: nginx роли, .deb под systemd, PHP-форма, клиенты pull.js, перечитывание, остановка и апгрейд под трафиком (нужен Docker)
	@$(MAKE) --no-print-directory package/deb VERSION=$(ACCEPT_OLD) DIST=$(DIST)/acceptance/old ARCHS=$(DEB_TEST_ARCH) DEB_DISTS=bookworm
	@$(MAKE) --no-print-directory package/deb VERSION=$(ACCEPT_NEW) DIST=$(DIST)/acceptance/new ARCHS=$(DEB_TEST_ARCH) DEB_DISTS=bookworm
	bash test/acceptance/stand/run.sh \
	  $(DIST)/acceptance/old/bsetup-pushd_$$(bash $(DEB_SCRIPT) debversion --version $(ACCEPT_OLD) --dist bookworm)_$(DEB_TEST_ARCH).deb \
	  $(DIST)/acceptance/new/bsetup-pushd_$$(bash $(DEB_SCRIPT) debversion --version $(ACCEPT_NEW) --dist bookworm)_$(DEB_TEST_ARCH).deb \
	  $(ACCEPT_OLD) $(ACCEPT_NEW)

# Образ: метки OCI, момент сборки из SOURCE_DATE_EPOCH, без аттестаций
# buildx — в provenance время сборки, и образ одного коммита перестал бы
# совпадать байт в байт (ADR-0047). CREATED — тот же момент в
# RFC 3339 для метки org.opencontainers.image.created.
IMAGE_NAME    ?= ghcr.io/bsetup/push
OCI_PLATFORMS ?= linux/amd64,linux/arm64
OCI_ARCHIVE   ?= $(DIST)/bsetup-pushd-$(VERSION)-oci.tar
CREATED        = $(shell date -u -d @$(SOURCE_DATE_EPOCH) +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -r $(SOURCE_DATE_EPOCH) +%Y-%m-%dT%H:%M:%SZ)
DOCKER_BUILD_FLAGS ?=
DOCKER_BUILD   = docker buildx build -f build/package/Dockerfile --provenance=false --sbom=false $(DOCKER_BUILD_FLAGS) \
	--build-arg VERSION=$(VERSION) --build-arg REVISION=$(REVISION) --build-arg CREATED=$(CREATED) \
	--build-arg SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH)

# lint/release проверяет файлы dist/release/<версия>/, которые уходят в GitHub
# Release (job release, release.yml); lint/deb пересобирает пакеты.
.PHONY: lint/release
lint/release: ## lintian по пакетам выпуска dist/release/$(VERSION)/ (нужен Docker)
	bash test/acceptance/lintian.sh $(wildcard $(DIST)/release/$(VERSION)/*.deb)

.PHONY: package/docker
package/docker: ## собрать Docker-образ $(IMAGE) под платформу этой машины
	$(DOCKER_BUILD) --load -t $(IMAGE) .

.PHONY: package/oci
package/oci: ## образ linux/amd64 и linux/arm64 одним архивом OCI в dist/ (без эмуляции; воспроизводим на холодном кеше)
	@mkdir -p $(DIST)
	$(DOCKER_BUILD) --platform $(OCI_PLATFORMS) \
	  --output type=oci,dest=$(OCI_ARCHIVE),name=$(IMAGE_NAME):$(VERSION),rewrite-timestamp=true .

.PHONY: test/image
test/image: ## образ $(IMAGE): version, метки, лицензии, отказ без ключа, ключ переменной, файлом и из таблицы, docker kill -s HUP, пробы, публикация снаружи, остановка (нужен Docker и python3; образ — make package/docker)
	bash test/acceptance/image.sh $(IMAGE) $(VERSION)

# trivy — образом по digest, только в контейнере; кеш базы уязвимостей — в
# .cache/trivy под .gitignore. Отказ — HIGH или CRITICAL, у которой есть
# исправление: неисправленную нечем закрыть, кроме смены базы.
TRIVY_IMAGE := aquasec/trivy:0.76.0@sha256:2416d1f74045b57274df1a340eee6b510cacd73c66a6ccb8da092b117eb7d222
TRIVY_CACHE ?= .cache/trivy
TRIVY_SCAN  = --no-progress --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1
# Пакеты базы образа — без порога по степени: у исправления Debian Security
# Advisory степень бывает UNKNOWN, и порог HIGH,CRITICAL её не видит
# (пример: DSA-6572-1, отозванные корни ca-certificates). Любая исправленная
# уязвимость пакета базы — повод поднять digest distroless.
# Уязвимости Go в бинаре здесь не смотрятся: их с достижимостью судит
# govulncheck (make vuln), а без порога trivy красил бы прогон и
# недостижимыми.
TRIVY_BASE  = --no-progress --scanners vuln --pkg-types os --ignore-unfixed --exit-code 1

# trivy_image <флаги> — образ $(IMAGE) из Docker.
define trivy_image
	@mkdir -p $(TRIVY_CACHE)
	docker run --rm --name $${BSPUSH_CI_PREFIX:-bspush-ci}-trivy -v /var/run/docker.sock:/var/run/docker.sock \
	  -v $(abspath $(TRIVY_CACHE)):/root/.cache/trivy $(TRIVY_IMAGE) image $(1) $(IMAGE)
endef

# trivy_oci <флаги> — архив выпуска по платформе: из макета OCI с
# несколькими платформами trivy берёт первую и --platform не слушает
# (scripts/oci). Макет — в своём каталоге на каждый прогон: Docker Desktop
# может отдать контейнеру пустой вид каталога, удалённого и созданного заново
# по тому же пути сразу после предыдущего скана (scan/oci, затем scan/oci/base).
define trivy_oci
	@mkdir -p $(TRIVY_CACHE) .cache/scan
	@set -e; for arch in $(ARCHS); do \
	  dir=$$(mktemp -d $(abspath .cache/scan)/$$arch.XXXXXX); \
	  go run ./scripts/oci layout $(OCI_ARCHIVE) linux/$$arch $$dir; \
	  echo "trivy: $(OCI_ARCHIVE) linux/$$arch"; \
	  docker run --rm --name $${BSPUSH_CI_PREFIX:-bspush-ci}-trivy -v $$dir:/layout:ro \
	    -v $(abspath $(TRIVY_CACHE)):/root/.cache/trivy $(TRIVY_IMAGE) image $(1) --input /layout; \
	  rm -rf $$dir; \
	done
endef

.PHONY: scan/image
scan/image: ## trivy по образу $(IMAGE) в Docker: HIGH/CRITICAL с исправлением — отказ (нужна сеть)
	$(call trivy_image,$(TRIVY_SCAN))

.PHONY: scan/base
scan/base: ## trivy по пакетам базы образа $(IMAGE): исправленная уязвимость любой степени — отказ (нужна сеть; ночной прогон)
	$(call trivy_image,$(TRIVY_BASE))

.PHONY: scan/oci
scan/oci: ## trivy по каждой платформе архива $(OCI_ARCHIVE): HIGH/CRITICAL с исправлением — отказ (нужна сеть)
	$(call trivy_oci,$(TRIVY_SCAN))

.PHONY: scan/oci/base
scan/oci/base: ## trivy по пакетам базы каждой платформы архива $(OCI_ARCHIVE): исправленная уязвимость любой степени — отказ (нужна сеть; выпуск)
	$(call trivy_oci,$(TRIVY_BASE))

.PHONY: release
release: ## выпуск из тега vX.Y.Z[-пре] на чистом дереве (RELEASE_TAG — если тегов несколько): dist/release/<версия>/ (ADR-0047)
	@bash scripts/release.sh

.PHONY: clean
clean: ## удалить артефакты сборки
	rm -rf bin cover.out dist

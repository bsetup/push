.DEFAULT_GOAL := help

BIN  := bin/bsetup-pushd
CMD  := ./cmd/bsetup-pushd
DIST := dist

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

# Тулчейн Go закреплён на одном патче для всего, что запускает make: audit,
# сборка, линтер и govulncheck идут на той же версии, что записана в go.mod
# директивой toolchain. Без этого локальный Go новее (go1.27) молча
# перехватывал бы сборку: golangci-lint v2.5.0 на нём не работает вовсе.
GOTOOLCHAIN ?= go1.26.9
export GOTOOLCHAIN

# Поставка (шаг 15). PKG_VERSION — апстрим-версия пакета; ревизию и кодовое
# имя дистрибутива к ней приписывает build/package/deb/build.sh, он же
# остаётся единственным местом, где эта версия считается.
PKG_VERSION ?= 1.0.0
DEB_SCRIPT  := build/package/deb/build.sh
DEB_DISTS   ?= bookworm trixie
DEB_ARCHS   ?= amd64 arm64
IMAGE       ?= bsetup-pushd:local

# Фаззинг (шаг 24): срок поиска на одну цель; ночной прогон CI берёт 60s.
FUZZTIME ?= 30s

LDFLAGS = -s -w -X bsetup-push/internal/version.Version=

GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.5.0
BUF           := go run github.com/bufbuild/buf/cmd/buf@v1.47.2
GOVULNCHECK   := go run golang.org/x/vuln/cmd/govulncheck@v1.8.0
ACTIONLINT    := go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: help
help: ## показать список целей
	@awk 'BEGIN{FS=":.*?## "} /^[a-zA-Z_\/\-]+:.*?## / {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## собрать бинарь в bin/bsetup-pushd
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)$(VERSION)" -o $(BIN) $(CMD)

.PHONY: build/linux
build/linux: ## кросс-собрать статические бинари linux/amd64 и linux/arm64 в dist/ (NFR-27)
	@mkdir -p $(DIST)
	@set -e; for arch in $(DEB_ARCHS); do \
	  echo "linux/$$arch"; \
	  GOOS=linux GOARCH=$$arch CGO_ENABLED=0 go build -trimpath \
	    -ldflags="$(LDFLAGS)$(VERSION)" -o $(DIST)/bsetup-pushd-linux-$$arch $(CMD); \
	done

.PHONY: run
run: ## запустить локально в dev-режиме (text-логи, standalone)
	go run $(CMD) serve -config configs/dev.toml

.PHONY: test
test: ## прогнать тесты с -race в случайном порядке
	go test -race -count=1 -shuffle=on ./...

.PHONY: test/cover
test/cover: ## тесты + HTML-отчёт покрытия
	go test -race -coverprofile=cover.out ./...
	go tool cover -html=cover.out

# Пакеты идут параллельно, как и в make test: схему на общей базе заводит
# миграция под блокировкой (ADR-0034), а пространства данных тестов
# различаются меткой прогона (П5-09, П5-19).
.PHONY: test/backends
test/backends: ## тесты против живых redis/mysql/postgres (нужны DSN в окружении)
	go test -race -count=1 -tags backends ./...

.PHONY: test/nginx
test/nginx: ## граница доверия через nginx с конфигом из docs/deployment.md §5 (нужен Docker)
	bash test/nginx/run.sh

.PHONY: test/load
test/load: ## нагрузка WebSocket (NFR-23) и медленные клиенты (NFR-26); BSPUSH_LOAD_CONNS, BSPUSH_LOAD_TRANSPORT=tcp|pipe, BSPUSH_LOAD_SLOW, BSPUSH_LOAD_BUFFER
	go test -count=1 -tags load -timeout 30m -run TestWebSocketHoldsManyConnections -v ./internal/transport/
	go test -count=1 -tags load -timeout 30m -run TestSlowClientsKeepMemoryBounded -v ./internal/transport/

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: lint
lint: ## golangci-lint (через go run, конфиг — .golangci.yml)
	$(GOLANGCI_LINT) run ./...

.PHONY: tidy
tidy: ## привести go.mod в актуальный вид
	go mod tidy -v

.PHONY: filesize
filesize: ## проверить NFR-03: файл рабочего кода не длиннее 300 строк
	go run ./scripts/filesize

.PHONY: auditskips
auditskips: ## сверить t.Skip("шаг N: ID") тестов с реестром docs/plans/02-audit.md
	go run ./scripts/auditskips

.PHONY: trace
trace: ## сверить трассируемость требований: строка docs/plans/02-audit.md на каждый FR/NFR, тесты существуют
	go run ./scripts/trace

.PHONY: audit
audit: vet lint test filesize auditskips trace ## vet + lint + test + filesize + auditskips + trace (перед коммитом)
	go mod tidy -diff

.PHONY: vuln
vuln: ## govulncheck по известным уязвимостям (нужна сеть; в audit не входит)
	$(GOVULNCHECK) ./...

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

.PHONY: ci-local
ci-local: ## повторить job'ы CI локально: audit и backends на временных контейнерах
	bash scripts/ci-local.sh

.PHONY: proto
proto: ## сгенерировать Go-код из api/proto (buf через go run, protoc в системе не нужен)
	$(BUF) generate

.PHONY: package/deb
package/deb: ## собрать .deb для Debian 12 и 13 (amd64, arm64) в dist/
	@mkdir -p $(DIST)
	@set -e; for dist in $(DEB_DISTS); do for arch in $(DEB_ARCHS); do \
	  version="$$(bash $(DEB_SCRIPT) debversion --version $(PKG_VERSION) --dist $$dist)"; \
	  binary="$(DIST)/bsetup-pushd-$$dist-$$arch"; \
	  echo "$$dist/$$arch: $$version"; \
	  GOOS=linux GOARCH=$$arch CGO_ENABLED=0 go build -trimpath \
	    -ldflags="$(LDFLAGS)$$version" -o $$binary $(CMD); \
	  bash $(DEB_SCRIPT) deb --out $(DIST) --version $(PKG_VERSION) \
	    --dist $$dist --arch $$arch --binary $$binary; \
	done; done

.PHONY: package/docker
package/docker: ## собрать Docker-образ $(IMAGE)
	docker build -f build/package/Dockerfile --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: clean
clean: ## удалить артефакты сборки
	rm -rf bin cover.out dist

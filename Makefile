.DEFAULT_GOAL := help

BIN  := bin/bsetup-pushd
CMD  := ./cmd/bsetup-pushd

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.5.0
BUF           := go run github.com/bufbuild/buf/cmd/buf@v1.47.2

.PHONY: help
help: ## показать список целей
	@awk 'BEGIN{FS=":.*?## "} /^[a-zA-Z_\/\-]+:.*?## / {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## собрать бинарь в bin/bsetup-pushd
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X bsetup-push/internal/version.Version=$(VERSION)" -o $(BIN) $(CMD)

.PHONY: run
run: ## запустить локально в dev-режиме (text-логи, standalone)
	go run $(CMD) serve -config configs/dev.toml

.PHONY: test
test: ## прогнать тесты с -race
	go test -race -count=1 ./...

.PHONY: test/cover
test/cover: ## тесты + HTML-отчёт покрытия
	go test -race -coverprofile=cover.out ./...
	go tool cover -html=cover.out

.PHONY: test/backends
test/backends: ## тесты драйверов против живых redis/mysql/postgres (нужны DSN в окружении)
	go test -race -count=1 -tags backends ./internal/backend/...

.PHONY: test/load
test/load: ## нагрузочный сценарий WebSocket (NFR-23); BSPUSH_LOAD_CONNS, BSPUSH_LOAD_TRANSPORT=tcp|pipe
	go test -count=1 -tags load -timeout 30m -run TestWebSocketHoldsManyConnections -v ./internal/transport/

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: lint
lint: ## golangci-lint (через go run, конфиг — .golangci.yml)
	$(GOLANGCI_LINT) run ./...

.PHONY: tidy
tidy: ## привести go.mod в актуальный вид
	go mod tidy -v

.PHONY: audit
audit: vet lint test ## vet + lint + test (перед коммитом)
	go mod tidy -diff

.PHONY: proto
proto: ## сгенерировать Go-код из api/proto (buf через go run, protoc в системе не нужен)
	$(BUF) generate

.PHONY: clean
clean: ## удалить артефакты сборки
	rm -rf bin cover.out dist

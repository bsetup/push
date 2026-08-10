# Образ bsetup-pushd. Собирается из корня репозитория:
#
#   docker build -f build/package/Dockerfile -t bsetup-pushd:local .
#
# либо целью make package/docker.

FROM golang:1.26 AS build
WORKDIR /src
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X bsetup-push/internal/version.Version=${VERSION}" \
    -o /out/bsetup-pushd ./cmd/bsetup-pushd
# Пустой каталог под данные: в финальном слое нет шелла, а создать его там
# нечем иначе.
RUN mkdir -p /out/state

# distroless/static, а не scratch: бинарь статический и без cgo, но при
# подключении к managed Redis и СУБД по TLS нужен набор корневых
# сертификатов — distroless/static его несёт, оставаясь без шелла и без
# пакетного менеджера. Тег nonroot запускает процесс от uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/bsetup-pushd /usr/bin/bsetup-pushd
COPY configs/standalone.toml /etc/bsetup-pushd/config.toml

# Каталог истории для режимов с store.driver = "sqlite". Владелец задаётся
# здесь, потому что именованный том Docker наследует владельца и права из
# образа: созданный самим Docker пустой том принадлежал бы root, и процесс от
# uid 65532 не создал бы в нём файла базы.
COPY --from=build --chown=65532:65532 /out/state /var/lib/bsetup-pushd

# Служебный слушатель в контейнере обязан слушать не loopback: /healthz и
# /readyz спрашивает оркестратор снаружи, а умолчание конфигурации —
# 127.0.0.1:9090. Переменная сильнее файла (docs/configuration.md §6),
# поэтому переопределение видно и на смонтированном конфиге; разрешившийся
# адрес всегда печатает bsetup-pushd config.
ENV BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090

EXPOSE 8080 9090

ENTRYPOINT ["/usr/bin/bsetup-pushd"]
CMD ["serve", "-config", "/etc/bsetup-pushd/config.toml"]

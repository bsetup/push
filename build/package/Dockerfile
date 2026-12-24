# Образ bsetup-pushd. Собирается из корня репозитория:
#
#   docker buildx build -f build/package/Dockerfile -t bsetup-pushd:local .
#
# либо целями make package/docker (образ этой машины) и make package/oci
# (linux/amd64 и linux/arm64 одним архивом OCI, воспроизводимо).

# Сборка идёт на платформе сборочной машины и кросс-компилирует под целевую:
# эмуляции не нужно ни для одной архитектуры манифеста. Базы закреплены по
# digest, тулчейн — тот же патч, что toolchain в go.mod, флаги — те же, что у
# make build/linux. Поэтому бинарь образа совпадает с бинарём выпуска байт в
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
# и создать их там нечем.
RUN mkdir -p /out/state /out/conf.d

# distroless/static вместо scratch: бинарь статический и без cgo, но при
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
      org.opencontainers.image.documentation="https://github.com/bsetup/push/blob/main/site/content/docs/deployment/README.md" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.base.name="gcr.io/distroless/static-debian13:nonroot"

COPY --from=build /out/bsetup-pushd /usr/bin/bsetup-pushd
COPY build/package/config/docker.toml /etc/bsetup-pushd/config.toml
# Раскладка пакета: пустой conf.d и арендатор default без ключа в tenants.d —
# ключ задаёт переменная BSPUSH_TENANT_DEFAULT_KEY или …_KEY_FILE
# (site/content/docs/deployment/docker.md).
COPY --from=build /out/conf.d /etc/bsetup-pushd/conf.d
COPY build/package/config/docker-default.toml /etc/bsetup-pushd/tenants.d/default.toml
COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/

# Каталог истории для режимов с store.driver = "sqlite". Владелец задаётся
# здесь, потому что именованный том Docker наследует владельца и права из
# образа: созданный самим Docker пустой том принадлежал бы root, и процесс от
# uid 65532 не создал бы в нём файла базы. VOLUME не объявлен: анонимный том
# на каждый docker run без -v остаётся висеть после docker rm.
COPY --from=build --chown=65532:65532 /out/state /var/lib/bsetup-pushd

# Служебный слушатель в контейнере слушает не loopback: /healthz и /readyz
# спрашивает оркестратор снаружи, а умолчание observability.address — loopback.
# Переменная сильнее файла (site/content/docs/configuration/params.md, раздел «Переменные
# окружения») и не зависит от состава файла, поэтому действует и на
# смонтированный конфиг; итоговый адрес печатает bsetup-pushd config.
# Слушатели маршрутов открывает на все адреса контейнера конфигурация образа
# (build/package/config/docker.toml): переменная с индексом переписала бы чужой
# слушатель смонтированного конфига.
ENV BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090

EXPOSE 8080 9010 9090

# Мягкая остановка — SIGTERM, как у юнита (ADR-0007). Ей нужны
# shutdown_delay + shutdown_timeout, а три последних шага вправе выйти за этот
# срок до 250 мс каждый (ADR-0042); поэтому docker stop -t 45
# (site/content/docs/deployment/docker.md).
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/bin/bsetup-pushd"]
CMD ["serve", "-config", "/etc/bsetup-pushd/config.toml"]

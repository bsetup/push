
# Тулчейн и флаги совпадают с выпуском для идентичности бинаря (ADR-0047).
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
# В финальном слое нет shell для создания каталогов.
RUN mkdir -p /out/state /out/conf.d

# distroless/static содержит корневые сертификаты для TLS к Redis и СУБД.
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
COPY --from=build /out/conf.d /etc/bsetup-pushd/conf.d
COPY build/package/config/docker-default.toml /etc/bsetup-pushd/tenants.d/default.toml
COPY LICENSE THIRD_PARTY_LICENSES /usr/share/doc/bsetup-pushd/

# Именованный том наследует владельца каталога: uid 65532 должен писать SQLite.
# VOLUME не объявлен, чтобы docker run без -v не оставлял анонимный том.
COPY --from=build --chown=65532:65532 /out/state /var/lib/bsetup-pushd

# Пробы оркестратора требуют не loopback; ENV действует и на смонтированный конфиг.
# Маршрутные слушатели заданы в docker.toml: индексная ENV переписала бы
# слушатель смонтированного конфига.
ENV BSPUSH_OBSERVABILITY_ADDRESS=0.0.0.0:9090

EXPOSE 8080 9010 9090

# docker stop -t 45 учитывает shutdown_delay + shutdown_timeout и три
# завершающих шага до 250 мс каждый (ADR-0042).
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/bin/bsetup-pushd"]
CMD ["serve", "-config", "/etc/bsetup-pushd/config.toml"]

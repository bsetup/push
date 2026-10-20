# lintian для пакетов bsetup-pushd (make lint/deb). Образ ставит lintian из
# сети при сборке; сам прогон идёт в контейнере без сети, пакеты приезжают
# архивом через stdin.
FROM debian:13@sha256:913f6706df59a68922d1dd08f78c2476560a8d367897200a6005b00e5f67c2d5
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends lintian \
 && rm -rf /var/lib/apt/lists/*

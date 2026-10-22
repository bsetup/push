# Клиент стенда приёмки (test/acceptance/stand): портал без PHP. Харнесс
# test/acceptance/bitrix — статический бинарь, его run.sh кладёт docker cp;
# python3 — для векторов smoke.py и binary_mode.py (только стандартная
# библиотека), curl — для проверок обходов и мобильных портов. База — по
# digest, та же, что у стенда systemd (test/acceptance/systemd.Dockerfile).
ARG BASE=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*

ARG BASE=debian:12@sha256:b67460dbc208490b4a9bc304fbf64bdbba683ac535343686e2fe5639eeffd9e6
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends python3 curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*

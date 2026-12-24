ARG BASE=debian:12@sha256:b67460dbc208490b4a9bc304fbf64bdbba683ac535343686e2fe5639eeffd9e6
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
# policy-rc.d образа запрещает старт сервисов; стенд должен вести себя как хост.
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv dbus passwd curl ca-certificates openssl \
 && rm -rf /var/lib/apt/lists/* /usr/sbin/policy-rc.d
STOPSIGNAL SIGRTMIN+3
CMD ["/lib/systemd/systemd"]

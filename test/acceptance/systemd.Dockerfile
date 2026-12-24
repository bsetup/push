ARG BASE=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
# policy-rc.d образа запрещает старт сервисов; стенд должен вести себя как хост.
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv dbus passwd curl ca-certificates openssl \
 && rm -rf /var/lib/apt/lists/* /usr/sbin/policy-rc.d
STOPSIGNAL SIGRTMIN+3
CMD ["/lib/systemd/systemd"]

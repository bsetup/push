# Debian с systemd — стенд жизненного цикла пакета (test/acceptance/deb-lifecycle.sh).
# Пакеты, которые ставит образ, нужны стенду, а не bsetup-pushd: сам пакет
# ставится в контейнер, запущенный с --network none (NFR-28).
ARG DEBIAN=12
FROM debian:${DEBIAN}
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv dbus procps passwd \
 && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/lib/systemd/systemd"]

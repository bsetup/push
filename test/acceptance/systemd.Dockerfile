# Debian с systemd — стенд жизненного цикла пакета (test/acceptance/deb-lifecycle.sh).
# Пакеты, которые ставит образ, нужны стенду, а не bsetup-pushd: сам пакет
# ставится в контейнер, запущенный с --network none (NFR-28). curl — пробы
# /healthz, /readyz и /metrics изнутри контейнера; openssl — пары TLS
# слушателя на 443 и серийный номер, который слушатель отдаёт рукопожатию
# (openssl s_client). procps (kill, ps) не ставится намеренно:
# maintainer-скриптам и юниту он не нужен — SIGHUP перечитывания шлёт
# подкомандой reload сам бинарь, а не /bin/kill (ADR-0070), — и стенд без
# него это доказывает.
# База — по digest, как и у сборки (ADR-0047); BASE задаёт make test/deb
# через deb-lifecycle.sh.
ARG BASE=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858
FROM ${BASE}
ENV DEBIAN_FRONTEND=noninteractive
# policy-rc.d базового образа Docker («exit 101») запрещает сервисам
# стартовать при сборке образов; стенд изображает хост, и deb-systemd-invoke
# здесь обязан работать, как на машине администратора.
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd systemd-sysv dbus passwd curl ca-certificates openssl \
 && rm -rf /var/lib/apt/lists/* /usr/sbin/policy-rc.d
STOPSIGNAL SIGRTMIN+3
CMD ["/lib/systemd/systemd"]

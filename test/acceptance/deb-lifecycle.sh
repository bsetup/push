#!/usr/bin/env bash
# deb-lifecycle.sh — жизненный цикл пакета .deb под настоящим systemd без сети:
# установка, включение без ключа, правка conffile администратором, апгрейд без
# tty, удаление, повторная установка, purge и установка поверх оставшейся
# группы. Харнесс аудита П10 (docs/plans/02-audit.md: П10-03, П10-05, П10-07):
# каждая проверка печатает OK или FAIL, любой FAIL — код выхода 1.
#
#   test/acceptance/deb-lifecycle.sh bookworm dist/old.deb dist/new.deb
#
# Пакеты собираются make package/deb с разными PKG_VERSION; архитектура —
# архитектура этой машины. Контейнер временный, с --network none (NFR-28), и
# удаляется в любом исходе. Имя контейнера — ${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb.
set -euo pipefail

codename=${1:?кодовое имя: bookworm или trixie}
old=${2:?путь к .deb предыдущей версии}
new=${3:?путь к .deb новой версии}
case "$codename" in
  bookworm) debian=12 ;;
  trixie) debian=13 ;;
  *) echo "неизвестный дистрибутив: $codename" >&2; exit 2 ;;
esac
for f in "$old" "$new"; do
  [ -f "$f" ] || { echo "нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
image="bspush-systemd:debian$debian"
name="${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb"
failures=0

cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT

check() { # check <описание> <команда…>: OK, если команда в контейнере успешна
  local what=$1; shift
  if docker exec "$name" sh -c "$*" >/dev/null 2>&1; then
    echo "OK   $what"
  else
    echo "FAIL $what"
    failures=$((failures + 1))
  fi
}

run() { docker exec "$name" sh -c "$*"; }

docker build -q -t "$image" --build-arg DEBIAN="$debian" -f "$here/systemd.Dockerfile" "$here" >/dev/null
cleanup
docker run -d --name "$name" --privileged --cgroupns=host --network none \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw "$image" >/dev/null
docker cp "$old" "$name:/old.deb"
docker cp "$new" "$name:/new.deb"
for _ in $(seq 1 50); do
  run 'systemctl is-system-running 2>/dev/null | grep -Eq "running|degraded"' && break
  sleep 0.2
done
export_env='export DEBIAN_FRONTEND=noninteractive'

echo "== установка без сети"
check "dpkg -i проходит" "$export_env; dpkg -i /old.deb </dev/null"
check "учётная запись сервиса заведена" "id bsetup-pushd"
check "каталог данных 0750 и принадлежит сервису" 'test "$(stat -c %a:%U /var/lib/bsetup-pushd)" = 750:bsetup-pushd'
check "сервис не включён и не запущен (ADR-0031)" '! systemctl is-enabled bsetup-pushd && ! systemctl is-active bsetup-pushd'

echo "== включение без ключа подписи (П10-05)"
run 'systemctl enable --now bsetup-pushd' >/dev/null 2>&1 || true
sleep 40
check "перезапуски упираются в StartLimitBurst" 'test "$(systemctl show -p NRestarts --value bsetup-pushd)" -le 5'
check "юнит останавливается в состоянии failed" 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = failed'

echo "== ключ задан, администратор правит conffile"
run 'systemctl stop bsetup-pushd; systemctl reset-failed bsetup-pushd'
run 'echo BSPUSH_SECURITY_KEY=acceptancekeyacceptancekey0123456789 >> /etc/default/bsetup-pushd'
run 'echo "# правка администратора" >> /etc/bsetup-pushd/config.toml'
check "сервис стартует с ключом" 'systemctl start bsetup-pushd && sleep 2 && systemctl is-active bsetup-pushd'
pid=$(run 'systemctl show -p MainPID --value bsetup-pushd')

echo "== апгрейд без tty и без флагов dpkg (П10-03)"
check "dpkg -i новой версии проходит" "$export_env; dpkg -i /new.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "правка администратора в conffile сохранена" 'grep -q "правка администратора" /etc/bsetup-pushd/config.toml'
check "сервис активен на новом бинаре" "systemctl is-active bsetup-pushd && test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" != \"$pid\""

echo "== удаление и повторная установка"
check "dpkg -r проходит" 'dpkg -r bsetup-pushd </dev/null'
check "сервис остановлен" '! systemctl is-active bsetup-pushd'
check "данные и конфигурация остались" 'test -d /var/lib/bsetup-pushd && test -f /etc/bsetup-pushd/config.toml'
check "повторная установка проходит" "$export_env; dpkg -i /old.deb </dev/null"

echo "== purge"
check "dpkg -P проходит" 'dpkg -P bsetup-pushd </dev/null'
check "данные, журналы и конфигурация удалены" '! test -e /var/lib/bsetup-pushd && ! test -e /var/log/bsetup-pushd && ! test -e /etc/bsetup-pushd'
check "учётная запись сохранена намеренно" 'id bsetup-pushd'

echo "== установка поверх оставшейся группы без пользователя (П10-07)"
run 'userdel bsetup-pushd 2>/dev/null; getent group bsetup-pushd >/dev/null || groupadd --system bsetup-pushd'
check "dpkg -i проходит" "$export_env; dpkg -i /old.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'

echo "== итог: $failures проверок не прошло"
[ "$failures" -eq 0 ]

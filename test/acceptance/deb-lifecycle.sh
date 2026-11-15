#!/usr/bin/env bash
# deb-lifecycle.sh — жизненный цикл пакета .deb под настоящим systemd без сети:
# установка, включение без ключа, песочница юнита и пробы работающего сервиса,
# правка conffile администратором, апгрейд без tty — с неизменным conffile и с
# изменённым, удаление, повторная установка, purge, установка поверх
# оставшейся группы и без /etc/default. Каждая проверка печатает OK или FAIL,
# любой FAIL — код выхода 1. Харнесс зовёт make test/deb (job deb в CI).
#
#   test/acceptance/deb-lifecycle.sh bookworm old.deb new.deb [версия-old версия-new]
#
# old и new — пакеты одной архитектуры (этой машины) с разными версиями,
# new — старше; версии — то, что печатает bsetup-pushd version. Контейнер
# временный, с --network none (NFR-28), и удаляется вместе с томами в любом
# исходе. Имя контейнера — ${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb.
set -euo pipefail

codename=${1:?кодовое имя: bookworm или trixie}
old=${2:?путь к .deb предыдущей версии}
new=${3:?путь к .deb новой версии}
old_version=${4:-}
new_version=${5:-}
case "$codename" in
  bookworm) debian=12 base=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858 ;;
  trixie) debian=13 base=debian:13@sha256:913f6706df59a68922d1dd08f78c2476560a8d367897200a6005b00e5f67c2d5 ;;
  *) echo "неизвестный дистрибутив: $codename" >&2; exit 2 ;;
esac
for f in "$old" "$new"; do
  [ -f "$f" ] || { echo "нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
image="bspush-systemd:debian$debian"
name="${BSPUSH_CI_PREFIX:-bspush-acceptance}-deb"
# Предел оценки systemd-analyze security: у юнита без песочницы — 8,3 EXPOSED.
exposure_max=${BSPUSH_EXPOSURE_MAX:-2.5}
key=acceptancekeyacceptancekey0123456789
failures=0

cleanup() { docker rm -fv "$name" >/dev/null 2>&1 || true; }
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

# quiet <описание> <команда…> — команда в контейнере успешна и не печатает
# предупреждений и ошибок: шум в выводе dpkg — то, что находили у purge.
quiet() {
  local what=$1 out noise; shift
  if out=$(docker exec "$name" sh -c "$*" 2>&1); then
    noise=$(printf '%s\n' "$out" | grep -Ei 'warning|error|failed|не удалось' || true)
    if [ -z "$noise" ]; then echo "OK   $what"; return; fi
    echo "FAIL $what — шум в выводе:"; printf '%s\n' "$noise"
  else
    echo "FAIL $what"; printf '%s\n' "$out" | tail -5
  fi
  failures=$((failures + 1))
}

# eventually <секунды> <команда…> — ждёт, пока команда в контейнере не станет
# успешной, вместо фиксированного sleep.
eventually() {
  local deadline=$((SECONDS + $1)); shift
  until docker exec "$name" sh -c "$*" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}

docker build -q -t "$image" --build-arg BASE="$base" -f "$here/systemd.Dockerfile" "$here" >/dev/null
cleanup
docker run -d --name "$name" --privileged --cgroupns=host --network none \
  -v /sys/fs/cgroup:/sys/fs/cgroup:rw "$image" >/dev/null
docker cp "$old" "$name:/old.deb"
docker cp "$new" "$name:/new.deb"
eventually 30 'systemctl is-system-running 2>/dev/null | grep -Eq "running|degraded"' || true
noninteractive='export DEBIAN_FRONTEND=noninteractive'

echo "== версии пакетов"
check "новая версия старше прежней (кандидат младше выпуска)" \
  'dpkg --compare-versions "$(dpkg-deb -f /old.deb Version)" lt "$(dpkg-deb -f /new.deb Version)"'

echo "== установка без сети"
check "dpkg -i проходит" "$noninteractive; dpkg -i /old.deb </dev/null"
check "группа и пользователь сервиса заведены" 'getent group bsetup-pushd && id bsetup-pushd'
check "каталог данных 0750 и принадлежит сервису" 'test "$(stat -c %a:%U:%G /var/lib/bsetup-pushd)" = 750:bsetup-pushd:bsetup-pushd'
check "каталог журналов 0750 и принадлежит сервису" 'test "$(stat -c %a:%U:%G /var/log/bsetup-pushd)" = 750:bsetup-pushd:bsetup-pushd'
check "конфигурации 0640 root:bsetup-pushd" \
  'test "$(stat -c %a:%U:%G /etc/bsetup-pushd/config.toml /etc/default/bsetup-pushd | sort -u)" = 640:root:bsetup-pushd'
check "лицензии на месте" 'test -s /usr/share/doc/bsetup-pushd/copyright && test -s /usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES'
check "сервис не включён и не запущен (ADR-0031)" '! systemctl is-enabled bsetup-pushd && ! systemctl is-active bsetup-pushd'
[ -z "$old_version" ] || check "bsetup-pushd version — $old_version" "test \"\$(bsetup-pushd version)\" = '$old_version'"

echo "== включение без ключа подписи"
run 'systemctl enable --now bsetup-pushd' >/dev/null 2>&1 || true
if eventually 60 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = failed'; then
  echo "OK   юнит останавливается в состоянии failed"
else
  echo "FAIL юнит останавливается в состоянии failed"
  failures=$((failures + 1))
fi
check "перезапуски упираются в StartLimitBurst" 'test "$(systemctl show -p NRestarts --value bsetup-pushd)" -le 5'
check "журнал называет причину — ключ подписи" 'journalctl -u bsetup-pushd --no-pager | grep -q "key"'

echo "== ключ задан, администратор правит conffile; песочница"
run 'systemctl stop bsetup-pushd; systemctl reset-failed bsetup-pushd'
run "echo BSPUSH_TENANT_DEFAULT_KEY=$key >> /etc/default/bsetup-pushd"
run 'echo "# правка администратора" >> /etc/bsetup-pushd/config.toml'
check "сервис стартует с ключом" 'systemctl start bsetup-pushd'
# Type=notify (ADR-0071): systemctl start возвращается, когда процесс
# обслуживает, — проба отвечает сразу, без повторов.
check "/healthz отвечает сразу за systemctl start" 'curl -sf -m 2 http://127.0.0.1:9090/healthz'
check "строки Status у готового сервиса нет" 'test -z "$(systemctl show -p StatusText --value bsetup-pushd)"'
check "/readyz: хранилище SQLite доступно из песочницы" 'curl -sf -m 2 --retry 20 --retry-delay 1 --retry-all-errors http://127.0.0.1:9090/readyz'
check "/metrics с коллектором процесса" 'curl -sf -m 2 http://127.0.0.1:9090/metrics | grep -q "^process_start_time_seconds "'
check "публикация на доверенный маршрут" \
  'curl -sf -m 2 -X POST --data-binary "{\"ok\":1}" "http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=0123456789abcdef0123456789abcdef"'
check "база — 0640 и принадлежит сервису (UMask=0027)" 'test "$(stat -c %a:%U /var/lib/bsetup-pushd/store.db)" = 640:bsetup-pushd'
score=$(run 'systemd-analyze security bsetup-pushd --no-pager' 2>/dev/null | sed -n 's/^→ Overall exposure level for bsetup-pushd.service: \([0-9.]*\).*/\1/p')
echo "     systemd-analyze security: ${score:-?}"
check "оценка systemd-analyze security не выше $exposure_max" "test -n '$score' && awk 'BEGIN { exit !($score <= $exposure_max) }'"
pid=$(run 'systemctl show -p MainPID --value bsetup-pushd')

echo "== перечитывание"
check "systemctl reload проходит, юнит снова active" 'systemctl reload bsetup-pushd && systemctl is-active bsetup-pushd'
if eventually 10 'journalctl -u bsetup-pushd --no-pager | grep -q "конфигурация перечитана"' &&
   eventually 10 'test "$(systemctl show -p ActiveState --value bsetup-pushd)" = active'; then
  echo "OK   процесс применил перечитывание, юнит вернулся из reloading"
else
  echo "FAIL процесс применил перечитывание, юнит вернулся из reloading"
  failures=$((failures + 1))
fi
check "перечитывание не перезапускало процесс" "test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" = \"$pid\""

echo "== апгрейд без tty, conffile в пакете не менялся"
check "dpkg -i новой версии без флагов проходит" "$noninteractive; dpkg -i /new.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "правка администратора в conffile сохранена" 'grep -q "правка администратора" /etc/bsetup-pushd/config.toml'
check "рядом нет config.toml.dpkg-dist — вопроса не было" '! test -e /etc/bsetup-pushd/config.toml.dpkg-dist'
check "сервис активен на новом бинаре" "systemctl is-active bsetup-pushd && test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" != \"$pid\""
[ -z "$new_version" ] || check "bsetup-pushd version — $new_version" "test \"\$(bsetup-pushd version)\" = '$new_version'"

echo "== апгрейд без tty, conffile изменился и в пакете"
# Пакет с изменённым conffile собирается тут же из нового: распаковать,
# дописать строку, поднять версию, запечатать — тем же dpkg-deb.
run 'rm -rf /x && dpkg-deb -R /new.deb /x && echo "# изменение в пакете" >> /x/etc/bsetup-pushd/config.toml &&
     sed -i "s/^Version: .*/&+conf/" /x/DEBIAN/control && dpkg-deb --build --root-owner-group /x /conf.deb >/dev/null'
check "без флагов dpkg отказывает на вопросе о conffile" "$noninteractive; ! dpkg -i /conf.deb </dev/null"
check "с --force-confdef --force-confold проходит" "$noninteractive; dpkg -i --force-confdef --force-confold /conf.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "правка администратора сохранена, файл пакета — рядом" \
  'grep -q "правка администратора" /etc/bsetup-pushd/config.toml && grep -q "изменение в пакете" /etc/bsetup-pushd/config.toml.dpkg-dist'
check "сервис активен" 'systemctl is-active bsetup-pushd'

echo "== остановка"
check "systemctl stop укладывается в TimeoutStopSec и завершается штатно" \
  'systemctl stop bsetup-pushd && test "$(systemctl show -p Result --value bsetup-pushd)" = success'
check "журнал заканчивается записью «остановка завершена»" 'journalctl -u bsetup-pushd --no-pager | grep -q "остановка завершена"'
run 'systemctl start bsetup-pushd'

echo "== удаление и повторная установка"
quiet "dpkg -r включённого сервиса проходит без предупреждений" 'dpkg -r bsetup-pushd </dev/null'
check "сервис остановлен и снят с автозапуска" '! systemctl is-active bsetup-pushd && ! test -e /etc/systemd/system/multi-user.target.wants/bsetup-pushd.service'
check "данные и конфигурация остались" 'test -f /var/lib/bsetup-pushd/store.db && test -f /etc/bsetup-pushd/config.toml'
# Повторно ставится тот же пакет, что сняли: его conffile совпадает с
# оставшимся, и вопроса нет.
check "повторная установка того же пакета проходит" "$noninteractive; dpkg -i /conf.deb </dev/null"
check "автозапуск после повторной установки не возвращается" '! systemctl is-enabled bsetup-pushd'

echo "== purge невключённого сервиса"
quiet "dpkg -P проходит без предупреждений" 'dpkg -P bsetup-pushd </dev/null'
check "данные, журналы и конфигурация удалены" '! test -e /var/lib/bsetup-pushd && ! test -e /var/log/bsetup-pushd && ! test -e /etc/bsetup-pushd'
check "учётная запись сохранена намеренно" 'id bsetup-pushd'

echo "== установка поверх оставшейся группы без пользователя"
run 'userdel bsetup-pushd 2>/dev/null; getent group bsetup-pushd >/dev/null || groupadd --system bsetup-pushd'
check "dpkg -i проходит" "$noninteractive; dpkg -i /old.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "пользователь заведён в оставшуюся группу" 'test "$(id -gn bsetup-pushd)" = bsetup-pushd'

echo "== конфигурации окружения нет"
# /etc/default юнит считает необязательным (EnvironmentFile=-), а удалённый
# администратором conffile dpkg при переустановке и апгрейде не
# восстанавливает: postinst обязан пройти и без него.
run 'rm -f /etc/default/bsetup-pushd'
check "переустановка после удалённого /etc/default проходит" "$noninteractive; dpkg -i /old.deb </dev/null"
check "пакет в состоянии ii" 'dpkg -l bsetup-pushd | grep -q "^ii"'
check "conffile остаётся удалённым — dpkg его не восстанавливает" '! test -e /etc/default/bsetup-pushd'
check "config.toml по-прежнему 0640 root:bsetup-pushd" 'test "$(stat -c %a:%U:%G /etc/bsetup-pushd/config.toml)" = 640:root:bsetup-pushd'
run 'dpkg -P bsetup-pushd </dev/null' >/dev/null 2>&1
check "чистая установка без /etc/default (--path-exclude) проходит" \
  "$noninteractive; dpkg -i --path-exclude=/etc/default/bsetup-pushd /new.deb </dev/null && dpkg -l bsetup-pushd | grep -q '^ii'"

echo "== итог $codename: $failures проверок не прошло"
[ "$failures" -eq 0 ]

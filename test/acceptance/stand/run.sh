#!/usr/bin/env bash
# run.sh — стенд приёмки релиз-кандидата (test/acceptance/CHECKLIST.md
# раздел Б): машина bitrix-env без живого портала. Его зовёт make
# test/acceptance (job acceptance в CI).
#
#   test/acceptance/stand/run.sh old.deb new.deb версия-old версия-new
#
# Пакеты — одной архитектуры (Docker этой машины) для Debian 12; new старше
# old, версии — то, что печатает bsetup-pushd version. Сценарий:
#
#   1. пакет old ставится в debian:12 под systemd без сети (установка
#      запускает сервис на паре пакета) и заводится по site/content/docs/deployment/migration.md:
#      ключ портала в tenants.d/default.toml, копия фрагмента bitrix-env в
#      conf.d с WS_HOST (адрес контейнера в сети стенда) вместо 127.0.0.1,
#      затем restart;
#   2. nginx роли push-server bitrix-env (фикстура test/nginx/bitrix-env*.conf)
#      с upstream'ами на hostname push-сервера, а не на 127.0.0.1;
#   3. векторы smoke.py и binary_mode.py стенда оригинала через nginx —
#      копии (vectors/, sha256 ниже), имена стенда те же;
#   4. обходы «..» к доверенной публикации, мобильные порты;
#   5. формы хита PHP (харнесс test/acceptance/bitrix php);
#   6. клиенты pull.js под непрерывными публикациями PHP-формой (bitrix
#      traffic), и под этим трафиком — systemctl reload без переподключений,
#      мягкая остановка и старт, затем апгрейд пакета до new: ни одно принятое
#      сообщение не потеряно, mid не идёт назад.
#
# Векторы: vectors/smoke.py sha256 9035f3a8…66b6cd, vectors/binary_mode.py
# f6eaf934…4d8b98 — копии скриптов стенда оригинала;
# binary_mode.py — дословная, в smoke.py правлен один вектор 1: маршрута
# /server-stat/ у bsetup-pushd нет, и он ждёт 404 роутера (ADR-0064).
#
# Проект compose — ${BSPUSH_CI_PREFIX:-bspush-acceptance}-stand; снимается с
# томами при любом исходе. Каждая проверка печатает OK или FAIL, любой FAIL —
# код выхода 1.
set -euo pipefail

old=${1:?путь к .deb предыдущей версии}
new=${2:?путь к .deb новой версии}
old_version=${3:?версия old}
new_version=${4:?версия new}
for f in "$old" "$new"; do
  [ -f "$f" ] || { echo "нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
project="${BSPUSH_CI_PREFIX:-bspush-acceptance}-stand"
base12=debian:12@sha256:2c037a04925515fdd6ea85ea14a682d0e79931f5e9f5d07b6dbfc6ba12f9e858
key=acceptance-stand-signature-key-0123456789
work=$(mktemp -d)
failures=0

compose() { docker compose -p "$project" -f "$here/compose.yaml" "$@"; }
down() { compose down -v --remove-orphans >/dev/null 2>&1 || true; }
cleanup() { down; rm -rf "$work"; }
trap cleanup EXIT

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }
on()   { local s=$1; shift; docker exec "$(compose ps -q "$s")" sh -c "$*"; }
check() { # check <описание> <сервис> <команда…>: OK, если команда в контейнере успешна
  local what=$1 svc=$2; shift 2
  if on "$svc" "$*" >/dev/null 2>&1; then ok "$what"; else fail "$what"; fi
}
eventually() { # eventually <секунды> <сервис> <команда…>
  local deadline=$((SECONDS + $1)) svc=$2; shift 2
  until on "$svc" "$*" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}

echo "== сборка: харнесс, образы стенда"
arch=$(docker version --format '{{.Server.Arch}}')
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -tags harness -trimpath -o "$work/bitrix" ./test/acceptance/bitrix)
docker build -q -t bspush-systemd:debian12 --build-arg BASE="$base12" -f "$here/../systemd.Dockerfile" "$here/.." >/dev/null
docker build -q -t bspush-stand-client:debian12 --build-arg BASE="$base12" -f "$here/client.Dockerfile" "$here" >/dev/null
down
compose up -d --quiet-pull >/dev/null
push=$(compose ps -q push) nginx=$(compose ps -q nginx) client=$(compose ps -q client)
docker cp "$old" "$push:/old.deb"
docker cp "$new" "$push:/new.deb"
eventually 60 push 'systemctl is-system-running 2>/dev/null | grep -Eq "running|degraded"' || true

echo "== замена по site/content/docs/deployment/migration.md: пакет, ключ портала, фрагмент bitrix-env с WS_HOST"
# Оригинала на стенде нет, порты 8010 и 9010 свободны, и установка запускает
# сервис сама (ADR-0073); на машине с оригиналом его останавливают до
# установки (site/content/docs/deployment/migration.md, шаг 1).
check "dpkg -i без сети" push "DEBIAN_FRONTEND=noninteractive dpkg -i /old.deb </dev/null"
check "сервис включён и запущен установкой (ADR-0073)" push 'systemctl is-enabled bsetup-pushd && systemctl is-active bsetup-pushd'
check "портал default создан установкой со случайным ключом" push \
  'grep -Eq "^key = \"[0-9a-f]{64}\"$" /etc/bsetup-pushd/tenants.d/default.toml'
ws_host=$(on push 'hostname -I' | awk '{print $1}')
case "$ws_host" in 127.*|"") fail "WS_HOST стенда — не loopback: «${ws_host}»" ;; *) ok "WS_HOST стенда — адрес сети стенда $ws_host" ;; esac
# §7, шаг 3: ключ портала (SECURITY_KEY оригинала) ставится в
# tenants.d/default.toml вместо созданного; копия образца фрагмента лежит в
# conf.d, в копии 127.0.0.1 слушателей заменён на WS_HOST и WS_HOST дописан в
# доверенные прокси.
on push "sed -i 's/^key = .*/key = \"$key\"/' /etc/bsetup-pushd/tenants.d/default.toml"
on push "sed -e 's/^address = \"127\\.0\\.0\\.1:/address = \"$ws_host:/' \
  -e 's|^trusted_proxies = \\[\"127\\.0\\.0\\.1/32\"\\]$|trusted_proxies = [\"127.0.0.1/32\", \"$ws_host/32\"]|' \
  /usr/share/bsetup-pushd/examples/conf.d/bitrix-env.toml > /etc/bsetup-pushd/conf.d/bitrix-env.toml"
check "копия фрагмента: восемь слушателей на WS_HOST, WS_HOST — доверенный прокси" push \
  "test \"\$(grep -c '^address = \"$ws_host:' /etc/bsetup-pushd/conf.d/bitrix-env.toml)\" = 8 &&
   grep -qF '\"$ws_host/32\"' /etc/bsetup-pushd/conf.d/bitrix-env.toml"
# Проверка без запуска (§7) — командой документа, с окружением и
# пользователем юнита; /etc/default/bsetup-pushd на стенде нет, и «-» в
# EnvironmentFile= обязателен.
check "config с окружением и пользователем юнита (systemd-run -p User= -p EnvironmentFile=-): восемь слушателей на WS_HOST" push \
  "systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml | grep -c '^listener\[[0-7]\]: $ws_host:' | grep -qx 8"
check "systemctl restart" push 'systemctl restart bsetup-pushd'
if eventually 30 push 'curl -sf -m 2 http://127.0.0.1:9090/readyz'; then ok "/readyz — хранилище SQLite доступно"; else fail "/readyz"; fi
for port in 8010 8011 8012 8013 8014 8015 9010 9011; do
  check "слушатель $ws_host:$port отвечает из сети стенда" client "curl -s -o /dev/null -m 2 http://push.bitrix.test:$port/"
done
check "на 127.0.0.1:8010 слушателя нет — он на WS_HOST" push '! curl -s -o /dev/null -m 2 http://127.0.0.1:8010/'
check "bsetup-pushd version — $old_version" push "test \"\$(bsetup-pushd version)\" = '$old_version'"
# §7, шаг 5: /readyz уже проверен выше; запись «процесс запущен» — одна на
# процесс, а не на слушатель, и несёт версию. Реестр процессов пакета — в
# памяти процесса, и inspect -processes со стороны его не видит. Запись
# пишется следом за подъёмом слушателей и до journald доходит не мгновенно —
# отсюда eventually.
# В журнале два процесса: запущенный установкой и после restart. Записи
# считаются у нынешнего, потому что journald метит их его PID.
started="journalctl -u bsetup-pushd -o cat --no-pager | grep '^{' | grep '\"msg\":\"процесс запущен\"'"
current="journalctl -u bsetup-pushd _PID=\$(systemctl show -p MainPID --value bsetup-pushd) -o cat --no-pager | grep '^{' |
  grep '\"msg\":\"процесс запущен\"'"
if eventually 10 push "test \"\$($current | wc -l)\" -eq 1 && $current | grep -qF '\"version\":\"$old_version\"'"; then
  ok "в журнале одна запись «процесс запущен» (§7, шаг 5), версия $old_version"
else
  fail "запись «процесс запущен» (§7, шаг 5): не одна или не с версией $old_version"
fi

echo "== nginx роли push-server bitrix-env, upstream — hostname push-сервера"
sed -E 's/^( +server )127\.0\.0\.1:([0-9]+);$/\1push.bitrix.test:\2;/' "$root/test/nginx/bitrix-env.conf" > "$work/bitrix-env.conf"
[ "$(grep -c 'server push.bitrix.test:' "$work/bitrix-env.conf")" = 8 ] && ! grep -q 'server 127\.0\.0\.1:' "$work/bitrix-env.conf" &&
  ok "восемь upstream-серверов — push.bitrix.test, loopback не осталось" || fail "подстановка upstream'ов фикстуры"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=portal.bitrix.test \
  -keyout "$work/tls.key" -out "$work/tls.crt" >/dev/null 2>&1
on nginx 'mkdir -p /etc/nginx/bx/conf /etc/nginx/tls'
docker cp "$here/nginx.conf" "$nginx:/etc/nginx/nginx.conf"
docker cp "$work/bitrix-env.conf" "$nginx:/etc/nginx/bitrix-env.conf"
docker cp "$root/test/nginx/bitrix-env-im_subscrider.conf" "$nginx:/etc/nginx/bx/conf/im_subscrider.conf"
docker cp "$work/tls.crt" "$nginx:/etc/nginx/tls/portal.example.com.crt"
docker cp "$work/tls.key" "$nginx:/etc/nginx/tls/portal.example.com.key"
check "push.bitrix.test разрешается в nginx не в loopback" nginx "getent hosts push.bitrix.test | grep -q '^$ws_host '"
check "nginx -t" nginx 'nginx -t'
on nginx 'nginx'

echo "== клиент стенда: векторы оригинала, обходы, мобильные порты"
docker cp "$work/bitrix" "$client:/opt/bitrix"
docker cp "$here/vectors" "$client:/x"
on client "mkdir -p /cfg && printf '{\"security\":{\"key\":\"%s\"}}' '$key' > /cfg/sub-8010.json"
source "$here/checks.sh"
vectors
bypass
mobile

echo "== формы хита PHP: [100+50], [60+60], текстовый путь, channelStats"
if on client "/opt/bitrix php -key $key"; then ok "формы хита PHP доставлены каждому получателю"; else fail "формы хита PHP"; fi

echo "== трафик pull.js и PHP: перечитывание, мягкая остановка и апгрейд пакета под ним"
traffic
check "последняя запись «процесс запущен» в журнале — версия $new_version" push \
  "$started | tail -1 | grep -qF '\"version\":\"$new_version\"'"
check "в журнале сервиса нет записей уровня ERROR" push \
  "! journalctl -u bsetup-pushd -o cat --no-pager | grep -q '\"level\":\"ERROR\"'"

echo "== итог стенда: $failures проверок не прошло"
[ "$failures" -eq 0 ]

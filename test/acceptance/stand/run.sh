#!/usr/bin/env bash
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
source "$root/scripts/dev-docker.sh"
prefix=$(dev_docker_name "${BSPUSH_CI_PREFIX:-bspush-acceptance}")
project="$prefix-stand"
export BSPUSH_STAND_SYSTEMD_IMAGE="bspush-systemd:$project-debian12"
export BSPUSH_STAND_CLIENT_IMAGE="bspush-stand-client:$project-debian12"
base12=debian:12@sha256:b67460dbc208490b4a9bc304fbf64bdbba683ac535343686e2fe5639eeffd9e6
key=acceptance-stand-signature-key-0123456789
work=$(mktemp -d)
failures=0
compose_started=0
systemd_attempted=0
client_attempted=0

compose() { docker compose -p "$project" -f "$here/compose.yaml" "$@"; }
cleanup() {
  local status=0
  if [ "$compose_started" -eq 1 ]; then
    dev_docker_down "$project" compose || status=1
  fi
  if [ "$systemd_attempted" -eq 1 ]; then
    dev_docker_rm_image "$BSPUSH_STAND_SYSTEMD_IMAGE" || status=1
  fi
  if [ "$client_attempted" -eq 1 ]; then
    dev_docker_rm_image "$BSPUSH_STAND_CLIENT_IMAGE" || status=1
  fi
  rm -rf "$work" || status=1
  return "$status"
}
dev_docker_trap cleanup

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }
on()   { local s=$1; shift; docker exec "$(compose ps -q "$s")" sh -c "$*"; }
check() {
  local what=$1 svc=$2; shift 2
  if on "$svc" "$*" >/dev/null 2>&1; then ok "$what"; else fail "$what"; fi
}
eventually() {
  local deadline=$((SECONDS + $1)) svc=$2; shift 2
  until on "$svc" "$*" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}

echo "== сборка: харнесс, образы стенда"
arch=$(docker version --format '{{.Server.Arch}}')
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -tags harness -trimpath -o "$work/bitrix" ./test/acceptance/bitrix)
dev_docker_require_new_image "$BSPUSH_STAND_SYSTEMD_IMAGE"
dev_docker_require_new_image "$BSPUSH_STAND_CLIENT_IMAGE"
systemd_attempted=1
docker build -q -t "$BSPUSH_STAND_SYSTEMD_IMAGE" --build-arg BASE="$base12" \
  -f "$here/../systemd.Dockerfile" "$here/.." >/dev/null
client_attempted=1
docker build -q -t "$BSPUSH_STAND_CLIENT_IMAGE" --build-arg BASE="$base12" \
  -f "$here/client.Dockerfile" "$here" >/dev/null
dev_docker_defer_signals
compose_started=1
up_status=0
compose up -d --quiet-pull >/dev/null || up_status=$?
dev_docker_resume_signals
[ "$up_status" -eq 0 ] || exit "$up_status"
push=$(compose ps -q push) nginx=$(compose ps -q nginx) client=$(compose ps -q client)
docker cp "$old" "$push:/old.deb"
docker cp "$new" "$push:/new.deb"
eventually 60 push 'systemctl is-system-running 2>/dev/null | grep -Eq "running|degraded"' || true

echo "== замена по site/content/docs/deployment/migration.md: пакет, ключ портала, фрагмент bitrix-env с WS_HOST"
check "dpkg -i без сети" push "DEBIAN_FRONTEND=noninteractive dpkg -i /old.deb </dev/null"
check "сервис включён и запущен установкой (ADR-0073)" push 'systemctl is-enabled bsetup-pushd && systemctl is-active bsetup-pushd'
check "портал default создан установкой со случайным ключом" push \
  'grep -Eq "^key = \"[0-9a-f]{64}\"$" /etc/bsetup-pushd/tenants.d/default.toml'
ws_host=$(on push 'hostname -I' | awk '{print $1}')
case "$ws_host" in 127.*|"") fail "WS_HOST стенда — не loopback: «${ws_host}»" ;; *) ok "WS_HOST стенда — адрес сети стенда $ws_host" ;; esac
on push "sed -i 's/^key = .*/key = \"$key\"/' /etc/bsetup-pushd/tenants.d/default.toml"
on push "sed -e 's/^address = \"127\\.0\\.0\\.1:/address = \"$ws_host:/' \
  -e 's|^trusted_proxies = \\[\"127\\.0\\.0\\.1/32\"\\]$|trusted_proxies = [\"127.0.0.1/32\", \"$ws_host/32\"]|' \
  /usr/share/bsetup-pushd/examples/conf.d/bitrix-env.toml > /etc/bsetup-pushd/conf.d/bitrix-env.toml"
check "копия фрагмента: восемь слушателей на WS_HOST, WS_HOST — доверенный прокси" push \
  "test \"\$(grep -c '^address = \"$ws_host:' /etc/bsetup-pushd/conf.d/bitrix-env.toml)\" = 8 &&
   grep -qF '\"$ws_host/32\"' /etc/bsetup-pushd/conf.d/bitrix-env.toml"
check "config с окружением и пользователем юнита (systemd-run -p User= -p EnvironmentFile=-): восемь слушателей на WS_HOST" push \
  "systemd-run --pipe --wait --quiet --collect -p User=bsetup-pushd -p EnvironmentFile=-/etc/default/bsetup-pushd bsetup-pushd config -config /etc/bsetup-pushd/config.toml | grep -c '^listener\[[0-7]\]: $ws_host:' | grep -qx 8"
check "systemctl restart" push 'systemctl restart bsetup-pushd'
if eventually 30 push 'curl -sf -m 2 http://127.0.0.1:9090/readyz'; then ok "/readyz — хранилище SQLite доступно"; else fail "/readyz"; fi
for port in 8010 8011 8012 8013 8014 8015 9010 9011; do
  check "слушатель $ws_host:$port отвечает из сети стенда" client "curl -s -o /dev/null -m 2 http://push.bitrix.test:$port/"
done
check "на 127.0.0.1:8010 слушателя нет — он на WS_HOST" push '! curl -s -o /dev/null -m 2 http://127.0.0.1:8010/'
check "bsetup-pushd version — $old_version" push "test \"\$(bsetup-pushd version)\" = '$old_version'"
# Фильтр PID исключает процесс установки, предшествующий restart.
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

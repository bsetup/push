#!/usr/bin/env bash
# image.sh — проверка собранного образа bsetup-pushd (make test/image, job
# image в CI): версия, метки, пользователь, сигнал остановки, лицензии,
# раскладка conf.d и tenants.d, пробы работающего контейнера, публикация
# снаружи контейнера и мягкая остановка.
#
#   test/acceptance/image.sh bsetup-pushd:local 1.0.0-rc.1
#
# Контейнеры временные — ${BSPUSH_CI_PREFIX:-bspush-acceptance}-image*, порты —
# только на 127.0.0.1 хоста со случайным номером; удаляются вместе с томами в
# любом исходе. Каждая проверка печатает OK или FAIL, любой FAIL — код 1.
set -euo pipefail

image=${1:?образ}
version=${2:?ожидаемая версия}
prefix="${BSPUSH_CI_PREFIX:-bspush-acceptance}-image"
key=imagekeyimagekeyimagekey0123456789
work=$(mktemp -d)
failures=0

cleanup() {
  docker rm -fv "$prefix" "$prefix-files" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }
expect() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: «$2», ожидалось «$3»"; fi; }

echo "== образ $image"
expect "bsetup-pushd version" "$(docker run --rm --network none --name "$prefix" "$image" version)" "$version"
expect "метка версии" "$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.version"}}' "$image")" "$version"
revision=$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image")
if [[ $revision =~ ^[0-9a-f]{40}$ ]]; then ok "метка коммита: $revision"; else fail "метка коммита: «${revision}»"; fi
expect "пользователь" "$(docker image inspect -f '{{.Config.User}}' "$image")" "65532"
expect "сигнал остановки" "$(docker image inspect -f '{{.Config.StopSignal}}' "$image")" "SIGTERM"
expect "томов не объявлено" "$(docker image inspect -f '{{len .Config.Volumes}}' "$image")" "0"

docker create --name "$prefix-files" "$image" >/dev/null
for f in LICENSE THIRD_PARTY_LICENSES; do
  if docker cp "$prefix-files:/usr/share/doc/bsetup-pushd/$f" "$work/$f" >/dev/null 2>&1 && [ -s "$work/$f" ]; then
    ok "лицензия $f в образе"
  else
    fail "лицензия $f в образе"
  fi
done
# Раскладка пакета: пустой conf.d и портал default без ключа в tenants.d —
# ключ задаёт переменная BSPUSH_TENANT_DEFAULT_KEY или …_KEY_FILE.
if docker cp "$prefix-files:/etc/bsetup-pushd/conf.d" "$work/conf.d" >/dev/null 2>&1 && [ -z "$(ls -A "$work/conf.d")" ]; then
  ok "пустой /etc/bsetup-pushd/conf.d в образе"
else
  fail "пустой /etc/bsetup-pushd/conf.d в образе"
fi
if docker cp "$prefix-files:/etc/bsetup-pushd/tenants.d/default.toml" "$work/default.toml" >/dev/null 2>&1 &&
   grep -qx 'id = "default"' "$work/default.toml" && grep -qx 'key = ""' "$work/default.toml"; then
  ok "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
else
  fail "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
fi
docker rm -fv "$prefix-files" >/dev/null

echo "== смонтированный конфиг образ не трогает"
# cluster.toml — pub на 10.0.1.10:9000 вторым слушателем. Переменная
# адреса слушателя по индексу передвинула бы его на 9010; config печатает
# разрешившиеся адреса без сети и без биндинга. Файлы приезжают docker cp,
# а не монтированием: временный каталог macOS в Docker не проброшен. Ключей
# арендаторов в пресете нет: их, как и пользователя, передают переменные
# BSPUSH_TENANT_<ID>_KEY (docs/configuration.md §3).
here=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$work/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -keyout "$work/tls/privkey.pem" -out "$work/tls/fullchain.pem" >/dev/null 2>&1
chmod 0644 "$work/tls/privkey.pem"
docker create --name "$prefix-files" --network none \
  -e BSPUSH_TENANT_PORTAL_A_KEY="$key-a" -e BSPUSH_TENANT_PORTAL_B_KEY="$key-b" \
  "$image" config -config /etc/bsetup-pushd/config.toml >/dev/null
docker cp "$here/configs/cluster.toml" "$prefix-files:/etc/bsetup-pushd/config.toml" >/dev/null
docker cp "$work/tls" "$prefix-files:/etc/bsetup-pushd/tls" >/dev/null
resolved=$(docker start -a "$prefix-files" 2>&1 || true)
docker rm -fv "$prefix-files" >/dev/null
if grep -q '^listener\[1\]: 10.0.1.10:9000 — pub, rest$' <<<"$resolved"; then
  ok "pub смонтированного cluster.toml остался на 10.0.1.10:9000"
else
  fail "pub смонтированного cluster.toml переехал:"; printf '%s\n' "$resolved"
fi
if grep -q '^observability: 0.0.0.0:9090$' <<<"$resolved"; then ok "служебный адрес образа — 0.0.0.0:9090"; else fail "служебный адрес образа"; fi

echo "== работающий контейнер"
docker run -d --name "$prefix" -e BSPUSH_TENANT_DEFAULT_KEY="$key" \
  -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null
port() { docker port "$prefix" "$1/tcp" | head -1; }
obs=$(port 9090) pub=$(port 9010) sub=$(port 8080)
probe() { curl -sf -m 2 --retry 20 --retry-delay 1 --retry-all-errors "$@" >/dev/null; }
# attempt <описание> <команда…> — OK, если команда на хосте успешна.
attempt() { local what=$1; shift; if "$@"; then ok "$what"; else fail "$what"; fi; }
attempt "/healthz снаружи контейнера" probe "http://$obs/healthz"
attempt "/readyz: SQLite в каталоге образа пишется" probe "http://$obs/readyz"
attempt "публикация снаружи контейнера на 9010" \
  probe -X POST --data-binary '{"ok":1}' "http://$pub/bitrix/pub/?CHANNEL_ID=0123456789abcdef0123456789abcdef"
code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' "http://$sub/bitrix/pub/" || true)
expect "публикации нет на порту подписки" "$code" "404"

echo "== мягкая остановка"
start=$SECONDS
docker stop -t 45 "$prefix" >/dev/null
expect "код выхода после SIGTERM" "$(docker inspect -f '{{.State.ExitCode}}' "$prefix")" "0"
took=$((SECONDS - start))
if [ "$took" -lt 45 ]; then ok "остановка за $took с, до срока"; else fail "остановка упёрлась в срок"; fi
if docker logs "$prefix" 2>&1 | grep -q "остановка завершена"; then ok "журнал: «остановка завершена»"; else fail "журнал: «остановка завершена»"; fi

echo "== итог: $failures проверок не прошло"
[ "$failures" -eq 0 ]

#!/usr/bin/env bash
# image.sh — проверка собранного образа bsetup-pushd (make test/image, job
# image в CI): версия, метки, пользователь, сигнал остановки, лицензии, пробы
# работающего контейнера, публикация снаружи контейнера и мягкая остановка.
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
docker rm -fv "$prefix-files" >/dev/null

echo "== работающий контейнер"
docker run -d --name "$prefix" -e BSPUSH_SECURITY_KEY="$key" \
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

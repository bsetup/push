#!/usr/bin/env bash
# buslag.sh — задержка межинстансной шины (site/content/docs/deployment/capacity.md): два
# инстанса cluster на общем Redis и харнесс test/stress/buslag в контейнерах
# одной сети Linux Docker этой машины (на macOS это виртуальная машина Docker
# Desktop). Издатели шлют на первый инстанс как можно быстрее, подписчики
# WebSocket одного канала стоят на обоих; харнесс печатает темп публикации,
# сколько получил каждый подписчик и задержку второго инстанса относительно
# первого. Каждый прогон — на свежих процессах и пустом Redis.
#
#   test/bench/buslag.sh                    # бинарь — из рабочего дерева
#   BSPUSH_BENCH_BINARY=dist/bsetup-pushd-linux-arm64 test/bench/buslag.sh
#   BSPUSH_BUSLAG_RUNS="8x3000 16x4000" test/bench/buslag.sh   # издатели x сообщений
#
# Контейнеры ${BSPUSH_CI_PREFIX:-bspush-buslag}-{a,b,load,redis} и сеть
# ${…}-net удаляются при любом исходе, тома — вместе с контейнерами (-v).
# Прогон, в котором второй инстанс получил не всё, — FAIL и ненулевой код в
# конце.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
prefix=${BSPUSH_CI_PREFIX:-bspush-buslag}
net=$prefix-net srva=$prefix-a srvb=$prefix-b load=$prefix-load redis=$prefix-redis
base=${BSPUSH_BENCH_IMAGE:-alpine:3}
key=buslag-signature-key-0123456789abcdef
runs=${BSPUSH_BUSLAG_RUNS:-"8x3000 8x3000 8x3000 16x4000 16x4000 16x4000"}
work=$(mktemp -d)
failures=0

fail() { echo "FAIL $*"; failures=$((failures + 1)); }

down() {
  docker rm -fv "$srva" "$srvb" "$load" "$redis" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
}
cleanup() { down; rm -rf "$work"; }
trap cleanup EXIT

arch=$(docker version --format '{{.Server.Arch}}')
build() { (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath "$@"); }
if [ -n "${BSPUSH_BENCH_BINARY:-}" ]; then cp "$BSPUSH_BENCH_BINARY" "$work/bsetup-pushd"; else build -o "$work/bsetup-pushd" ./cmd/bsetup-pushd; fi
build -tags harness -o "$work/buslag" ./test/stress/buslag

echo "== платформа: $(docker info --format 'Linux {{.KernelVersion}} {{.Architecture}}, {{.NCPU}} CPU, память {{.MemTotal}} байт, {{.OperatingSystem}}')"
echo "== сервер: $(docker run --rm -i --network none "$base" sh -c 'cat > /b && chmod +x /b && /b version' < "$work/bsetup-pushd")"
down
docker network create "$net" >/dev/null
docker run -d --name "$redis" --network "$net" redis:7@sha256:44960b3100c48159a66d28c18b0588c193492e25f7551d60e51dd464fc3eca5b redis-server --save '' --appendonly no >/dev/null
docker run -d --name "$load" --network "$net" "$base" sleep 1000000 >/dev/null
docker cp "$work/buslag" "$load:/opt/buslag"

cat > "$work/push.toml" <<EOF
[server]
mode = "cluster"
[[listener]]
address = "0.0.0.0:8080"
routes = ["sub", "pub"]
[[tenant]]
id = "default"
key = "$key"
[store]
driver = "redis"
dsn = "redis://$redis:6379/0"
[bus]
driver = "redis"
dsn = "redis://$redis:6379/0"
[presence]
driver = "redis"
dsn = "redis://$redis:6379/1"
[log]
level = "warn"
format = "json"
[observability]
address = "0.0.0.0:9090"
EOF

# server <контейнер> — свежий процесс cluster на общем Redis.
server() {
  docker rm -fv "$1" >/dev/null 2>&1 || true
  docker create --name "$1" --network "$net" "$base" /opt/bsetup-pushd serve -config /opt/push.toml >/dev/null
  docker cp "$work/bsetup-pushd" "$1:/opt/bsetup-pushd"
  docker cp "$work/push.toml" "$1:/opt/push.toml"
  docker start "$1" >/dev/null
  for _ in $(seq 1 100); do
    docker exec "$load" wget -q -O /dev/null "http://$1:9090/readyz" 2>/dev/null && return
    sleep 0.2
  done
  echo "сервер $1 не поднялся:"; docker logs "$1" | tail -20; exit 1
}

for run in $runs; do
  pubs=${run%x*} per=${run#*x}
  docker exec "$redis" redis-cli flushall >/dev/null
  server "$srva"
  server "$srvb"
  echo "== издателей $pubs по $per сообщений"
  code=0
  docker exec "$load" /opt/buslag -pub "http://$srva:8080" -sub "http://$srvb:8080" -key "$key" \
    -pubs "$pubs" -per "$per" 2>&1 | sed 's/^/  /' || code=$?
  [ "$code" -eq 0 ] || fail "прогон $run: второй инстанс получил не всё (код $code)"
done

echo "== итог: отказов $failures"
[ "$failures" -eq 0 ]

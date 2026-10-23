#!/usr/bin/env bash
# linux.sh — Linux-замеры приёмки выпуска (шаг 27, test/acceptance/CHECKLIST.md
# раздел В; NFR-23, аудит П7-01, П7-03): живой bsetup-pushd и нагрузка — в
# контейнерах одной сети на Linux Docker этой машины (на macOS — виртуальная
# машина Docker Desktop). Цена соединения — по метрикам самого сервера
# (test/bench/conns), доставка — test/bench/publish.
#
#   test/bench/linux.sh                     # бинарь сервера — из рабочего дерева
#   BSPUSH_BENCH_BINARY=dist/bsetup-pushd-linux-arm64 test/bench/linux.sh
#   BSPUSH_BENCH_SCALE="20000 40000" test/bench/linux.sh   # ряд линейности ws
#
# Контейнеры ${BSPUSH_CI_PREFIX:-bspush-bench}-{server,load,redis} и сеть
# ${…}-net удаляются при любом исходе. Сервер — с --ulimit nofile, нагрузка —
# ещё и с диапазоном эфемерных портов 1024–65535. Каждый сценарий — на
# свежем процессе сервера: память предыдущего не путает замер. Отказ сценария
# (`make test/load`, доставка без числа) — FAIL и ненулевой код в конце.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
prefix=${BSPUSH_CI_PREFIX:-bspush-bench}
net=$prefix-net srv=$prefix-server load=$prefix-load redis=$prefix-redis
base=${BSPUSH_BENCH_IMAGE:-alpine:3}
key=bench-signature-key-0123456789abcdef
n=${BSPUSH_BENCH_CONNS:-10000}
work=$(mktemp -d)
failures=0

# fail — отказ замера: печатается сразу, а итог — ненулевой код в конце, чтобы
# остальные сценарии всё же отработали.
fail() { echo "FAIL $*"; failures=$((failures + 1)); }

down() {
  docker rm -fv "$srv" "$load" "$redis" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null 2>&1 || true
}
cleanup() { down; rm -rf "$work"; }
trap cleanup EXIT

arch=$(docker version --format '{{.Server.Arch}}')
build() { (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath "$@"); }
if [ -n "${BSPUSH_BENCH_BINARY:-}" ]; then cp "$BSPUSH_BENCH_BINARY" "$work/bsetup-pushd"; else build -o "$work/bsetup-pushd" ./cmd/bsetup-pushd; fi
build -tags harness -o "$work/conns" ./test/bench/conns
build -tags harness -o "$work/publish" ./test/bench/publish
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -tags load -o "$work/transport.test" ./internal/transport)

echo "== платформа: $(docker info --format 'Linux {{.KernelVersion}} {{.Architecture}}, {{.NCPU}} CPU, память {{.MemTotal}} байт, {{.OperatingSystem}}')"
echo "== сервер: $(docker run --rm -i --network none "$base" sh -c 'cat > /b && chmod +x /b && /b version' < "$work/bsetup-pushd")"
down
docker network create "$net" >/dev/null
docker run -d --name "$load" --network "$net" --ulimit nofile=1048576:1048576 \
  --sysctl net.ipv4.ip_local_port_range="1024 65535" "$base" sleep 1000000 >/dev/null
for f in conns publish transport.test; do docker cp "$work/$f" "$load:/opt/$f"; done

# server <хранилище> [dsn] — свежий процесс: standalone, sub на 8080, pub на
# 9010, sub и pub вместе на 8081 (test/bench/publish ходит на один адрес),
# метрики на 9090 — всё открыто сети замера; журнал — warn.
server() {
  local driver=$1 dsn=${2:-/data/store.db}
  docker rm -fv "$srv" >/dev/null 2>&1 || true
  cat > "$work/push.toml" <<EOF
[server]
mode = "standalone"
[[listener]]
address = "0.0.0.0:8080"
routes = ["sub"]
[[listener]]
address = "0.0.0.0:9010"
routes = ["pub", "rest", "stat"]
[[listener]]
address = "0.0.0.0:8081"
routes = ["sub", "pub"]
[security]
key = "$key"
[store]
driver = "$driver"
dsn = "$dsn"
[log]
level = "warn"
format = "json"
[observability]
address = "0.0.0.0:9090"
EOF
  docker create --name "$srv" --network "$net" --ulimit nofile=1048576:1048576 "$base" \
    sh -c 'mkdir -p /data && exec /opt/bsetup-pushd serve -config /opt/push.toml' >/dev/null
  docker cp "$work/bsetup-pushd" "$srv:/opt/bsetup-pushd"
  docker cp "$work/push.toml" "$srv:/opt/push.toml"
  docker start "$srv" >/dev/null
  for _ in $(seq 1 100); do
    docker exec "$load" wget -q -O /dev/null "http://$srv:9090/readyz" 2>/dev/null && return
    sleep 0.2
  done
  echo "сервер не поднялся:"; docker logs "$srv" | tail -20; exit 1
}

conns() { docker exec "$load" /opt/conns -sub "http://$srv:8080" -pub "http://$srv:9010" -metrics "http://$srv:9090/metrics" -key "$key" "$@"; }

echo "== простаивающие соединения"
server sqlite; conns -scenario ws -n "$n"
server sqlite; conns -scenario lp -n "$n"
for big in ${BSPUSH_BENCH_SCALE:-}; do server sqlite; conns -scenario ws -n "$big" -parallel 128; done

echo "== рассылка одному каналу"
server sqlite; conns -scenario broadcast -n "$n" -rounds 5

echo "== медленные клиенты"
server sqlite; conns -scenario slow -slow 1000 -burst 200 -burst-size 16384

echo "== волна переподключений с докачкой"
server sqlite; conns -scenario wave -n "$n" -parallel 256 -messages 100 -body 1024
server sqlite; conns -scenario wave -n "$n" -parallel 256 -messages 100 -body 1024 -read=false

echo "== доставка: test/bench/publish -c 50 -d 10s, медиана пяти"
docker run -d --name "$redis" --network "$net" redis:7@sha256:44960b3100c48159a66d28c18b0588c193492e25f7551d60e51dd464fc3eca5b redis-server --save '' --appendonly no >/dev/null
for store in sqlite redis; do
  rates=()
  for _ in 1 2 3 4 5; do
    if [ "$store" = redis ]; then
      docker exec "$redis" redis-cli flushall >/dev/null
      server redis "redis://$redis:6379/0"
    else
      server sqlite
    fi
    code=0
    out=$(docker exec "$load" /opt/publish -base "http://$srv:8081" -key "$key" -c 50 -d 10s 2>&1) || code=$?
    rate=$(sed -n 's/.*доставлено подписчикам .* = \([0-9]*\)\/с$/\1/p' <<<"$out" | tail -1)
    printf '%s\n' "$out" | tail -1 | sed 's/^/  /'
    # Не измерено — не ноль: пустое значение в медиане выдало бы отказ за замер.
    if [ "$code" -ne 0 ] || [ -z "$rate" ]; then
      fail "доставка на $store не измерена (код $code): $(tail -1 <<<"$out")"
      continue
    fi
    rates+=("$rate")
  done
  echo "  $store: ${rates[*]:-нет замеров} — медиана $(printf '%s\n' "${rates[@]:-}" | sort -n | sed -n "$(( (${#rates[@]} + 1) / 2 ))p")"
done

echo "== make test/load на Linux: NFR-23 и медленные клиенты в одном процессе"
code=0
out=$(docker exec -e BSPUSH_LOAD_CONNS="$n" "$load" /opt/transport.test -test.run 'TestWebSocketHoldsManyConnections|TestSlowClientsKeepMemoryBounded' -test.v -test.timeout 30m 2>&1) || code=$?
grep -E '^(=== RUN|--- |PASS|FAIL|ok)|соединений|куча|память|медлен|пик' <<<"$out" || true
if [ "$code" -ne 0 ] || grep -q -- '--- FAIL' <<<"$out"; then fail "make test/load на Linux: код $code"; fi

echo "== итог: отказов $failures"
[ "$failures" -eq 0 ]

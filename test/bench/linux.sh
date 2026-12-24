#!/usr/bin/env bash
# Каждый сценарий использует свежий процесс, чтобы память предыдущего не искажала замер.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
prefix=$(dev_docker_name "${BSPUSH_CI_PREFIX:-bspush-bench}")
net=$prefix-net srv=$prefix-server load=$prefix-load redis=$prefix-redis
net_id= srv_id= load_id= redis_id=
base=${BSPUSH_BENCH_IMAGE:-alpine:3}
key=bench-signature-key-0123456789abcdef
n=${BSPUSH_BENCH_CONNS:-10000}
work=$(mktemp -d)
failures=0

fail() { echo "FAIL $*"; failures=$((failures + 1)); }

cleanup() {
  local status=0
  dev_docker_rm "$srv_id" "$load_id" "$redis_id" || status=1
  dev_docker_rm_network "$net_id" || status=1
  rm -rf "$work" || status=1
  return "$status"
}
dev_docker_trap cleanup

arch=$(docker version --format '{{.Server.Arch}}')
build() { (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath "$@"); }
if [ -n "${BSPUSH_BENCH_BINARY:-}" ]; then cp "$BSPUSH_BENCH_BINARY" "$work/bsetup-pushd"; else build -o "$work/bsetup-pushd" ./cmd/bsetup-pushd; fi
build -tags harness -o "$work/conns" ./test/bench/conns
build -tags harness -o "$work/publish" ./test/bench/publish
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -tags load -o "$work/transport.test" ./internal/transport)

echo "== платформа: $(docker info --format 'Linux {{.KernelVersion}} {{.Architecture}}, {{.NCPU}} CPU, память {{.MemTotal}} байт, {{.OperatingSystem}}')"
echo "== сервер: $(docker run --rm -i --network none "$base" sh -c 'cat > /b && chmod +x /b && /b version' < "$work/bsetup-pushd")"
dev_docker_create net_id network create "$net"
dev_docker_create load_id create --name "$load" --network "$net" --ulimit nofile=1048576:1048576 \
  --sysctl net.ipv4.ip_local_port_range="1024 65535" "$base" sleep 1000000
docker start "$load_id" >/dev/null
for f in conns publish transport.test; do docker cp "$work/$f" "$load_id:/opt/$f"; done

# test/bench/publish требует sub и pub на одном адресе.
server() {
  local driver=$1 dsn=${2:-/data/store.db}
  dev_docker_remove srv_id "$srv_id"
  cat > "$work/push.toml" <<EOF
[server]
mode = "standalone"
[[listener]]
address = "0.0.0.0:8080"
routes = ["sub"]
[[listener]]
address = "0.0.0.0:9010"
routes = ["pub", "rest"]
[[listener]]
address = "0.0.0.0:8081"
routes = ["sub", "pub"]
[[tenant]]
id = "default"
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
  dev_docker_create srv_id create --name "$srv" --network "$net" --ulimit nofile=1048576:1048576 "$base" \
    sh -c 'mkdir -p /data && exec /opt/bsetup-pushd serve -config /opt/push.toml'
  docker cp "$work/bsetup-pushd" "$srv_id:/opt/bsetup-pushd"
  docker cp "$work/push.toml" "$srv_id:/opt/push.toml"
  docker start "$srv_id" >/dev/null
  for _ in $(seq 1 100); do
    docker exec "$load_id" wget -q -O /dev/null "http://$srv:9090/readyz" 2>/dev/null && return
    sleep 0.2
  done
  echo "сервер не поднялся:"; docker logs "$srv_id" | tail -20; exit 1
}

conns() { docker exec "$load_id" /opt/conns -sub "http://$srv:8080" -pub "http://$srv:9010" -metrics "http://$srv:9090/metrics" -key "$key" "$@"; }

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
dev_docker_create redis_id create --name "$redis" --network "$net" \
  redis:7@sha256:19f8c410eb398a34e767a57c9fd37cb9fb6e8c7b34439db8e8b856d861c10669 redis-server --save '' --appendonly no
docker start "$redis_id" >/dev/null
for store in sqlite redis; do
  rates=()
  for _ in 1 2 3 4 5; do
    if [ "$store" = redis ]; then
      docker exec "$redis_id" redis-cli flushall >/dev/null
      server redis "redis://$redis:6379/0"
    else
      server sqlite
    fi
    code=0
    out=$(docker exec "$load_id" /opt/publish -base "http://$srv:8081" -key "$key" -c 50 -d 10s 2>&1) || code=$?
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
out=$(docker exec -e BSPUSH_LOAD_CONNS="$n" "$load_id" /opt/transport.test -test.run 'TestWebSocketHoldsManyConnections|TestSlowClientsKeepMemoryBounded' -test.v -test.timeout 30m 2>&1) || code=$?
grep -E '^(=== RUN|--- |PASS|FAIL|ok)|соединений|куча|память|медлен|пик' <<<"$out" || true
if [ "$code" -ne 0 ] || grep -q -- '--- FAIL' <<<"$out"; then fail "make test/load на Linux: код $code"; fi

echo "== итог: отказов $failures"
[ "$failures" -eq 0 ]

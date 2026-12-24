#!/usr/bin/env bash
# BSPUSH_BUSLAG_RUNS задаёт пары «издатели x сообщений», например "8x3000 16x4000".
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
prefix=$(dev_docker_name "${BSPUSH_CI_PREFIX:-bspush-buslag}")
net=$prefix-net srva=$prefix-a srvb=$prefix-b load=$prefix-load redis=$prefix-redis
net_id= a_id= b_id= load_id= redis_id=
base=${BSPUSH_BENCH_IMAGE:-alpine:3}
key=buslag-signature-key-0123456789abcdef
runs=${BSPUSH_BUSLAG_RUNS:-"8x3000 8x3000 8x3000 16x4000 16x4000 16x4000"}
work=$(mktemp -d)
failures=0

fail() { echo "FAIL $*"; failures=$((failures + 1)); }

cleanup() {
  local status=0
  dev_docker_rm "$a_id" "$b_id" "$load_id" "$redis_id" || status=1
  dev_docker_rm_network "$net_id" || status=1
  rm -rf "$work" || status=1
  return "$status"
}
dev_docker_trap cleanup

arch=$(docker version --format '{{.Server.Arch}}')
build() { (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath "$@"); }
if [ -n "${BSPUSH_BENCH_BINARY:-}" ]; then cp "$BSPUSH_BENCH_BINARY" "$work/bsetup-pushd"; else build -o "$work/bsetup-pushd" ./cmd/bsetup-pushd; fi
build -tags harness -o "$work/buslag" ./test/stress/buslag

echo "== платформа: $(docker info --format 'Linux {{.KernelVersion}} {{.Architecture}}, {{.NCPU}} CPU, память {{.MemTotal}} байт, {{.OperatingSystem}}')"
echo "== сервер: $(docker run --rm -i --network none "$base" sh -c 'cat > /b && chmod +x /b && /b version' < "$work/bsetup-pushd")"
dev_docker_create net_id network create "$net"
dev_docker_create redis_id create --name "$redis" --network "$net" \
  redis:7@sha256:19f8c410eb398a34e767a57c9fd37cb9fb6e8c7b34439db8e8b856d861c10669 redis-server --save '' --appendonly no
docker start "$redis_id" >/dev/null
dev_docker_create load_id create --name "$load" --network "$net" "$base" sleep 1000000
docker start "$load_id" >/dev/null
docker cp "$work/buslag" "$load_id:/opt/buslag"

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

server() {
  local name=$2
  dev_docker_remove "$1" "${!1}"
  dev_docker_create "$1" create --name "$name" --network "$net" "$base" /opt/bsetup-pushd serve -config /opt/push.toml
  local id=${!1}
  docker cp "$work/bsetup-pushd" "$id:/opt/bsetup-pushd"
  docker cp "$work/push.toml" "$id:/opt/push.toml"
  docker start "$id" >/dev/null
  for _ in $(seq 1 100); do
    docker exec "$load_id" wget -q -O /dev/null "http://$name:9090/readyz" 2>/dev/null && return
    sleep 0.2
  done
  echo "сервер $name не поднялся:"; docker logs "$id" | tail -20; exit 1
}

for run in $runs; do
  pubs=${run%x*} per=${run#*x}
  docker exec "$redis_id" redis-cli flushall >/dev/null
  server a_id "$srva"
  server b_id "$srvb"
  echo "== издателей $pubs по $per сообщений"
  code=0
  docker exec "$load_id" /opt/buslag -pub "http://$srva:8080" -sub "http://$srvb:8080" -key "$key" \
    -pubs "$pubs" -per "$per" 2>&1 | sed 's/^/  /' || code=$?
  [ "$code" -eq 0 ] || fail "прогон $run: второй инстанс получил не всё (код $code)"
done

echo "== итог: отказов $failures"
[ "$failures" -eq 0 ]

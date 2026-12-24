#!/usr/bin/env bash
# CROSSSLOT проверяется по слоту, поэтому достаточно одного узла (ADR-0082).
# Клиент использует адрес из топологии, поэтому узел объявляет доступный хосту адрес.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
name=${BSPUSH_REDIS_CLUSTER_NAME:-$(dev_docker_name bspush-redis-cluster)}
container=
image=$(sed -n -E 's/^  image: (.*)$/\1/p' "$root/test/redis-ha/compose.yaml" | head -1)

cleanup() {
  dev_docker_rm "$container"
}
dev_docker_trap cleanup

fail() {
  echo "redis-cluster: ОТКАЗ: $*" >&2
  if [ -n "$container" ]; then
    docker logs --tail 40 "$container" >&2 || true
  fi
  exit 1
}

[ -n "$image" ] || fail "образ redis не найден в test/redis-ha/compose.yaml"
dev_docker_create container create --name "$name" -p 127.0.0.1::6379 "$image" \
  redis-server --cluster-enabled yes --save "" --appendonly no
docker start "$container" >/dev/null
port=$(docker port "$container" 6379/tcp | head -1)
port=${port##*:}

cli() { docker exec "$container" redis-cli "$@"; }
for _ in $(seq 1 60); do
  cli ping 2>/dev/null | grep -q PONG && break
  sleep 0.5
done
cli config set cluster-announce-ip 127.0.0.1 >/dev/null || fail "cluster-announce-ip не задаётся"
cli config set cluster-announce-port "$port" >/dev/null || fail "cluster-announce-port не задаётся"
cli cluster addslotsrange 0 16383 >/dev/null || fail "слоты не назначены"
for _ in $(seq 1 60); do
  cli cluster info | grep -q '^cluster_state:ok' && break
  sleep 0.5
done
cli cluster info | grep -q '^cluster_state:ok' || fail "кластер не собрался"
echo "redis-cluster: одноузловой кластер на 127.0.0.1:$port"

cd "$root"
TEST_REDIS_CLUSTER_DSN="redis+cluster://127.0.0.1:$port" \
  go test -race -count=1 -tags backends -run 'RedisCluster' ./internal/backend/redis/
echo "redis-cluster: тесты драйвера на одноузловом кластере — зелёные"

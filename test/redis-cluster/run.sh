#!/usr/bin/env bash
# run.sh — драйвер redis на одноузловом Redis Cluster (ADR-0082): контейнер
# redis-server --cluster-enabled yes со всеми слотами на одном узле и тесты
# драйвера с тегом backends на нём — на этой машине, с -race. Один узел
# держит все слоты, и CROSSSLOT он ловит так же, как кластер из многих:
# проверка идёт по слоту, а не по узлу. Переключение мастера — на стенде
# make test/redis-ha.
#
#   test/redis-cluster/run.sh        # make test/redis-cluster
#
# Узел объявляет кластеру адрес 127.0.0.1 и порт, проброшенный на эту
# машину: клиент Cluster ходит по адресам, которые называет CLUSTER SLOTS, а
# не по адресу из строки подключения. Образ — тот же redis:7 с digest, что у
# стенда test/redis-ha/compose.yaml (docs/dependencies/tools.md §5.1).
#
# Контейнер ${BSPUSH_REDIS_CLUSTER_NAME:-bspush-redis-cluster} снимается с
# томом при любом исходе.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
name=${BSPUSH_REDIS_CLUSTER_NAME:-bspush-redis-cluster}
image=$(sed -n -E 's/^  image: (.*)$/\1/p' "$root/test/redis-ha/compose.yaml" | head -1)

cleanup() {
  docker rm -fv "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
  echo "redis-cluster: ОТКАЗ: $*" >&2
  docker logs --tail 40 "$name" >&2 || true
  exit 1
}

[ -n "$image" ] || fail "образ redis не найден в test/redis-ha/compose.yaml"
cleanup
docker run -d --name "$name" -p 127.0.0.1::6379 "$image" \
  redis-server --cluster-enabled yes --save "" --appendonly no >/dev/null
port=$(docker port "$name" 6379/tcp | head -1)
port=${port##*:}

cli() { docker exec "$name" redis-cli "$@"; }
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

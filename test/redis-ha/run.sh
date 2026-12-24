#!/usr/bin/env bash
# Тесты идут в сети Docker: Sentinel и Cluster сообщают клиенту внутренние IP, недоступные с хоста.
# Кросс-компиляция без cgo не позволяет включить race; одноузловая проверка идёт с race в test/backends.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
project=$(dev_docker_name "${BSPUSH_REDIS_HA_PROJECT:-bspush-redis-ha}")
failovers=${BSPUSH_REDIS_HA_FAILOVERS:-3}
compose=(docker compose -p "$project" -f "$root/test/redis-ha/compose.yaml")
runner_id=
runner_pid=
compose_started=0
work=$(mktemp -d)

cleanup() {
  local status=0
  if [ -n "$runner_pid" ]; then
    # Клиент attach не должен задержать уборку, даже если он ждёт Docker.
    kill -KILL "$runner_pid" 2>/dev/null || true
    wait "$runner_pid" 2>/dev/null || true
  fi
  dev_docker_rm "$runner_id" || status=1
  if [ "$compose_started" -eq 1 ]; then
    dev_docker_down "$project" "${compose[@]}" || status=1
  fi
  rm -rf "$work" || status=1
  return "$status"
}
dev_docker_trap cleanup

fail() {
  echo "redis-ha: ОТКАЗ: $1" >&2
  if [ "$compose_started" -eq 1 ]; then
    "${compose[@]}" logs --no-color --tail 40 >&2 || true
  fi
  exit "${2:-1}"
}

arch=$(docker version --format '{{.Server.Arch}}')
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -tags backends -o "$work/redis.test" \
  ./internal/backend/redis/)

dev_docker_defer_signals
compose_started=1
up_status=0
"${compose[@]}" up -d --wait >/dev/null || up_status=$?
dev_docker_resume_signals
[ "$up_status" -eq 0 ] || fail "стенд не поднялся" "$up_status"

# redis-cli --cluster create принимает IP, поэтому имена разрешаются в сети стенда.
cli() { "${compose[@]}" exec -T cluster-1 redis-cli -a data-secret --no-auth-warning "$@"; }
nodes=()
for i in 1 2 3 4 5 6; do
  nodes+=("$("${compose[@]}" exec -T cluster-1 getent hosts "cluster-$i" | awk '{print $1}'):6379")
done
cli --cluster create "${nodes[@]}" --cluster-replicas 1 --cluster-yes >/dev/null || fail "кластер не собран"
for _ in $(seq 1 120); do
  info=$(cli cluster info)
  grep -q '^cluster_state:ok' <<<"$info" && grep -q '^cluster_known_nodes:6' <<<"$info" && break
  sleep 0.5
done
grep -q '^cluster_state:ok' <<<"$(cli cluster info)" || fail "кластер не собрался"
echo "redis-ha: стенд поднят — мастер, реплика, три Sentinel; кластер из трёх мастеров с репликами"
image=$("${compose[@]}" config --images | head -1)
network="${project}_default"

dsn="redis+sentinel://:data-secret@sentinel-1:26379/0?master_name=bspush"
dsn+="&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=watch-secret"
cluster="redis+cluster://:data-secret@cluster-1:6379?addr=cluster-2:6379&addr=cluster-3:6379"

tests() {
  dev_docker_create runner_id create --name "$project-test" --network "$network" --entrypoint /opt/redis.test \
    -e TEST_REDIS_SENTINEL_DSN="$dsn" -e TEST_REDIS_CLUSTER_DSN="$cluster" "$image" \
    -test.run "$1" -test.count "$2" -test.v -test.timeout 15m
  docker cp "$work/redis.test" "$runner_id:/opt/redis.test" >/dev/null
  # Bash откладывает trap до конца foreground-команды, но прерывает wait.
  local status=0
  dev_docker_defer_signals
  docker start -a "$runner_id" &
  runner_pid=$!
  dev_docker_resume_signals
  wait "$runner_pid" || status=$?
  runner_pid=
  [ "$status" -eq 0 ] || fail "тесты $1 не прошли" "$status"
  dev_docker_remove runner_id "$runner_id"
}

tests 'TestSentinel.*Contract|TestRedisCluster.*Contract' 1
tests 'Failover|SlotMigration' "$failovers"
echo "redis-ha: контрактные наборы, переключение мастера Sentinel и Cluster и перенос слота ($failovers раз) — зелёные"

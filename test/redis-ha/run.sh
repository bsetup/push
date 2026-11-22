#!/usr/bin/env bash
# run.sh — драйвер redis на Redis Sentinel (ADR-0081) и Redis Cluster
# (ADR-0082): стенд compose.yaml — мастер, реплика и три Sentinel, шесть узлов
# кластера, — и тесты драйвера с тегом backends на нём: контрактные наборы
# хранилища, шины и присутствия, переключение мастера командами
# SENTINEL FAILOVER и CLUSTER FAILOVER и перенос слота арендатора между
# мастерами кластера.
#
#   test/redis-ha/run.sh                            # make test/redis-ha
#   BSPUSH_REDIS_HA_FAILOVERS=5 test/redis-ha/run.sh # тесты переключения — 5 раз подряд
#
# Тесты собираются под Linux архитектуры Docker и идут в контейнере той же
# сети, что стенд: мастера Sentinel и узлы кластера называют внутренние IP
# сети Docker, и с хоста (на macOS — снаружи виртуальной машины Docker
# Desktop) эти адреса недоступны. Сборка — без -race, и это следствие схемы: бинарь тестов,
# собранный кросс-компиляцией, идёт в образе redis, а детектору гонок нужен
# cgo. Подключение проверки политики к одному узлу идёт под -race в make
# test/backends.
#
# Проект compose — ${BSPUSH_REDIS_HA_PROJECT:-bspush-redis-ha}; он снимается
# с томами (down -v) при любом исходе, контейнер тестов удаляется вместе с
# ним.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
project=${BSPUSH_REDIS_HA_PROJECT:-bspush-redis-ha}
failovers=${BSPUSH_REDIS_HA_FAILOVERS:-3}
compose=(docker compose -p "$project" -f "$root/test/redis-ha/compose.yaml")
runner="$project-test"
work=$(mktemp -d)

cleanup() {
  docker rm -fv "$runner" >/dev/null 2>&1 || true
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "redis-ha: ОТКАЗ: $*" >&2
  "${compose[@]}" logs --no-color --tail 40 >&2 || true
  exit 1
}

arch=$(docker version --format '{{.Server.Arch}}')
(cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go test -c -tags backends -o "$work/redis.test" \
  ./internal/backend/redis/)

"${compose[@]}" up -d --wait >/dev/null || fail "стенд не поднялся"

# Кластер из шести узлов — три мастера и по реплике. redis-cli --cluster
# create принимает узлы адресами IP, поэтому имена сервисов разрешаются в
# сети стенда.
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

# Адрес — как у оператора: пароль Redis с данными до «@», пароль Sentinel
# параметром, узлы Sentinel сверх первого — addr=.
dsn="redis+sentinel://:data-secret@sentinel-1:26379/0?master_name=bspush"
dsn+="&addr=sentinel-2:26379&addr=sentinel-3:26379&sentinel_password=watch-secret"
cluster="redis+cluster://:data-secret@cluster-1:6379?addr=cluster-2:6379&addr=cluster-3:6379"

# tests <шаблон> <число прогонов> — тесты драйвера в контейнере сети стенда.
tests() {
  docker rm -fv "$runner" >/dev/null 2>&1 || true
  docker create --name "$runner" --network "$network" --entrypoint /opt/redis.test \
    -e TEST_REDIS_SENTINEL_DSN="$dsn" -e TEST_REDIS_CLUSTER_DSN="$cluster" "$image" \
    -test.run "$1" -test.count "$2" -test.v -test.timeout 15m >/dev/null
  docker cp "$work/redis.test" "$runner:/opt/redis.test" >/dev/null
  docker start -a "$runner" || fail "тесты $1 не прошли"
  docker rm -fv "$runner" >/dev/null
}

tests 'TestSentinel.*Contract|TestRedisCluster.*Contract' 1
tests 'Failover|SlotMigration' "$failovers"
echo "redis-ha: контрактные наборы, переключение мастера Sentinel и Cluster и перенос слота ($failovers раз) — зелёные"

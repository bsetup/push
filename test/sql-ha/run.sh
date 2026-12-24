#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
project=$(dev_docker_name "${BSPUSH_SQL_HA_PROJECT:-bspush-sql-ha}")
compose=(docker compose -p "$project" -f "$root/test/sql-ha/compose.yaml")
work=$(mktemp -d)
test_pid=
tee_pid=
compose_started=0

# Наследники теста держат FIFO открытым: группу нужно остановить до ожидания tee.
stop_group() {
  if [ -z "$test_pid" ]; then
    return 0
  fi
  local pid=$test_pid
  kill -TERM -- "-$pid" 2>/dev/null || true
  for _ in $(seq 1 20); do
    kill -0 -- "-$pid" 2>/dev/null || break
    sleep 0.1
  done
  kill -KILL -- "-$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  test_pid=
}

stop_tee() {
  if [ -z "$tee_pid" ]; then
    return 0
  fi
  local pid=$tee_pid
  for _ in $(seq 1 20); do
    kill -0 "$pid" 2>/dev/null || break
    sleep 0.05
  done
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  tee_pid=
}

cleanup() {
  local status=0
  stop_group
  stop_tee
  if [ "$compose_started" -eq 1 ]; then
    dev_docker_down "$project" "${compose[@]}" || status=1
  fi
  rm -rf "$work" || status=1
  return "$status"
}
dev_docker_trap cleanup

fail() {
  echo "sql-ha: ОТКАЗ: $1" >&2
  if [ "$compose_started" -eq 1 ]; then
    "${compose[@]}" logs --no-color --tail 60 >&2 || true
  fi
  exit "${2:-1}"
}

sql() {
  "${compose[@]}" exec -T primary psql -U bspush -d bspush -v ON_ERROR_STOP=1 -tAc "$1"
}

wait_sql() {
  local description=$1 want=$2 statement=$3 got=
  local deadline=$((SECONDS + 30))
  while [ "$SECONDS" -lt "$deadline" ]; do
    got=$(sql "$statement" 2>/dev/null || true)
    if [ "$got" = "$want" ]; then
      return 0
    fi
    sleep 0.5
  done
  fail "$description за 30 с (получено «$got»)"
}

(cd "$root" && make build) || fail "бинарник bsetup-pushd не собрался"

(cd "$root" && GOTOOLCHAIN=go1.27.5 go test -c -race -tags backends \
  -o "$work/sqlha.test" ./test/sql-ha/) || fail "тестовый бинарь не собрался"

dev_docker_defer_signals
compose_started=1
up_status=0
"${compose[@]}" up -d --wait --wait-timeout 180 >/dev/null || up_status=$?
dev_docker_resume_signals
[ "$up_status" -eq 0 ] || fail "стенд не поднялся" "$up_status"
wait_sql "primary не отвечает" 1 "SELECT 1"

# Без streaming синхронный primary ждал бы ещё не запущенную реплику.
wait_sql "standby не в состоянии streaming" streaming \
  "SELECT state FROM pg_stat_replication WHERE application_name = 'standby'"
sql "ALTER SYSTEM SET synchronous_standby_names = 'FIRST 1 (standby)'" >/dev/null
sql "ALTER SYSTEM SET synchronous_commit = 'remote_apply'" >/dev/null
sql "SELECT pg_reload_conf()" >/dev/null
wait_sql "standby не стал синхронным" sync \
  "SELECT sync_state FROM pg_stat_replication WHERE application_name = 'standby'"

primary_port=$("${compose[@]}" port primary 5432 | sed 's/.*://')
standby_port=$("${compose[@]}" port standby 5432 | sed 's/.*://')
[ -n "$primary_port" ] && [ -n "$standby_port" ] || fail "порты стенда не опубликованы"

stand_dsn() {
  echo "postgres://bspush:pw@127.0.0.1:$1/bspush?sslmode=disable&connect_timeout=1"
}
export TEST_POSTGRES_HA_PRIMARY_DSN="$(stand_dsn "$primary_port")"
export TEST_POSTGRES_HA_STANDBY_DSN="$(stand_dsn "$standby_port")"
export TEST_POSTGRES_HA_PROJECT="$project"

echo "sql-ha: стенд готов"

out="$work/sqlha.out"
fifo="$work/sqlha.out.fifo"
mkfifo "$fifo"
dev_docker_defer_signals
tee "$out" < "$fifo" &
tee_pid=$!
dev_docker_resume_signals

# set -m делает $! идентификатором группы, включающей дочерний serve.
dev_docker_defer_signals
set -m
"$work/sqlha.test" -test.run '^TestPostgresHAFailover$' -test.count=1 -test.timeout=120s -test.v \
  > "$fifo" 2>&1 &
test_pid=$!
set +m
dev_docker_resume_signals

set +e
wait "$test_pid"
status=$?
set -e
dev_docker_defer_signals
stop_group
stop_tee
dev_docker_resume_signals
if [ "$status" -ne 0 ]; then
  fail "тест выбора writer не прошёл (код $status)"
fi

# Пропущенный тест возвращает код 0, поэтому нужна строка PASS.
if ! grep -qE '^--- PASS: TestPostgresHAFailover( |$)' "$out"; then
  fail "в выводе нет строки '--- PASS: TestPostgresHAFailover': тест пропущен или переименован"
fi

echo "sql-ha: выбор writer и переключение primary/standby подтверждены"

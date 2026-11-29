#!/usr/bin/env bash
# run.sh — стенд PostgreSQL primary/standby (ADR-0083) и тест
# TestPostgresHAFailover на нём: реальная потоковая репликация, выбор writer
# обеими формами строки подключения, молчащий первый адрес и переключение —
# фенсинг primary, promotion standby и восстановление прежних пулов и живого
# процесса serve без пересоздания. Тест идёт на хосте с -race: PostgreSQL не
# объявляет клиенту внутренние адреса сети, как Redis Cluster, и
# опубликованных портов хватает.
#
#   test/sql-ha/run.sh                                  # make test/sql-ha
#   BSPUSH_SQL_HA_PROJECT=bspush-sql-ha-1 test/sql-ha/run.sh
#
# Проект compose — ${BSPUSH_SQL_HA_PROJECT:-bspush-sql-ha-<время>-<pid>}; явно
# заданный проект оператор сам держит уникальным. Стенд снимается с томами
# (down -v) при любом исходе, work-каталог удаляется вместе с ним.
#
# Тестовый бинарь запускается отдельной POSIX-группой процессов: дочерний serve
# (шаг 4) наследует её, и timeout теста не оставляет осиротевший процесс вне
# уборки. После теста группа получает TERM, через 2 с — KILL, затем wait
# пожинает лидера.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
project=${BSPUSH_SQL_HA_PROJECT:-bspush-sql-ha-$(date +%s)-$$}
compose=(docker compose -p "$project" -f "$root/test/sql-ha/compose.yaml")
work=$(mktemp -d)
test_pid=
tee_pid=
cleaned=0

# stop_group гасит группу тест-бинару: TERM, до 2 с ожидания, KILL и reap.
# Наследники теста (serve шага 4) держат FIFO открытым, поэтому группа
# гасится до ожидания tee — иначе wait на tee ждал бы закрытия их вывода.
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

# stop_tee ждёт tee ограниченно: после закрытия писателей FIFO он получает
# EOF и выходит; если жив, его гасят. Безусловного ожидания здесь нет.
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
  local status=$?
  if [ "$cleaned" -eq 1 ]; then
    return
  fi
  cleaned=1
  trap - EXIT INT TERM
  stop_group
  stop_tee
  "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() {
  echo "sql-ha: ОТКАЗ: $*" >&2
  "${compose[@]}" logs --no-color --tail 60 >&2 || true
  exit 1
}

sql() {
  "${compose[@]}" exec -T primary psql -U bspush -d bspush -v ON_ERROR_STOP=1 -tAc "$1"
}

# wait_sql — ожидание значения запроса не дольше 30 с. Проверка условия идёт
# до сна: безусловных пауз нет.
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

(cd "$root" && GOTOOLCHAIN=go1.27.4 go test -c -race -tags backends \
  -o "$work/sqlha.test" ./test/sql-ha/) || fail "тестовый бинарь не собрался"

"${compose[@]}" up -d --wait --wait-timeout 180 >/dev/null || fail "стенд не поднялся"
wait_sql "primary не отвечает" 1 "SELECT 1"

# Синхронное ожидание включается только после того, как реплика уже льёт WAL:
# на первом запуске primary иначе ждал бы реплику, которой ещё нет.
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

# Одиночные адреса без секретов в выводе: run.sh не печатает ни DSN, ни
# пароль. connect_timeout=1 оставляет срок операции на следующий адрес.
stand_dsn() {
  echo "postgres://bspush:pw@127.0.0.1:$1/bspush?sslmode=disable&connect_timeout=1"
}
export TEST_POSTGRES_HA_PRIMARY_DSN="$(stand_dsn "$primary_port")"
export TEST_POSTGRES_HA_STANDBY_DSN="$(stand_dsn "$standby_port")"
export TEST_POSTGRES_HA_PROJECT="$project"

echo "sql-ha: стенд готов"

# Вывод теста идёт через tee: он виден в консоли и остаётся в work-каталоге.
# tee запускается до set -m и в группу теста не входит; её уборка отдельная.
out="$work/sqlha.out"
fifo="$work/sqlha.out.fifo"
mkfifo "$fifo"
tee "$out" < "$fifo" &
tee_pid=$!

# set -m даёт фоновой команде собственную группу процессов: её PGID — это $!,
# и сигнал группе убирает и тест, и унаследованный им serve.
set -m
"$work/sqlha.test" -test.run '^TestPostgresHAFailover$' -test.count=1 -test.timeout=120s -test.v \
  > "$fifo" 2>&1 &
test_pid=$!
set +m

set +e
wait "$test_pid"
status=$?
set -e
# Даже после нормального выхода тест могла пережить его группа: гасим её до
# ожидания tee, иначе FIFO не закроется и runner повиснет.
stop_group
stop_tee
if [ "$status" -ne 0 ]; then
  fail "тест выбора writer не прошёл (код $status)"
fi

# Пропуск теста тоже даёт код 0: go test печатает --- SKIP, и без проверки
# строки успеха цель стала бы зелёной, не проверив выбор writer. Требуется
# ровно строка успеха этого теста.
if ! grep -qE '^--- PASS: TestPostgresHAFailover( |$)' "$out"; then
  fail "в выводе нет строки '--- PASS: TestPostgresHAFailover': тест пропущен или переименован"
fi

echo "sql-ha: выбор writer и переключение primary/standby подтверждены"

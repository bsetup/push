#!/usr/bin/env bash
# Файлы извлекаются из site/content/docs/deployment/docker.md, чтобы проверять сам документ.
set -euo pipefail

if (( $# > 1 )) || { (( $# == 1 )) && [[ $1 != --with-ha ]]; }; then
  echo 'использование: run.sh [--with-ha]' >&2
  exit 1
fi

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/test/compose/blocks.sh"
source "$root/scripts/dev-docker.sh"
doc="$root/site/content/docs/deployment/docker.md"
fail() { printf 'compose: ОТКАЗ: %s\n' "$1" >&2; exit "${2:-1}"; }
command -v python3 >/dev/null 2>&1 || fail 'для проверки Compose нужен python3'
timer=$(command -v timeout || command -v gtimeout) || fail 'нужен timeout или gtimeout'

project=$(dev_docker_name "${BSPUSH_COMPOSE_PROJECT:-bspush-compose}")
image="bsetup-pushd:$project"
unset COMPOSE_ENV_FILES COMPOSE_FILE COMPOSE_PROJECT_NAME
umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/bspush-compose.XXXXXX")
active=''
image_build=0
waiter=''
finished=0
ha_pid=''

compose_command() {
  local seconds=$1
  shift
  "$timer" -s KILL "$seconds" "${compose[@]}" "$@"
}

cleanup() {
  local status=0
  compose_stop_waiter
  if [[ -n $ha_pid ]]; then
    # Образ можно снять только после уборки HA; повторный сигнал не прерывает wait.
    trap '' INT TERM
    kill -TERM "$ha_pid" 2>/dev/null || true
    wait "$ha_pid" || true
  fi
  if [[ -n $active ]]; then
    compose_command 10 logs --no-color --tail 40 >&2 || true
    dev_docker_down "$active" compose_command 60 || status=1
  fi
  if (( image_build )); then
    dev_docker_rm_image "$image" || status=1
  fi
  rm -rf -- "$work" || {
    printf 'compose: не удалось удалить каталог %s\n' "$work" >&2
    status=1
  }
  if (( finished && status == 0 && _dev_docker_cancel == 0 )); then
    echo 'compose: оба одиночных сценария поднимаются, отвечают /healthz и доставляют публикацию'
  fi
  return "$status"
}
dev_docker_trap cleanup

: > "$work/empty.env"
BSPUSH_IMAGE=$image
BSPUSH_TENANT_DEFAULT_KEY=$(openssl rand -hex 32)
export BSPUSH_IMAGE BSPUSH_TENANT_DEFAULT_KEY
for name in standalone redis; do
  compose_require_project "$project-$name" || fail "[$name] не удалось зарезервировать имя проекта"
done
dev_docker_require_new_image "$image"

dev_docker_defer_signals
image_build=1
build_status=0
(umask 022; make -C "$root" --no-print-directory package/docker IMAGE="$image") || build_status=$?
dev_docker_resume_signals
(( build_status == 0 )) || fail "не удалось собрать $image" "$build_status"

sign() { printf '%s' "$1" | openssl dgst -sha1 -hmac "$BSPUSH_TENANT_DEFAULT_KEY" | awk '{print $NF}'; }
http() { curl --disable --noproxy '*' -sS "$@"; }

live_metric() {
  http_is 200 --max-time 5 -o "$work/metrics" "http://127.0.0.1:$1/metrics" &&
    grep -Fxq 'bsetup_push_connections{transport="longpoll"} 1' "$work/metrics"
}

scenario() {
  local name=$1 head=$2 priv=$3 status=0
  local sub_port pub_port obs_port deadline ids sub pub obs
  compose=(docker compose --env-file "$work/empty.env" --project-directory "$work"
    -p "$project-$name" -f "$work/compose.yaml")
  doc_block "$doc" yaml "$head" > "$work/compose.yaml"

  compose_check_original single BSPUSH_IMAGE BSPUSH_TENANT_DEFAULT_KEY ||
    fail "[$name] исходный compose.yaml не прошёл проверку"
  compose_command 10 config --format json | python3 -I -c '
import json, os, sys
services = json.load(sys.stdin)["services"]
if any(service.get("image", "").lower().startswith("ghcr.io/") for service in services.values()):
    sys.exit("выбран образ GHCR вместо локального стенда")
if services["push"]["image"] != os.environ["BSPUSH_IMAGE"]:
    sys.exit("сервис push использует не образ стенда")
' || fail "[$name] не прошла проверка образа"
  compose_use_loopback single || fail "[$name] конфигурация loopback не прошла проверку"
  echo "compose: [$name] docker compose config — исходные и loopback-порты проверены"

  dev_docker_defer_signals
  active="$project-$name"
  compose_command 75 up -d --wait --wait-timeout 60 >/dev/null || status=$?
  dev_docker_resume_signals
  (( status == 0 )) || fail "[$name] docker compose up не поднял сервисы" "$status"
  sub_port=$(compose_loopback_port push 8080 compose_command 10) || fail "[$name] порт подписки"
  pub_port=$(compose_loopback_port push 9010 compose_command 10) || fail "[$name] порт публикации"
  obs_port=$(compose_loopback_port push 9090 compose_command 10) || fail "[$name] служебный порт"
  echo "compose: [$name] up — сервисы запущены ($active; порты $sub_port, $pub_port, $obs_port)"

  obs="http://127.0.0.1:$obs_port"
  deadline=$((SECONDS + 30))
  until http_is 200 --max-time 5 -o /dev/null "$obs/healthz" 2>/dev/null; do
    (( SECONDS < deadline )) || fail "[$name] $obs/healthz не ответил 200"
    sleep 0.5
  done
  http_is 200 --max-time 5 -o /dev/null "$obs/readyz" || fail "[$name] /readyz не 200: хранилище недоступно"
  echo "compose: [$name] /healthz и /readyz — 200"

  ids="$priv.$(sign "$priv")"
  sub="http://127.0.0.1:$sub_port/bitrix/sub/?CHANNEL_ID=$ids&revision=19"
  pub="http://127.0.0.1:$pub_port/bitrix/pub/?CHANNEL_ID=$priv"
  http_is 200 --max-time 5 -o /dev/null -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"history-$name\",\"params\":{}}" "$pub" ||
    fail "[$name] публикация на :$pub_port не ответила 200 (POST не повторяем)"
  http_is 200 --max-time 50 -o "$work/history-$name" "$sub&mid=00000000010000000000000000" ||
    fail "[$name] докачка по курсору не ответила 200"
  grep -Fq "\"command\":\"history-$name\"" "$work/history-$name" ||
    fail "[$name] докачка по курсору не вернула публикацию"
  echo "compose: [$name] публикация :$pub_port → докачка подписчику :$sub_port"

  dev_docker_defer_signals
  curl --disable --noproxy '*' -sS --max-time 50 -o "$work/live-$name" \
    -w '%{http_code}' "$sub" > "$work/live-$name.status" &
  waiter=$!
  dev_docker_resume_signals
  # Ждём long-poll по метрике: публикация до регистрации прошла бы мимо него.
  deadline=$((SECONDS + 10))
  until live_metric "$obs_port" 2>/dev/null; do
    (( SECONDS < deadline )) || fail "[$name] ожидающий long-poll не встал в реестр"
    sleep 0.1
  done
  http_is 200 --max-time 5 -o /dev/null -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"live-$name\",\"params\":{}}" "$pub" ||
    fail "[$name] публикация на :$pub_port не ответила 200 (POST не повторяем)"
  wait "$waiter" || status=$?
  waiter=''
  (( status == 0 )) && [[ $(< "$work/live-$name.status") == 200 ]] ||
    fail "[$name] ожидающий long-poll не ответил 200"
  grep -Fq "\"command\":\"live-$name\"" "$work/live-$name" || fail "[$name] живая доставка не дошла"
  echo "compose: [$name] публикация :$pub_port → живая доставка подписчику :$sub_port"

  dev_docker_defer_signals
  if dev_docker_down "$active" compose_command 60; then
    active=''
  else
    status=$?
  fi
  dev_docker_resume_signals
  (( status == 0 )) || fail "[$name] docker compose down" "$status"
  echo "compose: [$name] down -v — сервисы и тома сняты"
}

scenario standalone '# compose.yaml: standalone — один контейнер, история в томе' aa000000000000000000000000000033
scenario redis '# compose.yaml: связка с Redis — шина, присутствие и история в Redis' bb000000000000000000000000000034
if (( $# == 1 )); then
  dev_docker_defer_signals
  bash "$root/test/compose/ha.sh" "$image" &
  ha_pid=$!
  dev_docker_resume_signals
  ha_status=0
  wait "$ha_pid" || ha_status=$?
  ha_pid=''
  (( ha_status == 0 )) || exit "$ha_status"
fi
finished=1

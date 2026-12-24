#!/usr/bin/env bash
set +x
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/test/compose/blocks.sh"
source "$root/scripts/dev-docker.sh"
doc="$root/site/content/docs/deployment/compose-ha.md"

fail() { printf 'compose-ha: ОТКАЗ: %s\n' "$1" >&2; exit "${2:-1}"; }
if (( $# > 1 )) || { (( $# == 1 )) && [[ -z $1 ]]; }; then
  fail 'использование: ha.sh [локальный-образ]'
fi
if (( $# == 1 )); then
  docker image inspect -- "$1" >/dev/null 2>&1 || fail "локальный образ $1 недоступен"
fi

command -v python3 >/dev/null 2>&1 || fail 'для проверки Compose нужен python3'
timer=$(command -v timeout || command -v gtimeout) || fail 'нужен timeout или gtimeout'
project=$(dev_docker_name bspush-ha)

umask 077
work=''
unset COMPOSE_ENV_FILES COMPOSE_FILE COMPOSE_PROJECT_NAME
export BSPUSH_IMAGE="${1:-bsetup-pushd:$project}"
unset BSPUSH_TENANT_DEFAULT_KEY REDIS_DATA_PASSWORD REDIS_SENTINEL_PASSWORD
active=0
image_build=0
finished=0
waiter=''
key=''
data_password=''
sentinel_password=''
signature=''

redact() {
  HA_SECRETS="$key $data_password $sentinel_password $signature" awk '
    BEGIN { count = split(ENVIRON["HA_SECRETS"], secrets) }
    {
      for (i = 1; i <= count; i++)
        if (secrets[i] != "") gsub(secrets[i], "[скрыто]")
      print
      fflush()
    }
  '
}

ha_command() {
  { "$@" 2>&1 >&3 3>&- | redact >&2; } 3>&1
}

compose_command() {
  local seconds=$1
  shift
  ha_command "$timer" -s KILL "$seconds" "${compose[@]}" "$@"
}

cleanup() {
  local status=0
  compose_stop_waiter
  if (( active )); then
    if (( ! finished )); then
      compose_command 10 logs --no-color --tail 40 | redact >&2 || true
    fi
    dev_docker_down "$project" compose_command 60 || status=1
  fi
  if (( image_build )); then
    dev_docker_rm_image "$BSPUSH_IMAGE" || status=1
  fi
  if [[ -n $work ]] && ! rm -rf -- "$work"; then
    printf 'compose-ha: не удалось удалить каталог %s\n' "$work" >&2
    status=1
  fi
  if (( finished && status == 0 && _dev_docker_cancel == 0 )); then
    if (( image_build )); then
      echo "compose-ha: $project — контейнеры, сеть, тома, образ и временные файлы удалены"
    else
      echo "compose-ha: $project — контейнеры, сеть, тома и временные файлы удалены"
    fi
  fi
  return "$status"
}
dev_docker_trap cleanup

dev_docker_defer_signals
work=$(mktemp -d "${TMPDIR:-/tmp}/bspush-ha-XXXXXX")
dev_docker_resume_signals
compose=(docker compose --env-file "$work/.env" --project-directory "$work"
  -p "$project" -f "$work/compose.yaml")

compose_require_project "$project" || fail "не удалось зарезервировать имя проекта $project"
if (( $# == 0 )); then
  dev_docker_require_new_image "$BSPUSH_IMAGE"
fi
doc_block "$doc" yaml '# compose.yaml: демонстрационный кластер HA' > "$work/compose.yaml"
doc_block "$doc" nginx '# nginx.conf: демонстрационный кластер HA' > "$work/nginx.conf"
# Добавка сохраняет конечный перевод строки при подстановке команды.
nginx_config=$(cat "$work/nginx.conf" && printf .)
export BSPUSH_NGINX_CONFIG="${nginx_config%.}"
key=$(openssl rand -hex 32)
data_password=$(openssl rand -hex 32)
sentinel_password=$(openssl rand -hex 32)
printf '%s\n' "BSPUSH_IMAGE=$BSPUSH_IMAGE" "BSPUSH_TENANT_DEFAULT_KEY=$key" \
  "REDIS_DATA_PASSWORD=$data_password" "REDIS_SENTINEL_PASSWORD=$sentinel_password" > "$work/.env"
compose_check_original ha BSPUSH_IMAGE BSPUSH_TENANT_DEFAULT_KEY REDIS_DATA_PASSWORD REDIS_SENTINEL_PASSWORD ||
  fail 'исходный compose.yaml не прошёл проверку'
if (( $# == 1 )); then
  printf 'services:\n  push-a:\n    pull_policy: never\n  push-b:\n    pull_policy: never\n' > "$work/borrowed-image.yaml"
  compose+=(-f "$work/borrowed-image.yaml")
fi
compose_use_loopback ha || fail 'конфигурация loopback не прошла проверку'

if (( $# == 0 )); then
  dev_docker_defer_signals
  image_build=1
  build_status=0
  (umask 022; ha_command make -C "$root" --no-print-directory package/docker IMAGE="$BSPUSH_IMAGE") || build_status=$?
  dev_docker_resume_signals
  (( build_status == 0 )) || fail "не удалось собрать $BSPUSH_IMAGE" "$build_status"
fi

dev_docker_defer_signals
active=1
up_status=0
compose_command 75 up -d --wait --wait-timeout 60 >/dev/null || up_status=$?
dev_docker_resume_signals
(( up_status == 0 )) || fail 'стенд не поднялся' "$up_status"
a_obs=$(compose_loopback_port push-a 9090 compose_command 10) || fail 'служебный порт push-a'
b_obs=$(compose_loopback_port push-b 9090 compose_command 10) || fail 'служебный порт push-b'
b_sub=$(compose_loopback_port push-b 8080 compose_command 10) || fail 'порт подписки push-b'
edge_sub=$(compose_loopback_port edge 8080 compose_command 10) || fail 'порт подписки edge'
edge_pub=$(compose_loopback_port edge 9010 compose_command 10) || fail 'порт публикации edge'
compose_command 10 exec -T edge nginx -t | redact >&2 || fail 'nginx отверг конфигурацию'

http() { ha_command curl --disable --noproxy '*' -sS "$@"; }
probe_seconds=5
await() {
  local description=$1 deadline=$((SECONDS + 60)) probe_seconds
  shift
  while (( (probe_seconds = deadline - SECONDS) > 0 )); do
    if (( probe_seconds > 2 )); then probe_seconds=2; fi
    if "$@"; then return; fi
    sleep 0.2
  done
  fail "$description (60 с)"
}

ready() {
  http_is 200 --max-time "$probe_seconds" -o /dev/null "$1" 2>/dev/null
}

metric_is() {
  http_is 200 --max-time "$probe_seconds" -o "$work/metrics" "http://127.0.0.1:$1/metrics" 2>/dev/null &&
    grep -Fxq "$2" "$work/metrics"
}

ready_a="http://127.0.0.1:$a_obs/readyz"
ready_b="http://127.0.0.1:$b_obs/readyz"
await 'push-a /readyz не ответил 200' ready "$ready_a"
await 'push-b /readyz не ответил 200' ready "$ready_b"
http_is 404 --max-time 5 -o /dev/null "http://127.0.0.1:$edge_sub/bitrix/pub/" ||
  fail "вход подписки :$edge_sub не вернул 404 на /bitrix/pub/"
echo "compose-ha: nginx -t — успешно; /readyz обоих узлов — 200; /bitrix/pub/ на :$edge_sub — 404"

channel=ab000000000000000000000000000035
signature=$(printf '%s' "$channel" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}')
pub="http://127.0.0.1:$edge_pub/bitrix/pub/?CHANNEL_ID=$channel"

delivery() {
  local port=$1 marker=$2 status=0 body="$work/$2.json"
  dev_docker_defer_signals
  curl --disable --noproxy '*' -sS --max-time 60 -o "$body" -w '%{http_code}' \
    "http://127.0.0.1:$port/bitrix/sub/?CHANNEL_ID=$channel.$signature&revision=19" \
    > "$body.status" 2> >(redact >&2) &
  waiter=$!
  dev_docker_resume_signals
  await "[$marker] на push-b нет ожидающего long-poll" \
    metric_is "$b_obs" 'bsetup_push_connections{transport="longpoll"} 1'
  http_is 200 --max-time 5 -o /dev/null -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"$marker\",\"params\":{}}" "$pub" ||
    fail "[$marker] публикация на :$edge_pub не ответила 200 (POST не повторяем)"
  wait "$waiter" || status=$?
  waiter=''
  (( status == 0 )) && [[ $(< "$body.status") == 200 ]] || fail "[$marker] long-poll не ответил 200"
  grep -Fq "\"command\":\"$marker\"" "$body" || fail "[$marker] long-poll не вернул сообщение"
  echo "compose-ha: $marker — POST и long-poll ответили 200, сообщение получено"
}

delivery "$b_sub" ha-cross
await 'ha-cross не зафиксирован на издателе push-a' \
  metric_is "$a_obs" 'bsetup_push_publish_total{result="ok",tenant="default"} 1'
echo 'compose-ha: ha-cross — запись на push-a, подписка на push-b'
compose_command 60 stop push-a >/dev/null || fail 'не удалось остановить push-a'
await 'статистика публикации через nginx не вернула 200 после остановки push-a' ready "$pub"
echo "compose-ha: после stop push-a чтение статистики через :$edge_pub — 200"
delivery "$edge_sub" ha-push-failover

redis_cli() {
  compose_command "$probe_seconds" exec -T "$@"
}

replica_online() {
  local info
  info=$(redis_cli replica redis-cli INFO replication) &&
    grep -Fxq 'master_link_status:up' <<< "${info//$'\r'/}"
}

# Связь с мастером может уже работать, а будущий лидер Sentinel ещё не знает реплику.
sentinel_knows_replica() {
  redis_cli "$1" redis-cli -p 26379 --raw SENTINEL REPLICAS bspush |
    awk 'previous == "master-link-status" && $0 == "ok" { ready = 1 }
         { previous = $0 }
         END { exit !ready }'
}

master_addr() {
  redis_cli sentinel-1 redis-cli -p 26379 --raw SENTINEL get-master-addr-by-name bspush |
    awk 'NR == 1 && NF == 1 { host = $1 }
         NR == 2 && $1 ~ /^[0-9]+$/ { port = $1 }
         END { if (NR != 2 || host == "" || port == "") exit 1; print host ":" port }'
}

new_master() {
  after=$(master_addr) && [[ $after != "$before" ]]
}

push_b_start() {
  local id
  id=$(compose_command 5 ps -q push-b) && [[ -n $id ]] &&
    ha_command "$timer" -s KILL 5 docker inspect --format '{{.State.StartedAt}}' "$id"
}

await 'реплика Redis не связалась с мастером' replica_online
for sentinel in sentinel-1 sentinel-2 sentinel-3; do
  await "$sentinel не увидел подключённую реплику" sentinel_knows_replica "$sentinel"
done
before=$(master_addr) || fail 'Sentinel не назвал исходного мастера'
started=$(push_b_start) || fail 'не удалось прочитать время старта push-b'
echo "compose-ha: реплика Redis подключена и видна всем Sentinel, исходный мастер — $before"
compose_command 60 stop master >/dev/null || fail 'не удалось остановить Redis master'
await 'Sentinel не назвал нового мастера' new_master
await 'push-b /readyz не вернул 200 после смены мастера' ready "$ready_b"
[[ $(push_b_start) == "$started" ]] || fail 'push-b перезапустился при смене мастера'
echo "compose-ha: Sentinel $before → $after; /readyz — 200; push-b StartedAt не изменился: $started"
delivery "$edge_sub" ha-redis-failover
[[ $(push_b_start) == "$started" ]] || fail 'push-b перезапустился до финальной проверки доставки'
finished=1

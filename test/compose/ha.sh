#!/usr/bin/env bash
set +x
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/test/compose/blocks.sh"
doc="$root/site/content/docs/deployment/compose-ha.md"

fail() { printf 'compose-ha: ОТКАЗ: %s\n' "$*" >&2; exit 1; }
if (( $# > 1 )) || { (( $# == 1 )) && [[ -z $1 ]]; }; then
  fail 'использование: ha.sh [локальный-образ]'
fi
if (( $# == 1 )); then
  docker image inspect -- "$1" >/dev/null 2>&1 || fail "локальный образ $1 недоступен"
fi

timer=$(command -v timeout || command -v gtimeout) || fail 'нужен timeout или gtimeout'
for port in 18080 18082 19010 19091 19092; do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    fail "порт 127.0.0.1:$port уже занят"
  fi
done

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/bspush-ha-XXXXXX")
project="bspush-ha-$(printf '%s' "${work##*-}" | tr '[:upper:]' '[:lower:]')"
export BSPUSH_IMAGE="${1:-bsetup-pushd:$project}"
unset BSPUSH_TENANT_DEFAULT_KEY REDIS_DATA_PASSWORD REDIS_SENTINEL_PASSWORD
compose=(docker compose --env-file .env -f compose.yaml -p "$project")
active=0
image_build=''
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
    }
  '
}

compose_checked() {
  local seconds=$1
  shift
  "$timer" -s KILL "$seconds" "${compose[@]}" "$@" 2>&1 | redact >&2
}

cleanup() {
  local status=$?
  if [[ -n $waiter ]]; then
    kill "$waiter" 2>/dev/null || true
    wait "$waiter" 2>/dev/null || true
  fi
  if (( active )); then
    if (( status )); then
      compose_checked 10 logs --no-color --tail 40 || true
    fi
    compose_checked 60 down -v --remove-orphans || status=1
  fi
  if [[ $image_build == built ]] ||
    { [[ $image_build == attempted ]] && docker image inspect "$BSPUSH_IMAGE" >/dev/null 2>&1; }; then
    docker image rm "$BSPUSH_IMAGE" >/dev/null || status=1
  fi
  rm -rf -- "$work" || status=1
  if (( status == 0 )); then
    if [[ $image_build == built ]]; then
      echo "compose-ha: $project — контейнеры, сеть, тома, образ и временные файлы удалены"
    else
      echo "compose-ha: $project — контейнеры, сеть, тома и временные файлы удалены"
    fi
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cd "$work"
if (( $# == 1 )); then
  printf 'services:\n  push-a:\n    pull_policy: never\n  push-b:\n    pull_policy: never\n' > "$work/borrowed-image.yaml"
  compose+=(-f borrowed-image.yaml)
fi

existing=$(docker compose ls --all --filter "name=$project" --quiet)
[[ -z $existing ]] || fail "проект $project уже существует"
if (( $# == 0 )); then
  if docker image inspect "$BSPUSH_IMAGE" >/dev/null 2>&1; then
    fail "образ $BSPUSH_IMAGE уже существует"
  fi
fi

doc_block "$doc" yaml '# compose.yaml: демонстрационный кластер HA' > compose.yaml
doc_block "$doc" nginx '# nginx.conf: демонстрационный кластер HA' > nginx.conf
# Добавка сохраняет конечный перевод строки при подстановке команды.
nginx_config=$(cat nginx.conf && printf .)
export BSPUSH_NGINX_CONFIG="${nginx_config%.}"
key=$(openssl rand -hex 32)
data_password=$(openssl rand -hex 32)
sentinel_password=$(openssl rand -hex 32)
printf '%s\n' "BSPUSH_IMAGE=$BSPUSH_IMAGE" "BSPUSH_TENANT_DEFAULT_KEY=$key" \
  "REDIS_DATA_PASSWORD=$data_password" "REDIS_SENTINEL_PASSWORD=$sentinel_password" > .env
compose_checked 10 config --quiet || fail 'docker compose config отверг файл'
if (( $# == 0 )); then
  image_build=attempted
  (umask 022; make -C "$root" --no-print-directory package/docker IMAGE="$BSPUSH_IMAGE")
  image_build=built
fi
active=1
compose_checked 60 up -d --wait --wait-timeout 60 || fail 'стенд не поднялся за 60 с'
compose_checked 10 exec -T edge nginx -t || fail 'nginx отверг конфигурацию'

http() { curl --disable --noproxy '*' -sS "$@"; }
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

http_is() {
  local code
  code=$(http --max-time "$probe_seconds" -o /dev/null -w '%{http_code}' "$2" 2>/dev/null) &&
    [[ $code == "$1" ]]
}

metric_is() {
  local metrics
  metrics=$(http -f --max-time "$probe_seconds" "http://127.0.0.1:$1/metrics" 2>/dev/null) &&
    grep -Fxq "$2" <<< "$metrics"
}

ready_a=http://127.0.0.1:19091/readyz
ready_b=http://127.0.0.1:19092/readyz
await 'push-a /readyz не ответил 200' http_is 200 "$ready_a"
await 'push-b /readyz не ответил 200' http_is 200 "$ready_b"
http_is 404 http://127.0.0.1:18080/bitrix/pub/ || fail 'вход подписки не вернул 404 на /bitrix/pub/'
echo 'compose-ha: nginx -t — успешно; /readyz обоих узлов — 200; /bitrix/pub/ на 18080 — 404'

channel=ab000000000000000000000000000035
signature=$(printf '%s' "$channel" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}')
pub="http://127.0.0.1:19010/bitrix/pub/?CHANNEL_ID=$channel"

delivery() {
  local port=$1 marker=$2 code
  curl --disable --noproxy '*' -sS --max-time 60 -o poll.json -w '%{http_code}' \
    "http://127.0.0.1:$port/bitrix/sub/?CHANNEL_ID=$channel.$signature&revision=19" > poll.status &
  waiter=$!
  await "[$marker] на push-b нет ожидающего long-poll" \
    metric_is 19092 'bsetup_push_connections{transport="longpoll"} 1'
  code=$(http --max-time 5 -o /dev/null -w '%{http_code}' -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"$marker\",\"params\":{}}" "$pub") ||
    fail "[$marker] публикация не ответила (POST не повторяем)"
  [[ $code == 200 ]] || fail "[$marker] публикация ответила $code (POST не повторяем)"
  wait "$waiter" || fail "[$marker] long-poll не ответил"
  waiter=''
  [[ $(<poll.status) == 200 ]] || fail "[$marker] long-poll не вернул 200"
  grep -Fq "\"command\":\"$marker\"" poll.json || fail "[$marker] long-poll не вернул сообщение"
  echo "compose-ha: $marker — POST и long-poll ответили 200, сообщение получено"
}

delivery 18082 ha-cross
await 'ha-cross не зафиксирован на издателе push-a' \
  metric_is 19091 'bsetup_push_publish_total{result="ok",tenant="default"} 1'
echo 'compose-ha: ha-cross — запись на push-a, подписка на push-b'
compose_checked 60 stop push-a || fail 'не удалось остановить push-a'
await 'статистика публикации через nginx не вернула 200 после остановки push-a' http_is 200 "$pub"
echo 'compose-ha: после stop push-a чтение статистики через 19010 — 200'
delivery 18080 ha-push-failover

redis_cli() {
  "$timer" -s KILL "$probe_seconds" "${compose[@]}" exec -T "$@" 2>/dev/null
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
  id=$("$timer" -s KILL 5 "${compose[@]}" ps -q push-b) && [[ -n $id ]] &&
    "$timer" -s KILL 5 docker inspect --format '{{.State.StartedAt}}' "$id"
}

await 'реплика Redis не связалась с мастером' replica_online
for sentinel in sentinel-1 sentinel-2 sentinel-3; do
  await "$sentinel не увидел подключённую реплику" sentinel_knows_replica "$sentinel"
done
before=$(master_addr) || fail 'Sentinel не назвал исходного мастера'
started=$(push_b_start) || fail 'не удалось прочитать время старта push-b'
echo "compose-ha: реплика Redis подключена и видна всем Sentinel, исходный мастер — $before"
compose_checked 60 stop master || fail 'не удалось остановить Redis master'
await 'Sentinel не назвал нового мастера' new_master
await 'push-b /readyz не вернул 200 после смены мастера' http_is 200 "$ready_b"
[[ $(push_b_start) == "$started" ]] || fail 'push-b перезапустился при смене мастера'
echo "compose-ha: Sentinel $before → $after; /readyz — 200; push-b StartedAt не изменился: $started"
delivery 18080 ha-redis-failover
[[ $(push_b_start) == "$started" ]] || fail 'push-b перезапустился до финальной проверки доставки'

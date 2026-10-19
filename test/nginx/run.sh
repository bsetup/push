#!/usr/bin/env bash
# run.sh — граница доверия через nginx (шаг 17, ADR-0033, аудит П3-01).
#
#   test/nginx/run.sh                # make test/nginx
#
# nginx выбирает location по нормализованному пути, а дальше передаёт сырой
# request-target: /bitrix/pub/../rest/ попадает в открытый наружу location
# /bitrix/rest/, а сервер видел в нём доверенный /bitrix/pub/ — публикацию без
# подписи из интернета. Сценарий поднимает в одном контейнере nginx с конфигом
# из docs/deployment.md §5 и bsetup-pushd на пресете bitrix-env (его порты —
# это upstream'ы того же §5) и проверяет: обходы отвергает сам сервер (400 с
# его CORS-заголовком и пустым телом), а настоящие URL pull.js и PHP проходят и
# доставляют сообщение.
#
# Конфиг nginx извлекается из документа, а не копируется: блоки ```nginx
# узнаются по первой строке-комментарию. Подменяется одно — адрес listen
# внутреннего блока (10.0.0.5 в контейнере не поднять). Мобильные блоки §5 не
# берутся: им нужны сертификаты, а сами они сломаны до шага 26 (П6-07).
#
# Контейнер — ${BSPUSH_NGINX_PREFIX:-bspush-nginx}-edge, без сети (--network
# none: nginx и сервер говорят через loopback, запросы идут docker exec), и
# удаляется при любом исходе. Файлы попадают в него docker cp, а не монтированием:
# временный каталог macOS в виртуальную машину Docker не проброшен.
# BSPUSH_NGINX_BINARY — готовый бинарь linux вместо сборки (так тот же сценарий
# прогоняется против старого кода и показывает обход).
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
prefix=${BSPUSH_NGINX_PREFIX:-bspush-nginx}
image=${BSPUSH_NGINX_IMAGE:-nginx:1.26-alpine}
c="$prefix-edge"
work=$(mktemp -d)
key="nginx-probe-key"

cleanup() {
  docker rm -f "$c" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() { printf "nginx: ОТКАЗ: %b\n" "$*" >&2; [ -n "${logs:-}" ] && docker exec "$c" cat /tmp/push.log >&2 || true; exit 1; }

# block <первая строка> — содержимое блока ```nginx документа, начинающегося
# с этой строки. Нет блока — отказ: правка документа не должна молча сузить
# проверку.
block() {
  awk -v head="$1" '
    /^```nginx$/ { inside = 1; first = 1; buf = ""; next }
    inside && /^```$/ { if (hit) { printf "%s", buf; found = 1 } inside = 0; hit = 0; next }
    inside { if (first) { hit = ($0 == head); first = 0 } buf = buf $0 "\n" }
    END { exit found ? 0 : 1 }
  ' "$root/docs/deployment.md" || fail "в docs/deployment.md §5 нет блока «$1»"
}

http_block=$(block '# http { ... }')
external=$(block '# внешний server-блок портала (TLS-домен)')
internal=$(block '# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется' |
  sed -E 's/listen [0-9.]+:8895;/listen 8895;/')
grep -q 'listen 8895;' <<<"$internal" || fail "внутренний блок §5 не слушает :8895 — подменять нечего"

cat >"$work/nginx.conf" <<CONF
worker_processes 1;
error_log /dev/stderr warn;
pid /tmp/nginx.pid;
events { worker_connections 256; }
http {
access_log off;
$http_block
server {
listen 80;
server_name _;
$external
# Остальное — портал; в §5 его нет, и nginx отдавал бы свою страницу.
location / { return 404 "portal\n"; }
}
$internal
}
CONF

if [ -n "${BSPUSH_NGINX_BINARY:-}" ]; then
  cp "$BSPUSH_NGINX_BINARY" "$work/bsetup-pushd"
else
  arch=$(docker version --format '{{.Server.Arch}}')
  (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$work/bsetup-pushd" ./cmd/bsetup-pushd)
fi

docker rm -f "$c" >/dev/null 2>&1 || true
docker create --name "$c" --network none "$image" sh -c \
  "BX_PUSH_SECURITY_KEY=$key BSPUSH_STORE_DSN=/tmp/store.db /opt/bsetup-pushd serve -config /opt/push.toml >/tmp/push.log 2>&1 & exec nginx -c /opt/nginx.conf -g 'daemon off;'" >/dev/null
docker cp "$work/bsetup-pushd" "$c:/opt/bsetup-pushd" >/dev/null
docker cp "$work/nginx.conf" "$c:/opt/nginx.conf" >/dev/null
docker cp "$root/configs/bitrix-env.toml" "$c:/opt/push.toml" >/dev/null
docker start "$c" >/dev/null
logs=1

ready=""
for _ in $(seq 1 60); do
  code=$(docker exec "$c" curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1/server-stat/ || true)
  [ "$code" = 200 ] && { ready=1; break; }
  sleep 0.5
done
[ -n "$ready" ] || fail "сервер за nginx не ответил на /server-stat/"
echo "nginx: $(docker exec "$c" nginx -v 2>&1), конфиг §5 принят, сервер отвечает"

sign() { printf '%s' "$1" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}'; }
priv=aa000000000000000000000000000017
other=bb000000000000000000000000000017
pull_ids="$priv.$(sign "$priv")%2F$other.$(sign "$other")"

# call <метод> <url> [аргументы curl] — код, заголовки и тело ответа из
# контейнера. --path-as-is: иначе curl сам нормализует «..» и обхода не будет.
call() {
  local method=$1 url=$2
  shift 2
  docker exec "$c" sh -c 'curl -s --path-as-is -X "$0" -D /tmp/h -o /tmp/b -w "%{http_code}" "$@"; echo; cat /tmp/h; echo ---; cat /tmp/b' \
    "$method" "$url" "$@"
}

# refused <что> <ответ call> — отказ самого сервера: 400 с его CORS-заголовком
# (у собственного 400 nginx его нет) и пустым телом (у прикладного 40xx оно
# есть — «4017: …» значило бы, что запрос дошёл до маршрута).
refused() {
  local what=$1 out=$2
  [ "$(head -1 <<<"$out")" = 400 ] || fail "$what: код $(head -1 <<<"$out") вместо 400; ответ:\n$out"
  grep -qi '^Access-Control-Allow-Origin: \*' <<<"$out" || fail "$what: 400 без CORS — ответил не сервер:\n$out"
  [ -z "$(sed -n '/^---$/,$p' <<<"$out" | tail -n +2)" ] || fail "$what: тело непустое — запрос дошёл до маршрута:\n$out"
  echo "nginx: $what → 400 от сервера"
}

# Обходы: каждый nginx отправляет в открытый наружу location, а сервер обязан
# отвергнуть сам. Без исправления POST дают 200 и публикацию без подписи, а
# GET — статистику присутствия доверенного маршрута.
for path in "/bitrix/pub/../rest/" "/bitrix/pub/%2e%2e/rest/" "/bitrix/pub//../../bitrix/rest/"; do
  refused "POST $path" "$(call POST "http://127.0.0.1$path?CHANNEL_ID=$priv" -H 'message-expiry: 3600' \
    --data-binary '{"probe":"обход"}')"
done
refused "GET /bitrix/pub/../../server-stat/" "$(call GET "http://127.0.0.1/bitrix/pub/../../server-stat/?CHANNEL_ID=$priv")"

out=$(call GET "http://127.0.0.1/bitrix/pub/../subws/?CHANNEL_ID=$pull_ids" -H 'Upgrade: websocket' \
  -H 'Connection: Upgrade' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Version: 13')
[ "$(head -1 <<<"$out")" = 400 ] || fail "апгрейд на /bitrix/pub/../subws/ не отвергнут:\n$out"
grep -q '^Bad Request$' <<<"$out" || fail "апгрейд: отказ не сырой «Bad Request»:\n$out"
echo "nginx: апгрейд на /bitrix/pub/../subws/ → сырой 400"

# Настоящие URL: PHP публикует на внутренний блок с «/» в CHANNEL_ID как
# есть, pull.js подписывается с encodeURIComponent — «%2F» в query.
out=$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv/$other" -H 'message-expiry: 3600' \
  --data-binary '{"module_id":"probe","command":"legit","params":{}}')
[ "$(head -1 <<<"$out")" = 200 ] || fail "публикация PHP не принята:\n$out"
echo "nginx: POST /bitrix/pub/?CHANNEL_ID=a/b (PHP) → 200"

out=$(call GET "http://127.0.0.1/bitrix/sub/?CHANNEL_ID=$pull_ids&mid=00000000010000000000000000&revision=19" --max-time 50)
[ "$(head -1 <<<"$out")" = 200 ] || fail "докачка pull.js не ответила 200:\n$out"
grep -q '"command":"legit"' <<<"$out" || fail "докачка pull.js не вернула публикацию PHP:\n$out"
if grep -q 'обход' <<<"$out"; then fail "в канале есть сообщение обхода — его опубликовал доверенный маршрут:\n$out"; fi
echo "nginx: GET /bitrix/sub/?CHANNEL_ID=…%2F… (pull.js) → 200, доставлена публикация PHP, обходов в канале нет"

out=$(call GET "http://127.0.0.1/bitrix/subws/?CHANNEL_ID=$pull_ids&revision=19" --max-time 2 -H 'Upgrade: websocket' \
  -H 'Connection: Upgrade' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Version: 13' || true)
[ "$(head -1 <<<"$out")" = 101 ] || fail "апгрейд pull.js не дал 101:\n$out"
echo "nginx: GET /bitrix/subws/?CHANNEL_ID=…%2F… (pull.js) → 101"

echo "nginx: граница доверия держит"

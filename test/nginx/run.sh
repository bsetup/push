#!/usr/bin/env bash
# run.sh — bsetup-pushd за nginx (ADR-0033).
#
#   test/nginx/run.sh                # make test/nginx
#
# Два сценария в одном контейнере с nginx и bsetup-pushd в раскладке пакета:
# /opt/push/config.toml — conffile build/package/config/config.toml, рядом
# conf.d/ и tenants.d/default.toml с порталом default, как после postinst.
#
#   docs       — конфиг из site/content/docs/deployment/nginx.md перед конфигурацией пакета
#                как есть: upstream'ы — её пара 8010 и 9010. Блоки ```nginx
#                извлекаются из документа по первой строке-комментарию, а не
#                копируются; подменяется одно — адрес listen внутреннего блока
#                (10.0.0.5 в контейнере не поднять). Проверяется nginx -t и
#                каждый блок: pull.js и PHP через домен портала, мобильные
#                8893/8894 и внутренний 8895 доходят до процесса; обходы «..»
#                nginx нормализует сам (путь в proxy_pass) и публикацией они не
#                становятся; X-Forwarded-For несёт адрес клиента; тело сверх
#                max_payload отвергает процесс, а не nginx. Портал default —
#                basic: PHP публикует на 8895 с логином и паролем (curl -u), без
#                них и с чужими — отказ процесса 4026 и 4036. Рядом с блоками
#                документа — свой server на 8896: nginx, который не передаёт
#                Host, дописывает префикс /default/ в proxy_pass (ADR-0078,
#                п. 8), и запрос доходит до арендатора префикса.
#   bitrix-env — конфиг, который ставит роль push-server bitrix-env
#                (test/nginx/bitrix-env*.conf), перед конфигурацией пакета с
#                фрагментом configs/conf.d/bitrix-env.toml в conf.d (восемь
#                портов оригинала); процесс перезапускается с ним
#                (site/content/docs/deployment/migration.md). Regex-location без пути в proxy_pass
#                передают сырой request-target, и обходы обязан отвергнуть сам
#                процесс: 400 с его CORS и пустым телом.
#
# Контейнер — ${BSPUSH_NGINX_PREFIX:-bspush-nginx}-edge, без сети (--network
# none: nginx и процесс говорят через loopback, запросы идут docker exec), и
# удаляется при любом исходе. Файлы попадают в него docker cp, а не
# монтированием: временный каталог macOS в виртуальную машину Docker не
# проброшен. BSPUSH_NGINX_BINARY — готовый бинарь linux вместо сборки; так
# сценарий прогоняется против бинаря без ADR-0033, и обход «..» проходит.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
prefix=${BSPUSH_NGINX_PREFIX:-bspush-nginx}
image=${BSPUSH_NGINX_IMAGE:-nginx:1.26-alpine}
c="$prefix-edge"
work=$(mktemp -d)
key="nginx-probe-key"
secret="nginx-probe-publish-secret-0123456789"

cleanup() {
  docker rm -fv "$c" >/dev/null 2>&1 || true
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
  ' "$root/site/content/docs/deployment/nginx.md" || fail "в site/content/docs/deployment/nginx.md нет блока «$1»"
}

http_block=$(block '# http { ... }')
subscrider=$(block '# bx/conf/im_subscrider.conf: подписка и /bitrix/rest/ — в server-блок портала и в 8893/8894')
portal=$(block '# server-блок портала (TLS-домен): подписка и /bitrix/rest/ — и ничего доверенного')
mobile=$(block '# мобильные порты 8893/8894: тот же набор location, остальное — запрещено')
internal=$(block '# внутренний server-блок: только сеть web-узлов портала, наружу не публикуется' |
  sed -E 's/listen [0-9.]+:8895;/listen 8895;/')
grep -q 'listen 8895;' <<<"$internal" || fail "внутренний блок §5 не слушает :8895 — подменять нечего"

wrap() { printf 'worker_processes 1;\nerror_log /dev/stderr warn;\npid /tmp/nginx.pid;\nevents { worker_connections 256; }\nhttp {\naccess_log off;\n%s\n}\n' "$1"; }
# Префикс арендатора в proxy_pass (ADR-0078, п. 8): location без Host
# портала, nginx сам заменяет путь location путём с /default/ впереди.
prefixed='# nginx без Host портала: префикс арендатора /default/ дописывает proxy_pass
server {
    listen 8896;
    location /bitrix/sub/ {
        proxy_pass http://127.0.0.1:8010/default/bitrix/sub/;
    }
    location /bitrix/subws/ {
        proxy_pass http://127.0.0.1:8010/default/bitrix/subws/;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
    }
}'
wrap "$http_block
$portal
$mobile
$internal
$prefixed" >"$work/docs.conf"
printf '%s' "$subscrider" >"$work/docs-im_subscrider.conf"
wrap "include /etc/nginx/bitrix-env.conf;" >"$work/bitrix-env-main.conf"

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=portal.example.com \
  -keyout "$work/tls.key" -out "$work/tls.crt" >/dev/null 2>&1 || fail "openssl не выписал сертификат"

if [ -n "${BSPUSH_NGINX_BINARY:-}" ]; then
  cp "$BSPUSH_NGINX_BINARY" "$work/bsetup-pushd"
else
  arch=$(docker version --format '{{.Server.Arch}}')
  (cd "$root" && GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$work/bsetup-pushd" ./cmd/bsetup-pushd)
fi

# Раскладка пакета: ключ портала — в tenants.d/default.toml, как его пишет
# postinst, и способ защиты публикации basic с секретом (ADR-0075); база — в
# /tmp, каталога /var/lib/bsetup-pushd в образе nginx нет.
mkdir -p "$work/push/conf.d" "$work/push/tenants.d"
cp "$root/build/package/config/config.toml" "$work/push/config.toml"
printf '[[tenant]]\nid = "default"\nkey = "%s"\npublish_auth = "basic"\npublish_secret = "%s"\n' "$key" "$secret" \
  >"$work/push/tenants.d/default.toml"

docker rm -fv "$c" >/dev/null 2>&1 || true
docker create --name "$c" --network none "$image" sleep 100000 >/dev/null
docker cp "$work/bsetup-pushd" "$c:/opt/bsetup-pushd" >/dev/null
docker cp "$work/push" "$c:/opt/push" >/dev/null
docker start "$c" >/dev/null
docker exec "$c" mkdir -p /etc/nginx/bx/conf /etc/nginx/tls
for f in docs.conf docs-im_subscrider.conf bitrix-env-main.conf; do docker cp "$work/$f" "$c:/etc/nginx/$f" >/dev/null; done
docker cp "$root/test/nginx/bitrix-env.conf" "$c:/etc/nginx/bitrix-env.conf" >/dev/null
docker cp "$work/tls.crt" "$c:/etc/nginx/tls/portal.example.com.crt" >/dev/null
docker cp "$work/tls.key" "$c:/etc/nginx/tls/portal.example.com.key" >/dev/null
logs=1

# use <docs|bitrix-env> — nginx с конфигом сценария: nginx -t, затем запуск
# вместо прежнего. im_subscrider.conf у сценариев свой, путь у них один.
use() {
  local main
  case $1 in
    docs) main=/etc/nginx/docs.conf; docker exec "$c" cp /etc/nginx/docs-im_subscrider.conf /etc/nginx/bx/conf/im_subscrider.conf ;;
    bitrix-env) main=/etc/nginx/bitrix-env-main.conf
      docker cp "$root/test/nginx/bitrix-env-im_subscrider.conf" "$c:/etc/nginx/bx/conf/im_subscrider.conf" >/dev/null ;;
  esac
  docker exec "$c" sh -c 'if [ -f /tmp/nginx.pid ]; then kill -QUIT "$(cat /tmp/nginx.pid)"; while [ -f /tmp/nginx.pid ]; do sleep 0.1; done; fi'
  local out
  out=$(docker exec "$c" nginx -t -c "$main" 2>&1) || fail "nginx -t отверг конфиг сценария $1:\n$out"
  echo "nginx: [$1] nginx -t: конфиг принят"
  docker exec "$c" nginx -c "$main"
}

# serve <docs|bitrix-env> — процесс на раскладке сценария: прежний процесс
# останавливается SIGTERM, у bitrix-env в conf.d кладётся фрагмент. Готовность
# — /readyz служебного слушателя (127.0.0.1:9090): его адрес открывается после
# слушателей маршрутов, и 200 значит, что те уже принимают соединения, а
# хранилище открыто.
serve() {
  # Прежний процесс ждут не дольше 10 с: остановка укладывается в
  # server.shutdown_timeout (5s в этом запуске), а зависший процесс иначе
  # держал бы прогон вечно.
  docker exec "$c" sh -c 'if [ -f /tmp/push.pid ]; then pid=$(cat /tmp/push.pid); kill "$pid"; i=0
    while kill -0 "$pid" 2>/dev/null; do i=$((i + 1)); [ "$i" -le 100 ] || exit 1; sleep 0.1; done
    rm -f /tmp/push.pid; fi' || fail "[$1] прежний сервер не остановился за 10 с"
  case $1 in
    docs) docker exec "$c" rm -f /opt/push/conf.d/bitrix-env.toml ;;
    bitrix-env) docker cp "$root/configs/conf.d/bitrix-env.toml" "$c:/opt/push/conf.d/bitrix-env.toml" >/dev/null ;;
  esac
  docker exec -d "$c" sh -c 'echo $$ >/tmp/push.pid; BSPUSH_STORE_DSN=/tmp/store.db BSPUSH_SERVER_SHUTDOWN_DELAY=0s BSPUSH_SERVER_SHUTDOWN_TIMEOUT=5s \
    exec /opt/bsetup-pushd serve -config /opt/push/config.toml >/tmp/push.log 2>&1'
  local ready=""
  for _ in $(seq 1 60); do
    docker exec "$c" sh -c 'curl -sf -o /dev/null http://127.0.0.1:9090/readyz' && { ready=1; break; }
    sleep 0.5
  done
  [ -n "$ready" ] || fail "[$1] сервер не ответил 200 на /readyz"
  echo "nginx: [$1] сервер на раскладке пакета$([ "$1" = bitrix-env ] && echo " с фрагментом bitrix-env") отвечает"
}
echo "nginx: $(docker exec "$c" nginx -v 2>&1)"

sign() { printf '%s' "$1" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}'; }
ws=(-H 'Upgrade: websocket' -H 'Connection: Upgrade' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Version: 13')

# call <метод> <url> [аргументы curl] — код, заголовки и тело ответа из
# контейнера. --path-as-is: иначе curl сам нормализует «..» и обхода не будет.
call() {
  local method=$1 url=$2
  shift 2
  docker exec "$c" sh -c 'curl -sk --path-as-is -X "$0" -D /tmp/h -o /tmp/b -w "%{http_code}" "$@"; echo; cat /tmp/h; echo ---; cat /tmp/b' \
    "$method" "$url" "$@"
}
code() { head -1 <<<"$1"; }
body() { sed -n '/^---$/,$p' <<<"$1" | tail -n +2; }
expect() { [ "$(code "$3")" = "$2" ] || fail "$1: код $(code "$3") вместо $2; ответ:\n$3"; echo "nginx: $1 → $2"; }

source "$root/test/nginx/scenarios.sh"
scenario_docs
scenario_bitrix_env
echo "nginx: оба конфига держат границу доверия и доводят клиентов до сервера"

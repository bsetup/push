#!/usr/bin/env bash
# image.sh — проверка собранного образа bsetup-pushd (make test/image, job
# image в CI). Проверяется:
#   - версия, метки, пользователь, сигнал остановки, лицензии, раскладка conf.d
#     и tenants.d;
#   - ключ портала: без него контейнер не стартует, с ключом переменной и из
#     смонтированного файла (Docker secret) стартует; docker kill -s HUP
#     перечитывает файл ключа без перезапуска; арендаторы из таблицы SQLite
#     обходятся без ключа файла;
#   - слушатель TLS с парой каталогом: docker kill -s HUP меняет пару без
#     перезапуска; публикация basic с секретом из файла;
#   - облачный процесс: подписка и подписанная публикация через префикс /<id>/;
#   - пробы работающего контейнера, публикация снаружи и мягкая остановка.
#
#   test/acceptance/image.sh bsetup-pushd:local 1.0.0-rc.1
#
# Контейнеры временные: ${BSPUSH_CI_PREFIX:-bspush-acceptance}-image*, порты
# только на 127.0.0.1 хоста со случайным номером; контейнеры удаляются вместе с
# томами в любом исходе. Каталог секрета лежит в .cache/ репозитория:
# временный каталог macOS Docker Desktop не монтирует. Каждая проверка печатает
# OK или FAIL, любой FAIL — код 1.
set -euo pipefail

image=${1:?образ}
version=${2:?ожидаемая версия}
root=$(cd "$(dirname "$0")/../.." && pwd)
prefix="${BSPUSH_CI_PREFIX:-bspush-acceptance}-image"
key=imagekeyimagekeyimagekey0123456789
publish_secret=imagepublishsecretimagepublish0123456789
cloud_key=imagecloudkeyimagecloudkeyimagecloud0123456789
file_key=imagefilekeyimagefilekey0123456789
file_key2=imagefilekeyrotatedimagefilekey0123456789
sql_key=imagesqlkeyimagesqlkeyimagesql0123456789
channel=0123456789abcdef0123456789abcdef
work="" secrets=""
failures=0

# Уборка ставится до первого каталога: оборванный между mktemp прогон не
# оставляет ни временного каталога, ни каталога секрета в .cache/.
cleanup() {
  docker rm -fv "$prefix" "$prefix-files" "$prefix-nokey" "$prefix-secret" "$prefix-sql" "$prefix-tls" "$prefix-cloud" \
    >/dev/null 2>&1 || true
  rm -rf ${work:+"$work"} ${secrets:+"$secrets"}
}
trap cleanup EXIT
work=$(mktemp -d)
mkdir -p "$root/.cache"
secrets=$(mktemp -d "$root/.cache/image-secrets.XXXXXX")

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }
expect() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: «$2», ожидалось «$3»"; fi; }
# attempt <описание> <команда…> — OK, если команда на хосте успешна.
attempt() { local what=$1; shift; if "$@"; then ok "$what"; else fail "$what"; fi; }
# eventually <секунды> <команда…> — ждёт, пока команда на хосте не станет
# успешной, вместо фиксированного sleep.
eventually() {
  local deadline=$((SECONDS + $1)); shift
  until "$@"; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}

port() { docker port "$1" "$2/tcp" | head -1; }
probe() { curl -sf -m 2 --retry 20 --retry-delay 1 --retry-all-errors "$@" >/dev/null; }
sign() { printf %s "$2" | openssl dgst -sha1 -hmac "$1" | awk '{print $NF}'; }

# suburl <контейнер> — адрес подписки контейнера: TLS на 8443, если он
# опубликован (самоподписанная пара — curl -k), иначе HTTP на 8080.
suburl() {
  if docker port "$1" 8443/tcp >/dev/null 2>&1; then echo "https://$(port "$1" 8443)"; else echo "http://$(port "$1" 8080)"; fi
}

# delivered <описание> <контейнер> <ключ> [логин:пароль] — с хоста:
# публикация на 9010 контейнера доходит до подписки с подписью ключом, из
# истории по курсору; логин Basic предъявляет только публикация (FR-60).
# Ответ читается целиком, а не в grep -q: под pipefail ранний выход grep
# оборвал бы curl.
probes=0
delivered() {
  local what=$1 c=$2 k=$3 out="" auth=()
  [ -z "${4:-}" ] || auth=(-u "$4")
  probes=$((probes + 1))
  if curl -sf -m 2 "${auth[@]+"${auth[@]}"}" -X POST -H 'message-expiry: 3600' \
       --data-binary "{\"module_id\":\"probe\",\"command\":\"probe-$probes\",\"params\":{}}" \
       "http://$(port "$c" 9010)/bitrix/pub/?CHANNEL_ID=$channel" >/dev/null; then
    out=$(curl -sk -m 5 "$(suburl "$c")/bitrix/sub/?CHANNEL_ID=$channel.$(sign "$k" "$channel")&mid=00000000010000000000000000&revision=19" || true)
  fi
  if grep -q "\"command\":\"probe-$probes\"" <<<"$out"; then ok "$what"; else fail "$what: «${out:0:120}»"; fi
}

# refused <описание> <контейнер> <ключ> — подпись ключом не сходится: 400 с
# кодом 4010. Сошедшаяся подпись без курсора встала бы в долгий опрос.
refused() {
  local what=$1 out
  out=$(curl -s -m 5 -w ' %{http_code}' "http://$(port "$2" 8080)/bitrix/sub/?CHANNEL_ID=$channel.$(sign "$3" "$channel")&revision=19" || true)
  if [[ $out == 4010* && $out == *" 400" ]]; then ok "$what"; else fail "$what: «${out}»"; fi
}

# answered <описание> <код> <ответ curl -w ' %{http_code}'> — отказ процесса:
# 400 и прикладной код в начале тела (4026 — нет верного пароля или подписи).
answered() {
  if [[ $3 == "$2: "* && $3 == *" 400" ]]; then ok "$1"; else fail "$1: «$3»"; fi
}

# served <порт хоста> — серийный номер сертификата, который слушатель TLS
# отдаёт новому рукопожатию; файл пары — того же openssl хоста.
served() { openssl s_client -connect "$1" -servername localhost </dev/null 2>/dev/null | openssl x509 -noout -serial 2>/dev/null || true; }
serves() { [ "$(served "$1")" = "$2" ]; }
serial_of() { openssl x509 -noout -serial -in "$1"; }
# issue <каталог> — самоподписанная пара на localhost во временных именах
# каталога и mv: каждый файл подменяется атомарно, а HUP посылают после обоих mv.
issue() {
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
    -keyout "$1/.privkey.pem.new" -out "$1/.fullchain.pem.new" >/dev/null 2>&1 &&
    chmod 0644 "$1/.privkey.pem.new" "$1/.fullchain.pem.new" &&
    mv -f "$1/.privkey.pem.new" "$1/privkey.pem" && mv -f "$1/.fullchain.pem.new" "$1/fullchain.pem"
}

exited() { [ "$(docker inspect -f '{{.State.Running}}' "$1")" = false ]; }
reloaded() { # в журнале контейнера — запись о перечитывании, изменившем default
  local logs
  logs=$(docker logs "$1" 2>&1)
  grep -q '"msg":"конфигурация перечитана".*"changed":\["default"\]' <<<"$logs"
}

echo "== образ $image"
expect "bsetup-pushd version" "$(docker run --rm --network none --name "$prefix" "$image" version)" "$version"
expect "метка версии" "$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.version"}}' "$image")" "$version"
expect "метка документации" \
  "$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.documentation"}}' "$image")" \
  "https://github.com/bsetup/push/blob/main/site/content/docs/deployment/README.md"
revision=$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$image")
if [[ $revision =~ ^[0-9a-f]{40}$ ]]; then ok "метка коммита: $revision"; else fail "метка коммита: «${revision}»"; fi
expect "пользователь" "$(docker image inspect -f '{{.Config.User}}' "$image")" "65532"
expect "сигнал остановки" "$(docker image inspect -f '{{.Config.StopSignal}}' "$image")" "SIGTERM"
expect "томов не объявлено" "$(docker image inspect -f '{{len .Config.Volumes}}' "$image")" "0"

docker create --name "$prefix-files" "$image" >/dev/null
for f in LICENSE THIRD_PARTY_LICENSES; do
  if docker cp "$prefix-files:/usr/share/doc/bsetup-pushd/$f" "$work/$f" >/dev/null 2>&1 && [ -s "$work/$f" ]; then
    ok "лицензия $f в образе"
  else
    fail "лицензия $f в образе"
  fi
done
# Раскладка пакета: пустой conf.d и портал default без ключа в tenants.d —
# ключ задаёт переменная BSPUSH_TENANT_DEFAULT_KEY или …_KEY_FILE.
if docker cp "$prefix-files:/etc/bsetup-pushd/conf.d" "$work/conf.d" >/dev/null 2>&1 && [ -z "$(ls -A "$work/conf.d")" ]; then
  ok "пустой /etc/bsetup-pushd/conf.d в образе"
else
  fail "пустой /etc/bsetup-pushd/conf.d в образе"
fi
if docker cp "$prefix-files:/etc/bsetup-pushd/tenants.d/default.toml" "$work/default.toml" >/dev/null 2>&1 &&
   grep -qx 'id = "default"' "$work/default.toml" && grep -qx 'key = ""' "$work/default.toml"; then
  ok "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
else
  fail "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
fi
docker rm -fv "$prefix-files" >/dev/null

echo "== без ключа портала контейнер не стартует (ADR-0006)"
docker run -d --name "$prefix-nokey" --network none "$image" >/dev/null || fail "docker run без ключа"
if eventually 20 exited "$prefix-nokey"; then
  code=$(docker inspect -f '{{.State.ExitCode}}' "$prefix-nokey")
  if [ "$code" != 0 ]; then ok "контейнер завершился с кодом $code"; else fail "контейнер без ключа завершился с кодом 0"; fi
else
  fail "контейнер без ключа работает через 20 с"
fi
refusal=$(docker logs "$prefix-nokey" 2>&1 || true)
if grep -qF /etc/bsetup-pushd/tenants.d/default.toml <<<"$refusal" &&
   grep -Eq 'BSPUSH_TENANT_DEFAULT_KEY([^_]|$)' <<<"$refusal" && grep -qF BSPUSH_TENANT_DEFAULT_KEY_FILE <<<"$refusal"; then
  ok "отказ называет файл портала и обе переменные ключа"
else
  fail "отказ называет файл портала и обе переменные ключа:"; printf '%s\n' "$refusal" | tail -5
fi
docker rm -fv "$prefix-nokey" >/dev/null

echo "== смонтированный конфиг образ не трогает"
# cluster.toml — pub на 10.0.1.10:9000 вторым слушателем. Переменная
# адреса слушателя по индексу передвинула бы его на 9010; config печатает
# разрешившиеся адреса без сети и без биндинга. Файлы приезжают docker cp,
# а не монтированием: временный каталог macOS в Docker не проброшен. Ключей
# арендаторов в пресете нет: их, как и пользователя, передают переменные
# BSPUSH_TENANT_<ID>_KEY (site/content/docs/configuration/params.md, «Переменные окружения»).
mkdir -p "$work/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -keyout "$work/tls/privkey.pem" -out "$work/tls/fullchain.pem" >/dev/null 2>&1
chmod 0644 "$work/tls/privkey.pem"
docker create --name "$prefix-files" --network none \
  -e BSPUSH_TENANT_PORTAL_A_KEY="$key-a" -e BSPUSH_TENANT_PORTAL_B_KEY="$key-b" \
  "$image" config -config /etc/bsetup-pushd/config.toml >/dev/null
docker cp "$root/configs/cluster.toml" "$prefix-files:/etc/bsetup-pushd/config.toml" >/dev/null
docker cp "$work/tls" "$prefix-files:/etc/bsetup-pushd/tls" >/dev/null
resolved=$(docker start -a "$prefix-files" 2>&1 || true)
docker rm -fv "$prefix-files" >/dev/null
if grep -q '^listener\[1\]: 10.0.1.10:9000 — pub, rest$' <<<"$resolved"; then
  ok "pub смонтированного cluster.toml остался на 10.0.1.10:9000"
else
  fail "pub смонтированного cluster.toml переехал:"; printf '%s\n' "$resolved"
fi
if grep -q '^observability: 0.0.0.0:9090$' <<<"$resolved"; then ok "служебный адрес образа — 0.0.0.0:9090"; else fail "служебный адрес образа"; fi
# Два арендатора пресета объявляют способ защиты публикации — без него
# конфигурацию отвергла бы проверка (FR-62).
if grep -q '^арендатор portal-a: .*публикация network$' <<<"$resolved" &&
   grep -q '^арендатор portal-b: .*публикация network$' <<<"$resolved"; then
  ok "оба арендатора cluster.toml объявляют publish_auth = network"
else
  fail "оба арендатора cluster.toml объявляют publish_auth:"; printf '%s\n' "$resolved"
fi

echo "== ключ портала из смонтированного файла (BSPUSH_TENANT_DEFAULT_KEY_FILE, ADR-0069)"
# Секрет — каталог, смонтированный только на чтение, как /run/secrets у
# Docker; файл ключа — 0644 владельца хоста, и пользователь образа 65532
# читает его правами «прочих».
printf '%s\n' "$file_key" >"$secrets/default-key"
chmod 0755 "$secrets"
chmod 0644 "$secrets/default-key"
docker run -d --name "$prefix-secret" -e BSPUSH_TENANT_DEFAULT_KEY_FILE=/run/secrets/default-key \
  -v "$secrets:/run/secrets:ro" -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null ||
  fail "docker run с ключом из файла"
attempt "/readyz: контейнер с ключом из файла стартовал" probe "http://$(port "$prefix-secret" 9090)/readyz"
delivered "ключ из файла подписывает подписку" "$prefix-secret" "$file_key"

echo "== docker kill -s HUP перечитывает файл ключа без перезапуска (ADR-0070)"
started=$(docker inspect -f '{{.State.StartedAt}}' "$prefix-secret" || true)
printf '%s\n' "$file_key2" >"$secrets/default-key"
docker kill -s HUP "$prefix-secret" >/dev/null || fail "docker kill -s HUP"
attempt "в журнале — перечитывание, изменившее портал default" eventually 10 reloaded "$prefix-secret"
expect "контейнер не перезапускался" \
  "$(docker inspect -f '{{.State.Running}} {{.State.StartedAt}} {{.RestartCount}}' "$prefix-secret" || true)" "true $started 0"
delivered "новый ключ файла подписывает" "$prefix-secret" "$file_key2"
refused "прежний ключ файла отвергнут — 4010" "$prefix-secret" "$file_key"
docker rm -fv "$prefix-secret" >/dev/null

echo "== слушатель TLS 8443 с парой каталогом: docker kill -s HUP меняет пару (FR-63); basic с секретом из файла (FR-60)"
# Пара — каталог, смонтированный только на чтение: файл, смонтированный
# поодиночке, атомарную замену (mv) внутри контейнера не увидел бы. Слушатель
# подписки переезжает на 8443 с TLS переменными BSPUSH_LISTENER_0_*; секрет
# публикации — файл каталога секретов, как ключ выше.
tlsdir="$secrets/tls"
mkdir -p "$tlsdir" && chmod 0755 "$tlsdir"
printf '%s\n' "$publish_secret" >"$secrets/default-publish"
chmod 0644 "$secrets/default-publish"
if ! issue "$tlsdir"; then
  fail "начальная пара TLS не выписана"
elif docker run -d --name "$prefix-tls" -e BSPUSH_TENANT_DEFAULT_KEY="$key" \
     -e BSPUSH_TENANT_DEFAULT_PUBLISH_AUTH=basic -e BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE=/run/secrets/default-publish \
     -e BSPUSH_LISTENER_0_ADDRESS=0.0.0.0:8443 -e BSPUSH_LISTENER_0_TLS_CERT_FILE=/etc/bsetup-pushd/tls/fullchain.pem \
     -e BSPUSH_LISTENER_0_TLS_KEY_FILE=/etc/bsetup-pushd/tls/privkey.pem \
     -v "$secrets:/run/secrets:ro" -v "$tlsdir:/etc/bsetup-pushd/tls:ro" \
     -p 127.0.0.1::8443 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null; then
  attempt "/readyz: контейнер со слушателем TLS стартовал" probe "http://$(port "$prefix-tls" 9090)/readyz"
  serial_a=$(serial_of "$tlsdir/fullchain.pem")
  expect "8443 отдаёт пару каталога" "$(served "$(port "$prefix-tls" 8443)")" "$serial_a"
  delivered "публикация логином default с паролем из файла доходит до подписки по TLS" "$prefix-tls" "$key" "default:$publish_secret"
  answered "публикация без пароля — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -X POST --data-binary '{}' "http://$(port "$prefix-tls" 9010)/bitrix/pub/?CHANNEL_ID=$channel" || true)"
  answered "публикация с чужим паролем — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -u "default:$file_key" -X POST --data-binary '{}' "http://$(port "$prefix-tls" 9010)/bitrix/pub/?CHANNEL_ID=$channel" || true)"
  started=$(docker inspect -f '{{.State.StartedAt}}' "$prefix-tls" || true)
  issue "$tlsdir" || fail "новая пара не выписана"
  serial_b=$(serial_of "$tlsdir/fullchain.pem")
  docker kill -s HUP "$prefix-tls" >/dev/null || fail "docker kill -s HUP"
  if [ "$serial_a" != "$serial_b" ] && eventually 10 serves "$(port "$prefix-tls" 8443)" "$serial_b"; then
    ok "после HUP 8443 отдаёт новую пару"
  else
    fail "после HUP 8443 отдаёт новую пару: «$(served "$(port "$prefix-tls" 8443)")», ожидалось «$serial_b»"
  fi
  expect "контейнер не перезапускался" \
    "$(docker inspect -f '{{.State.Running}} {{.State.StartedAt}} {{.RestartCount}}' "$prefix-tls" || true)" "true $started 0"
  if docker logs "$prefix-tls" 2>&1 | grep -q '"msg":"пара TLS перечитана".*"changed":true'; then
    ok "журнал: «пара TLS перечитана», пара сменилась"
  else
    fail "журнал: «пара TLS перечитана», пара сменилась"
  fi
  delivered "после подмены пары публикация доходит" "$prefix-tls" "$key" "default:$publish_secret"
else
  fail "контейнер со слушателем TLS не запущен"
fi
docker rm -fv "$prefix-tls" >/dev/null 2>&1 || true

echo "== облачный режим: подписка и подписанная публикация через префикс /default/ (FR-61, FR-65)"
# clientId облачного портала — getPublicHashKey(): md5('BITRIX'.ключ
# лицензии.'LICENCE') (ADR-0076). Пути облачного режима идут от корня: портал
# строит их из shared_server_address = <хост>/default строкой (ADR-0076,
# ADR-0078). Публикация подписана ключом тела (схема №4) и несёт clientId
# первым параметром, как Config::getPublishUrl (pull 26.100,
# lib/config.php:197-216).
client_id=$(printf %s "BITRIXimage-licence-keyLICENCE" | openssl dgst -md5 | awk '{print $NF}')
if docker run -d --name "$prefix-cloud" -e BSPUSH_SERVER_CLOUD_MODE=true -e BSPUSH_TENANT_DEFAULT_KEY="$cloud_key" \
     -e BSPUSH_TENANT_DEFAULT_CLIENT_ID="$client_id" \
     -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null; then
  attempt "/readyz: облачный контейнер стартовал" probe "http://$(port "$prefix-cloud" 9090)/readyz"
  cloud_pub="http://$(port "$prefix-cloud" 9010)/default/pub/?clientId=$client_id&CHANNEL_ID=$channel"
  body='{"module_id":"probe","command":"cloud-probe","params":{}}'
  code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' -X POST -H 'message-expiry: 3600' --data-binary "$body" \
    "$cloud_pub&signature=$(sign "$cloud_key" "$body")" || true)
  expect "подписанная публикация /default/pub/ — 200" "$code" "200"
  out=$(curl -s -m 5 "http://$(port "$prefix-cloud" 8080)/default/subws/?CHANNEL_ID=$channel.$(sign "$cloud_key" "$channel")&clientId=$client_id&mid=00000000010000000000000000&revision=19" || true)
  if grep -q '"command":"cloud-probe"' <<<"$out"; then
    ok "подписка long-polling /default/subws/ с clientId получает публикацию"
  else
    fail "подписка long-polling /default/subws/ с clientId получает публикацию: «${out:0:120}»"
  fi
  answered "неподписанная публикация — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -X POST --data-binary "$body" "$cloud_pub" || true)"
  answered "подпись чужим ключом — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -X POST --data-binary "$body" "$cloud_pub&signature=$(sign "$key" "$body")" || true)"
else
  fail "облачный контейнер не запущен"
fi
docker rm -fv "$prefix-cloud" >/dev/null 2>&1 || true

echo "== арендаторы из таблицы: BSPUSH_TENANTS_SOURCE=sql без ключа файла"
# Таблицу заводит python3 хоста по site/content/docs/configuration/params.md, все девять
# колонок: таблицу без колонок защиты публикации процесс не дополняет, а
# отвергает (ADR-0034). Версию схемы процесс записывает сам — файл ему нужен
# на запись. Файл портала образа при sql не читается, и его пустой ключ
# старту не мешает.
if python3 -I - "$work/tenants.db" "$sql_key" <<'PY'
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("CREATE TABLE tenants (id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL DEFAULT '',"
           " sign_key TEXT NOT NULL, algo TEXT NOT NULL DEFAULT '', hosts TEXT NOT NULL DEFAULT '',"
           " client_id TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL DEFAULT 1,"
           " publish_auth TEXT NOT NULL DEFAULT '', publish_secret TEXT NOT NULL DEFAULT '')")
db.execute("INSERT INTO tenants (id, sign_key) VALUES ('portal', ?)", (sys.argv[2],))
db.commit()
db.close()
PY
then
  chmod 0666 "$work/tenants.db"
  if ! { docker create --name "$prefix-sql" -e BSPUSH_TENANTS_SOURCE=sql -e BSPUSH_TENANTS_DSN=/var/lib/bsetup-pushd/tenants.db \
           -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null &&
         docker cp "$work/tenants.db" "$prefix-sql:/var/lib/bsetup-pushd/tenants.db" >/dev/null &&
         docker start "$prefix-sql" >/dev/null; }; then
    fail "контейнер с таблицей арендаторов не запущен"
  fi
  attempt "/readyz: контейнер с арендатором из таблицы стартовал" probe "http://$(port "$prefix-sql" 9090)/readyz"
  delivered "ключ строки таблицы подписывает подписку" "$prefix-sql" "$sql_key"
  docker rm -fv "$prefix-sql" >/dev/null
else
  fail "таблица арендаторов не создана: нужен python3 с модулем sqlite3"
fi

echo "== работающий контейнер"
docker run -d --name "$prefix" -e BSPUSH_TENANT_DEFAULT_KEY="$key" \
  -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" >/dev/null
obs=$(port "$prefix" 9090) pub=$(port "$prefix" 9010) sub=$(port "$prefix" 8080)
attempt "/healthz снаружи контейнера" probe "http://$obs/healthz"
attempt "/readyz: SQLite в каталоге образа пишется" probe "http://$obs/readyz"
attempt "публикация снаружи контейнера на 9010" \
  probe -X POST --data-binary '{"ok":1}' "http://$pub/bitrix/pub/?CHANNEL_ID=$channel"
delivered "ключ из BSPUSH_TENANT_DEFAULT_KEY подписывает подписку" "$prefix" "$key"
code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' "http://$sub/bitrix/pub/" || true)
expect "публикации нет на порту подписки" "$code" "404"

echo "== мягкая остановка"
start=$SECONDS
docker stop -t 45 "$prefix" >/dev/null
expect "код выхода после SIGTERM" "$(docker inspect -f '{{.State.ExitCode}}' "$prefix")" "0"
took=$((SECONDS - start))
if [ "$took" -lt 45 ]; then ok "остановка за $took с, до срока"; else fail "остановка упёрлась в срок"; fi
if docker logs "$prefix" 2>&1 | grep -q "остановка завершена"; then ok "журнал: «остановка завершена»"; else fail "журнал: «остановка завершена»"; fi

echo "== итог: $failures проверок не прошло"
[ "$failures" -eq 0 ]

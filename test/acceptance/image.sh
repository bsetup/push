#!/usr/bin/env bash
# Каталог секрета в .cache/: временный каталог macOS Docker Desktop не монтирует.
set -euo pipefail

image=${1:?образ}
version=${2:?ожидаемая версия}
root=$(cd "$(dirname "$0")/../.." && pwd)
source "$root/scripts/dev-docker.sh"
prefix="$(dev_docker_name "${BSPUSH_CI_PREFIX:-bspush-acceptance}")-image"
key=imagekeyimagekeyimagekey0123456789
publish_secret=imagepublishsecretimagepublish0123456789
cloud_key=imagecloudkeyimagecloudkeyimagecloud0123456789
file_key=imagefilekeyimagefilekey0123456789
file_key2=imagefilekeyrotatedimagefilekey0123456789
sql_key=imagesqlkeyimagesqlkeyimagesql0123456789
channel=0123456789abcdef0123456789abcdef
work="" secrets=""
failures=0
main_id= files_id= nokey_id= secret_id= sql_id= tls_id= cloud_id=

cleanup() {
  local status=0
  dev_docker_rm "$main_id" "$files_id" "$nokey_id" "$secret_id" "$sql_id" "$tls_id" "$cloud_id" || status=1
  rm -rf ${work:+"$work"} ${secrets:+"$secrets"} || status=1
  return "$status"
}
dev_docker_trap cleanup
work=$(mktemp -d)
mkdir -p "$root/.cache"
secrets=$(mktemp -d "$root/.cache/image-secrets.XXXXXX")

ok()   { echo "OK   $1"; }
fail() { echo "FAIL $1"; failures=$((failures + 1)); }
expect() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: «$2», ожидалось «$3»"; fi; }
attempt() { local what=$1; shift; if "$@"; then ok "$what"; else fail "$what"; fi; }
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

suburl() {
  if docker port "$1" 8443/tcp >/dev/null 2>&1; then echo "https://$(port "$1" 8443)"; else echo "http://$(port "$1" 8080)"; fi
}

# Ответ читается целиком: grep -q под pipefail может оборвать curl.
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

# Верная подпись без курсора паркует long-polling до тайм-аута.
refused() {
  local what=$1 out
  out=$(curl -s -m 5 -w ' %{http_code}' "http://$(port "$2" 8080)/bitrix/sub/?CHANNEL_ID=$channel.$(sign "$3" "$channel")&revision=19" || true)
  if [[ $out == 4010* && $out == *" 400" ]]; then ok "$what"; else fail "$what: «${out}»"; fi
}

answered() {
  if [[ $3 == "$2: "* && $3 == *" 400" ]]; then ok "$1"; else fail "$1: «$3»"; fi
}

served() { openssl s_client -connect "$1" -servername localhost </dev/null 2>/dev/null | openssl x509 -noout -serial 2>/dev/null || true; }
serves() { [ "$(served "$1")" = "$2" ]; }
serial_of() { openssl x509 -noout -serial -in "$1"; }
issue() {
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
    -keyout "$1/.privkey.pem.new" -out "$1/.fullchain.pem.new" >/dev/null 2>&1 &&
    chmod 0644 "$1/.privkey.pem.new" "$1/.fullchain.pem.new" &&
    mv -f "$1/.privkey.pem.new" "$1/privkey.pem" && mv -f "$1/.fullchain.pem.new" "$1/fullchain.pem"
}

exited() { [ "$(docker inspect -f '{{.State.Running}}' "$1")" = false ]; }
reloaded() {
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

dev_docker_create files_id create --name "$prefix-files" "$image"
for f in LICENSE THIRD_PARTY_LICENSES; do
  if docker cp "$files_id:/usr/share/doc/bsetup-pushd/$f" "$work/$f" >/dev/null 2>&1 && [ -s "$work/$f" ]; then
    ok "лицензия $f в образе"
  else
    fail "лицензия $f в образе"
  fi
done
if docker cp "$files_id:/etc/bsetup-pushd/conf.d" "$work/conf.d" >/dev/null 2>&1 && [ -z "$(ls -A "$work/conf.d")" ]; then
  ok "пустой /etc/bsetup-pushd/conf.d в образе"
else
  fail "пустой /etc/bsetup-pushd/conf.d в образе"
fi
if docker cp "$files_id:/etc/bsetup-pushd/tenants.d/default.toml" "$work/default.toml" >/dev/null 2>&1 &&
   grep -qx 'id = "default"' "$work/default.toml" && grep -qx 'key = ""' "$work/default.toml"; then
  ok "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
else
  fail "портал default без ключа в /etc/bsetup-pushd/tenants.d/default.toml"
fi
dev_docker_remove files_id "$files_id"

echo "== без ключа портала контейнер не стартует (ADR-0006)"
dev_docker_create nokey_id create --name "$prefix-nokey" --network none "$image"
docker start "$nokey_id" >/dev/null
if eventually 20 exited "$nokey_id"; then
  code=$(docker inspect -f '{{.State.ExitCode}}' "$nokey_id")
  if [ "$code" != 0 ]; then ok "контейнер завершился с кодом $code"; else fail "контейнер без ключа завершился с кодом 0"; fi
else
  fail "контейнер без ключа работает через 20 с"
fi
refusal=$(docker logs "$nokey_id" 2>&1 || true)
if grep -qF /etc/bsetup-pushd/tenants.d/default.toml <<<"$refusal" &&
   grep -Eq 'BSPUSH_TENANT_DEFAULT_KEY([^_]|$)' <<<"$refusal" && grep -qF BSPUSH_TENANT_DEFAULT_KEY_FILE <<<"$refusal"; then
  ok "отказ называет файл портала и обе переменные ключа"
else
  fail "отказ называет файл портала и обе переменные ключа:"; printf '%s\n' "$refusal" | tail -5
fi
dev_docker_remove nokey_id "$nokey_id"

echo "== смонтированный конфиг образ не трогает"
# Переменная адреса по индексу передвинула бы listener[1] на 9010.
mkdir -p "$work/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -keyout "$work/tls/privkey.pem" -out "$work/tls/fullchain.pem" >/dev/null 2>&1
chmod 0644 "$work/tls/privkey.pem"
dev_docker_create files_id create --name "$prefix-files" --network none \
  -e BSPUSH_TENANT_PORTAL_A_KEY="$key-a" -e BSPUSH_TENANT_PORTAL_B_KEY="$key-b" \
  "$image" config -config /etc/bsetup-pushd/config.toml
docker cp "$root/configs/cluster.toml" "$files_id:/etc/bsetup-pushd/config.toml" >/dev/null
docker cp "$work/tls" "$files_id:/etc/bsetup-pushd/tls" >/dev/null
resolved=$(docker start -a "$files_id" 2>&1 || true)
dev_docker_remove files_id "$files_id"
if grep -q '^listener\[1\]: 10.0.1.10:9000 — pub, rest$' <<<"$resolved"; then
  ok "pub смонтированного cluster.toml остался на 10.0.1.10:9000"
else
  fail "pub смонтированного cluster.toml переехал:"; printf '%s\n' "$resolved"
fi
if grep -q '^observability: 0.0.0.0:9090$' <<<"$resolved"; then ok "служебный адрес образа — 0.0.0.0:9090"; else fail "служебный адрес образа"; fi
if grep -q '^арендатор portal-a: .*публикация network$' <<<"$resolved" &&
   grep -q '^арендатор portal-b: .*публикация network$' <<<"$resolved"; then
  ok "оба арендатора cluster.toml объявляют publish_auth = network"
else
  fail "оба арендатора cluster.toml объявляют publish_auth:"; printf '%s\n' "$resolved"
fi

echo "== ключ портала из смонтированного файла (BSPUSH_TENANT_DEFAULT_KEY_FILE, ADR-0069)"
# Пользователь образа 65532 читает файл владельца хоста правами прочих.
printf '%s\n' "$file_key" >"$secrets/default-key"
chmod 0755 "$secrets"
chmod 0644 "$secrets/default-key"
dev_docker_create secret_id create --name "$prefix-secret" -e BSPUSH_TENANT_DEFAULT_KEY_FILE=/run/secrets/default-key \
  -v "$secrets:/run/secrets:ro" -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image"
docker start "$secret_id" >/dev/null
attempt "/readyz: контейнер с ключом из файла стартовал" probe "http://$(port "$secret_id" 9090)/readyz"
delivered "ключ из файла подписывает подписку" "$secret_id" "$file_key"

echo "== docker kill -s HUP перечитывает файл ключа без перезапуска (ADR-0070)"
started=$(docker inspect -f '{{.State.StartedAt}}' "$secret_id" || true)
printf '%s\n' "$file_key2" >"$secrets/default-key"
docker kill -s HUP "$secret_id" >/dev/null || fail "docker kill -s HUP"
attempt "в журнале — перечитывание, изменившее портал default" eventually 10 reloaded "$secret_id"
expect "контейнер не перезапускался" \
  "$(docker inspect -f '{{.State.Running}} {{.State.StartedAt}} {{.RestartCount}}' "$secret_id" || true)" "true $started 0"
delivered "новый ключ файла подписывает" "$secret_id" "$file_key2"
refused "прежний ключ файла отвергнут — 4010" "$secret_id" "$file_key"
dev_docker_remove secret_id "$secret_id"

echo "== слушатель TLS 8443 с парой каталогом: docker kill -s HUP меняет пару (FR-63); basic с секретом из файла (FR-60)"
# Монтируем каталог: отдельный файл не увидит атомарную замену через mv.
tlsdir="$secrets/tls"
mkdir -p "$tlsdir" && chmod 0755 "$tlsdir"
printf '%s\n' "$publish_secret" >"$secrets/default-publish"
chmod 0644 "$secrets/default-publish"
if ! issue "$tlsdir"; then
  fail "начальная пара TLS не выписана"
elif dev_docker_create tls_id create --name "$prefix-tls" -e BSPUSH_TENANT_DEFAULT_KEY="$key" \
     -e BSPUSH_TENANT_DEFAULT_PUBLISH_AUTH=basic -e BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE=/run/secrets/default-publish \
     -e BSPUSH_LISTENER_0_ADDRESS=0.0.0.0:8443 -e BSPUSH_LISTENER_0_TLS_CERT_FILE=/etc/bsetup-pushd/tls/fullchain.pem \
     -e BSPUSH_LISTENER_0_TLS_KEY_FILE=/etc/bsetup-pushd/tls/privkey.pem \
     -v "$secrets:/run/secrets:ro" -v "$tlsdir:/etc/bsetup-pushd/tls:ro" \
     -p 127.0.0.1::8443 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" &&
     docker start "$tls_id" >/dev/null; then
  attempt "/readyz: контейнер со слушателем TLS стартовал" probe "http://$(port "$tls_id" 9090)/readyz"
  serial_a=$(serial_of "$tlsdir/fullchain.pem")
  expect "8443 отдаёт пару каталога" "$(served "$(port "$tls_id" 8443)")" "$serial_a"
  delivered "публикация логином default с паролем из файла доходит до подписки по TLS" "$tls_id" "$key" "default:$publish_secret"
  answered "публикация без пароля — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -X POST --data-binary '{}' "http://$(port "$tls_id" 9010)/bitrix/pub/?CHANNEL_ID=$channel" || true)"
  answered "публикация с чужим паролем — 4026" 4026 \
    "$(curl -s -m 2 -w ' %{http_code}' -u "default:$file_key" -X POST --data-binary '{}' "http://$(port "$tls_id" 9010)/bitrix/pub/?CHANNEL_ID=$channel" || true)"
  started=$(docker inspect -f '{{.State.StartedAt}}' "$tls_id" || true)
  issue "$tlsdir" || fail "новая пара не выписана"
  serial_b=$(serial_of "$tlsdir/fullchain.pem")
  docker kill -s HUP "$tls_id" >/dev/null || fail "docker kill -s HUP"
  if [ "$serial_a" != "$serial_b" ] && eventually 10 serves "$(port "$tls_id" 8443)" "$serial_b"; then
    ok "после HUP 8443 отдаёт новую пару"
  else
    fail "после HUP 8443 отдаёт новую пару: «$(served "$(port "$tls_id" 8443)")», ожидалось «$serial_b»"
  fi
  expect "контейнер не перезапускался" \
    "$(docker inspect -f '{{.State.Running}} {{.State.StartedAt}} {{.RestartCount}}' "$tls_id" || true)" "true $started 0"
  if docker logs "$tls_id" 2>&1 | grep -q '"msg":"пара TLS перечитана".*"changed":true'; then
    ok "журнал: «пара TLS перечитана», пара сменилась"
  else
    fail "журнал: «пара TLS перечитана», пара сменилась"
  fi
  delivered "после подмены пары публикация доходит" "$tls_id" "$key" "default:$publish_secret"
else
  fail "контейнер со слушателем TLS не запущен"
fi
dev_docker_remove tls_id "$tls_id"

echo "== облачный режим: подписка и подписанная публикация через префикс /default/ (FR-61, FR-65)"
# clientId — getPublicHashKey() (ADR-0076); clientId первым параметром,
# как Config::getPublishUrl в pull 26.100, lib/config.php:197-216.
client_id=$(printf %s "BITRIXimage-licence-keyLICENCE" | openssl dgst -md5 | awk '{print $NF}')
if dev_docker_create cloud_id create --name "$prefix-cloud" -e BSPUSH_SERVER_CLOUD_MODE=true -e BSPUSH_TENANT_DEFAULT_KEY="$cloud_key" \
     -e BSPUSH_TENANT_DEFAULT_CLIENT_ID="$client_id" \
     -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" &&
     docker start "$cloud_id" >/dev/null; then
  attempt "/readyz: облачный контейнер стартовал" probe "http://$(port "$cloud_id" 9090)/readyz"
  cloud_pub="http://$(port "$cloud_id" 9010)/default/pub/?clientId=$client_id&CHANNEL_ID=$channel"
  body='{"module_id":"probe","command":"cloud-probe","params":{}}'
  code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' -X POST -H 'message-expiry: 3600' --data-binary "$body" \
    "$cloud_pub&signature=$(sign "$cloud_key" "$body")" || true)
  expect "подписанная публикация /default/pub/ — 200" "$code" "200"
  out=$(curl -s -m 5 "http://$(port "$cloud_id" 8080)/default/subws/?CHANNEL_ID=$channel.$(sign "$cloud_key" "$channel")&clientId=$client_id&mid=00000000010000000000000000&revision=19" || true)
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
dev_docker_remove cloud_id "$cloud_id"

echo "== арендаторы из таблицы: BSPUSH_TENANTS_SOURCE=sql без ключа файла"
# Неполную таблицу процесс отвергает (ADR-0034); файл должен быть доступен
# на запись, поскольку процесс сам записывает версию схемы.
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
  if dev_docker_create sql_id create --name "$prefix-sql" -e BSPUSH_TENANTS_SOURCE=sql -e BSPUSH_TENANTS_DSN=/var/lib/bsetup-pushd/tenants.db \
       -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image" &&
     docker cp "$work/tenants.db" "$sql_id:/var/lib/bsetup-pushd/tenants.db" >/dev/null &&
     docker start "$sql_id" >/dev/null; then
    attempt "/readyz: контейнер с арендатором из таблицы стартовал" probe "http://$(port "$sql_id" 9090)/readyz"
    delivered "ключ строки таблицы подписывает подписку" "$sql_id" "$sql_key"
  else
    fail "контейнер с таблицей арендаторов не запущен"
  fi
  dev_docker_remove sql_id "$sql_id"
else
  fail "таблица арендаторов не создана: нужен python3 с модулем sqlite3"
fi

echo "== работающий контейнер"
dev_docker_create main_id create --name "$prefix" -e BSPUSH_TENANT_DEFAULT_KEY="$key" \
  -p 127.0.0.1::8080 -p 127.0.0.1::9010 -p 127.0.0.1::9090 "$image"
docker start "$main_id" >/dev/null
obs=$(port "$main_id" 9090) pub=$(port "$main_id" 9010) sub=$(port "$main_id" 8080)
attempt "/healthz снаружи контейнера" probe "http://$obs/healthz"
attempt "/readyz: SQLite в каталоге образа пишется" probe "http://$obs/readyz"
attempt "публикация снаружи контейнера на 9010" \
  probe -X POST --data-binary '{"ok":1}' "http://$pub/bitrix/pub/?CHANNEL_ID=$channel"
delivered "ключ из BSPUSH_TENANT_DEFAULT_KEY подписывает подписку" "$main_id" "$key"
code=$(curl -s -o /dev/null -m 2 -w '%{http_code}' "http://$sub/bitrix/pub/" || true)
expect "публикации нет на порту подписки" "$code" "404"

echo "== мягкая остановка"
start=$SECONDS
docker stop -t 45 "$main_id" >/dev/null
expect "код выхода после SIGTERM" "$(docker inspect -f '{{.State.ExitCode}}' "$main_id")" "0"
took=$((SECONDS - start))
if [ "$took" -lt 45 ]; then ok "остановка за $took с, до срока"; else fail "остановка упёрлась в срок"; fi
if docker logs "$main_id" 2>&1 | grep -q "остановка завершена"; then ok "журнал: «остановка завершена»"; else fail "журнал: «остановка завершена»"; fi

echo "== итог: $failures проверок не прошло"
[ "$failures" -eq 0 ]

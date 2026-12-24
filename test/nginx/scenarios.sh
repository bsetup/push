# scenarios.sh — сценарии test/nginx/run.sh: подключается им (source) и
# пользуется его serve, use, call, code, body, expect, sign, ws, secret и fail.

# refused <что> <ответ call> — отказ самого процесса: 400 с его CORS-заголовком
# (у собственного 400 nginx его нет) и пустым телом (у прикладного 40xx оно
# есть — «4017: …» значило бы, что запрос дошёл до маршрута).
refused() {
  local what=$1 out=$2
  [ "$(code "$out")" = 400 ] || fail "$what: код $(code "$out") вместо 400; ответ:\n$out"
  grep -qi '^Access-Control-Allow-Origin: \*' <<<"$out" || fail "$what: 400 без CORS — ответил не сервер:\n$out"
  [ -z "$(body "$out")" ] || fail "$what: тело непустое — запрос дошёл до маршрута:\n$out"
  echo "nginx: $what → 400 от сервера"
}

# coded <что> <код> <ответ call> — прикладной отказ процесса: 400 и код в
# начале тела («4026: …»), то есть запрос дошёл до маршрута и отвергнут им.
coded() {
  local what=$1 want=$2 out=$3
  [ "$(code "$out")" = 400 ] || fail "$what: код $(code "$out") вместо 400; ответ:\n$out"
  grep -q "^$want: " <<<"$(body "$out")" || fail "$what: тело не «$want: …»:\n$out"
  echo "nginx: $what → 400 $want"
}

# delivered <что> <ответ call> <команда> — ответ long-poll с публикацией PHP
# и без сообщений обхода.
delivered() {
  local what=$1 out=$2 command=$3
  expect "$what" 200 "$out"
  grep -q "\"command\":\"$command\"" <<<"$out" || fail "$what: докачка не вернула публикацию PHP:\n$out"
  if grep -q 'обход' <<<"$out"; then fail "$what: в канале сообщение обхода — его опубликовал доверенный маршрут:\n$out"; fi
}

# upgraded <что> <url> — апгрейд pull.js даёт 101.
upgraded() {
  local out
  out=$(call GET "$2" --max-time 2 "${ws[@]}" || true)
  expect "$1" 101 "$out"
}

scenario_docs() {
  serve docs
  use docs
  local priv=aa000000000000000000000000000026 other=bb000000000000000000000000000026
  local ids portal=https://127.0.0.1 out
  ids="$priv.$(sign "$priv")%2F$other.$(sign "$other")"

  # Обходы на домене портала: путь в proxy_pass — nginx передаёт процессу
  # нормализованный /bitrix/rest/, и POST получает отказ недоверенного
  # маршрута (4012), а не 200 доверенной публикации.
  for path in "/bitrix/pub/../rest/" "/bitrix/pub/%2e%2e/rest/" "/bitrix/pub//../../bitrix/rest/"; do
    out=$(call POST "$portal$path?CHANNEL_ID=$priv" -H 'message-expiry: 3600' --data-binary '{"probe":"обход"}')
    expect "[docs] POST $path" 400 "$out"
    grep -q '^4012: ' <<<"$(body "$out")" || fail "[docs] POST $path: не отказ /bitrix/rest/ — куда ушёл запрос?\n$out"
  done

  # PHP публикует во внутренний блок: «/» в CHANNEL_ID как есть; логин и
  # пароль портала basic — из userinfo path_to_publish, nginx передаёт
  # Authorization как есть (ADR-0075).
  out=$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv/$other" -u "default:$secret" \
    -H 'message-expiry: 3600' --data-binary '{"module_id":"probe","command":"docs26","params":{}}')
  expect "[docs] POST :8895/bitrix/pub/ (PHP) с логином и паролем" 200 "$out"
  coded "[docs] POST :8895/bitrix/pub/ без логина и пароля" 4026 \
    "$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv" --data-binary '{"probe":"без пароля"}')"
  coded "[docs] POST :8895/bitrix/pub/ с чужим паролем" 4026 \
    "$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv" -u "default:$key" --data-binary '{"probe":"чужой пароль"}')"
  coded "[docs] POST :8895/bitrix/pub/ с неизвестным логином" 4036 \
    "$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv" -u "portal-x:$secret" --data-binary '{"probe":"чужой логин"}')"

  # pull.js: encodeURIComponent — «%2F» в query; домен портала и мобильные порты.
  local cursor="mid=00000000010000000000000000&revision=19"
  delivered "[docs] GET /bitrix/sub/ домена портала" "$(call GET "$portal/bitrix/sub/?CHANNEL_ID=$ids&$cursor" --max-time 50)" docs26
  upgraded "[docs] апгрейд /bitrix/subws/ домена портала" "$portal/bitrix/subws/?CHANNEL_ID=$ids&revision=19"
  delivered "[docs] GET :8893/bitrix/sub/" "$(call GET "http://127.0.0.1:8893/bitrix/sub/?CHANNEL_ID=$ids&$cursor" --max-time 50)" docs26
  upgraded "[docs] апгрейд :8893/bitrix/subws/" "http://127.0.0.1:8893/bitrix/subws/?CHANNEL_ID=$ids&revision=19"
  upgraded "[docs] апгрейд :8894/bitrix/subws/ (TLS)" "https://127.0.0.1:8894/bitrix/subws/?CHANNEL_ID=$ids&revision=19"
  out=$(call POST "http://127.0.0.1:8893/bitrix/rest/?CHANNEL_ID=$priv.$(sign "$priv")" --data-binary 'x')
  expect "[docs] POST :8893/bitrix/rest/ без публичного канала" 400 "$out"
  grep -q '^4012: ' <<<"$(body "$out")" || fail "[docs] :8893/bitrix/rest/ не дошёл до сервера:\n$out"
  expect "[docs] GET :8893/ — остальное запрещено" 403 "$(call GET "http://127.0.0.1:8893/")"
  expect "[docs] GET :8895/ — остальное запрещено" 403 "$(call GET "http://127.0.0.1:8895/")"

  # nginx без Host портала дописывает префикс /default/ сам — proxy_pass с
  # путём (ADR-0078, п. 8). Запрос доходит до арендатора префикса: подписка
  # получает публикацию, апгрейд — 101, а clientId, которого у default нет,
  # с префиксом — 4036, тогда как без префикса единственный арендатор
  # обслужил бы любой clientId. Значит, префикс дошёл до процесса.
  delivered "[docs] GET :8896/bitrix/sub/ — префикс из proxy_pass" \
    "$(call GET "http://127.0.0.1:8896/bitrix/sub/?CHANNEL_ID=$ids&$cursor" --max-time 50)" docs26
  upgraded "[docs] апгрейд :8896/bitrix/subws/ — префикс из proxy_pass" "http://127.0.0.1:8896/bitrix/subws/?CHANNEL_ID=$ids&revision=19"
  delivered "[docs] GET :8010/bitrix/sub/ напрямую с чужим clientId — единственный арендатор" \
    "$(call GET "http://127.0.0.1:8010/bitrix/sub/?CHANNEL_ID=$ids&clientId=portal-x&$cursor" --max-time 50)" docs26
  coded "[docs] GET :8896/bitrix/sub/ с чужим clientId — арендатор префикса не тот" 4036 \
    "$(call GET "http://127.0.0.1:8896/bitrix/sub/?CHANNEL_ID=$ids&clientId=portal-x&$cursor" --max-time 50)"

  # X-Forwarded-For: клиент с 127.0.0.2 (не в trusted_proxies пакета) — его
  # адрес процесс обязан увидеть в цепочке от nginx; без заголовка он увидел бы
  # адрес nginx, 127.0.0.1. Запись об отказе v5 несёт адрес клиента.
  out=$(call GET "$portal/bitrix/sub/?CHANNEL_ID=$ids&token=x26" --interface 127.0.0.2)
  expect "[docs] GET /bitrix/sub/?token= с 127.0.0.2" 400 "$out"
  docker exec "$c" grep -q '"client":"127\.0\.0\.2"' /tmp/push.log ||
    fail "[docs] сервер не увидел адреса клиента 127.0.0.2 — nginx не передал X-Forwarded-For"
  echo "nginx: [docs] X-Forwarded-For — сервер видит адрес клиента, а не nginx"

  # Тело сверх max_payload отвергает процесс: 413 с его CORS, а не nginx своим
  # 413 в HTML. Длину процесс проверяет раньше пароля, и 413 приходит и без
  # логина.
  docker exec "$c" sh -c 'head -c 1048577 /dev/zero | tr "\000" a > /tmp/big'
  out=$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv" -H 'message-expiry: 3600' --data-binary @/tmp/big)
  expect "[docs] POST :8895/bitrix/pub/ на max_payload + 1 байт" 413 "$out"
  grep -qi '^Access-Control-Allow-Origin: \*' <<<"$out" || fail "[docs] 413 без CORS — тело отверг nginx, а не сервер:\n$out"
}

scenario_bitrix_env() {
  serve bitrix-env
  use bitrix-env
  local priv=cc000000000000000000000000000026 other=dd000000000000000000000000000026
  local ids out
  ids="$priv.$(sign "$priv")%2F$other.$(sign "$other")"

  # regex-location без пути в proxy_pass: nginx выбирает location по
  # нормализованному пути и передаёт сырой — обход отвергает сам процесс.
  for base in http://127.0.0.1 http://127.0.0.1:8893; do
    for path in "/bitrix/pub/../rest/" "/bitrix/pub/%2e%2e/rest/" "/bitrix/pub//../../bitrix/rest/"; do
      refused "[bitrix-env] POST ${base#http://}$path" "$(call POST "$base$path?CHANNEL_ID=$priv" -H 'message-expiry: 3600' \
        --data-binary '{"probe":"обход"}')"
    done
  done
  out=$(call GET "http://127.0.0.1/bitrix/pub/../subws/?CHANNEL_ID=$ids" "${ws[@]}")
  expect "[bitrix-env] апгрейд /bitrix/pub/../subws/" 400 "$out"
  grep -q '^Bad Request$' <<<"$(body "$out")" || fail "[bitrix-env] апгрейд: отказ не сырой «Bad Request»:\n$out"

  out=$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv/$other" -u "default:$secret" \
    -H 'message-expiry: 3600' --data-binary '{"module_id":"probe","command":"env26","params":{}}')
  expect "[bitrix-env] POST :8895/bitrix/pub/ (PHP) с логином и паролем" 200 "$out"
  coded "[bitrix-env] POST :8895/bitrix/pub/ без логина и пароля" 4026 \
    "$(call POST "http://127.0.0.1:8895/bitrix/pub/?CHANNEL_ID=$priv" --data-binary '{"probe":"без пароля"}')"
  delivered "[bitrix-env] GET /bitrix/sub/ портала" \
    "$(call GET "http://127.0.0.1/bitrix/sub/?CHANNEL_ID=$ids&mid=00000000010000000000000000&revision=19" --max-time 50)" env26
  delivered "[bitrix-env] GET :8893/bitrix/sub/" \
    "$(call GET "http://127.0.0.1:8893/bitrix/sub/?CHANNEL_ID=$ids&mid=00000000010000000000000000&revision=19" --max-time 50)" env26
  upgraded "[bitrix-env] апгрейд /bitrix/subws/ портала" "http://127.0.0.1/bitrix/subws/?CHANNEL_ID=$ids&revision=19"
  upgraded "[bitrix-env] апгрейд :8894/bitrix/subws/ (TLS)" "https://127.0.0.1:8894/bitrix/subws/?CHANNEL_ID=$ids&revision=19"

  # X-Forwarded-For за nginx роли (site/content/docs/deployment/migration.md): s1.conf выставляет
  # заголовок на уровне server, и /bitrix/rest/ на 80 его наследует: процесс
  # видит настоящий адрес клиента. location /bitrix/subws/ задаёт свои
  # proxy_set_header и серверные не наследует, а у 8893/8894 серверных нет
  # вовсе: nginx передаёт заголовок клиента как есть, и адрес в журнале и ключ
  # ограничителя частоты выбирает клиент. Клиент — 127.0.0.2 с подложным
  # 203.0.113.7; каждая проверка — на своём ключе прореживания журнала
  # (v5/rest, v5/sub/websocket, handshake).
  local spoof=203.0.113.7
  call POST "http://127.0.0.1/bitrix/rest/?CHANNEL_ID=$priv&token=x26" --interface 127.0.0.2 \
    -H "X-Forwarded-For: $spoof" --data-binary x >/dev/null
  seen '"route":"rest"' 127.0.0.2 "[bitrix-env] X-Forwarded-For: /bitrix/rest/ на 80 — адрес клиента из заголовка s1.conf"
  call GET "http://127.0.0.1/bitrix/subws/?CHANNEL_ID=$ids&token=x26" --interface 127.0.0.2 --max-time 2 \
    -H "X-Forwarded-For: $spoof" "${ws[@]}" >/dev/null || true
  seen '"route":"sub/websocket"' "$spoof" "[bitrix-env] X-Forwarded-For: /bitrix/subws/ на 80 — заголовок клиента как есть"
  call GET "http://127.0.0.1:8893/bitrix/subws/?CHANNEL_ID=$ids" --interface 127.0.0.2 --max-time 2 \
    -H "X-Forwarded-For: $spoof" -H 'Upgrade: websocket' -H 'Connection: Upgrade' \
    -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Version: 99' >/dev/null || true
  seen '"msg":"апгрейд WebSocket отклонён"' "$spoof" "[bitrix-env] X-Forwarded-For: :8893 — заголовок клиента как есть"
}

# seen <признак записи> <адрес> <что> — в журнале процесса есть запись с
# признаком, где клиент — этот адрес.
seen() {
  local mark=$1 addr=$2 what=$3 line
  line=$(docker exec "$c" grep -F "$mark" /tmp/push.log | tail -1)
  [ -n "$line" ] || fail "$what: записи $mark в журнале сервера нет"
  grep -qF "\"client\":\"$addr\"" <<<"$line" || fail "$what: клиент не $addr:\n$line"
  echo "nginx: $what → $addr"
}

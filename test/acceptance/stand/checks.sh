
# --path-as-is: иначе curl нормализует «..» до отправки обхода.
call() {
  local method=$1 url=$2
  shift 2
  docker exec "$client" sh -c 'curl -sk --path-as-is -X "$0" -D /tmp/h -o /tmp/b -w "%{http_code}" "$@"; echo; cat /tmp/h; echo ---; cat /tmp/b' \
    "$method" "$url" "$@" || true
}
code() { head -1 <<<"$1"; }
body() { sed -n '/^---$/,$p' <<<"$1" | tail -n +2; }
expect() { if [ "$(code "$3")" = "$2" ]; then ok "$1 → $2"; else fail "$1: код $(code "$3") вместо $2"; fi; }

# В smoke.py только ожидаемый ответ вектора 1 изменён: /server-stat/ отсутствует,
# ожидается 404 роутера (ADR-0064); ожидания векторов 6 и 10 параллельны.
# binary_mode.py — вектор оригинала.
vectors() {
  local name out
  for name in smoke binary_mode; do
    if out=$(on client "python3 /x/$name.py" 2>&1); then
      ok "$name.py через nginx: $(grep 'ИТОГО' <<<"$out" | sed 's/^ *//')"
    else
      fail "$name.py через nginx: $(grep 'ИТОГО' <<<"$out" | sed 's/^ *//')"
      grep -B1 -A2 'FAIL' <<<"$out" || printf '%s\n' "$out" | tail -20
    fi
  done
}

refused() {
  local what=$1 out=$2
  if [ "$(code "$out")" = 400 ] && grep -qi '^Access-Control-Allow-Origin: \*' <<<"$out" && [ -z "$(body "$out")" ]; then
    ok "$what → 400 от сервера"
  else
    fail "$what: не отказ сервера — код $(code "$out"), тело «$(body "$out" | head -c 80)»"
  fi
}

# Regex-location без пути в proxy_pass передаёт сырой request-target (ADR-0033).
bypass() {
  local priv=ee000000000000000000000000000027 base path out
  for base in http://nginx http://nginx:8893 https://nginx:8894; do
    for path in "/bitrix/pub/../rest/" "/bitrix/pub/%2e%2e/rest/" "/bitrix/pub//../../bitrix/rest/"; do
      refused "POST ${base#*//}$path" "$(call POST "$base$path?CHANNEL_ID=$priv" -H 'message-expiry: 3600' --data-binary '{"probe":"обход"}')"
    done
  done
  out=$(call GET "http://nginx/bitrix/pub/../subws/?CHANNEL_ID=$priv" -H 'Upgrade: websocket' -H 'Connection: Upgrade' \
    -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Version: 13')
  if [ "$(code "$out")" = 400 ] && [ "$(body "$out")" = "Bad Request" ]; then ok "апгрейд /bitrix/pub/../subws/ → сырой 400"; else fail "апгрейд по обходу: $(code "$out")"; fi
  # Пустая история паркует подписку; curl истекает без ответа.
  local sig
  sig=$(printf %s "$priv" | openssl dgst -sha1 -hmac "$key" | awk '{print $NF}')
  check "публикации обхода в канале нет: докачка с начала истории пуста" client \
    "test \"\$(curl -s -m 3 -o /dev/null -w '%{http_code}' 'http://nginx/bitrix/sub/?CHANNEL_ID=$priv.$sig&mid=00000000000000000000000000')\" = 000"
}

mobile() {
  expect "GET :8893/ — остальное запрещено" 403 "$(call GET http://nginx:8893/)"
  expect "GET :8894/bitrix/pub/ (TLS)" 403 "$(call GET https://nginx:8894/bitrix/pub/)"
}

reload() {
  local pid before last="journalctl -u bsetup-pushd -o cat --no-pager | grep '\"msg\":\"конфигурация перечитана\"'"
  pid=$(on push 'systemctl show -p MainPID --value bsetup-pushd')
  before=$(on push "$last | wc -l")
  on client 'touch /tmp/traffic.reload'
  on push "sed -i 's/^id = \"default\"$/&\\nname = \"портал стенда\"/' /etc/bsetup-pushd/tenants.d/default.toml"
  check "systemctl reload под трафиком" push 'systemctl reload bsetup-pushd'
  if eventually 10 push "test \"\$($last | wc -l)\" -gt $before && $last | tail -1 | grep -qF '\"changed\":[\"default\"]'"; then
    ok "процесс применил перечитывание: портал default изменён"
  else
    fail "процесс применил перечитывание: портал default изменён"
  fi
  check "перечитывание не перезапускало процесс: MainPID прежний" push \
    "systemctl is-active bsetup-pushd && test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" = '$pid'"
  sleep 10
  on client 'rm -f /tmp/traffic.reload'
}

# Недоступность допускается только в окне перезапуска и три секунды после;
# 4xx недопустим всегда. /readyz недостаточно: nginx исключает упавший
# upstream независимо у каждого воркера. Ждём пробу и ещё fail_timeout.
# 10 с — умолчание nginx: test/nginx/bitrix-env.conf его не переопределяет.
nginx_fail_timeout=10
probe_channel=ee000000000000000000000000000095
reopened() {
  local t0=$SECONDS
  eventually 60 client "curl -sf -m 2 -o /dev/null 'http://nginx:8895/bitrix/pub/?CHANNEL_ID=$probe_channel'" ||
    fail "$1: nginx не пропускает к серверу через минуту после /readyz"
  echo "     $1: nginx пропустил пробу через $((SECONDS - t0)) с после /readyz; окно — ещё fail_timeout ${nginx_fail_timeout} с"
  sleep "$nginx_fail_timeout"
  on client 'rm -f /tmp/traffic.window'
}
traffic() {
  local pid t0
  on client 'rm -f /tmp/traffic.*'
  docker exec -d "$client" sh -c "/opt/bitrix traffic -key $key -restarts 2 > /tmp/traffic.log 2>&1; echo \$? > /tmp/traffic.code"
  if ! eventually 120 client 'test -f /tmp/traffic.ready'; then
    fail "клиенты трафика не подписались"
    on client 'cat /tmp/traffic.log' || true
    return
  fi
  ok "клиенты pull.js подписаны: LP и WS, текст и binaryMode; домен портала, 8893, 8894 с TLS"
  sleep 20
  reload
  sleep 10

  t0=$SECONDS
  on client 'touch /tmp/traffic.window'
  check "systemctl stop под трафиком — штатно" push \
    'systemctl stop bsetup-pushd && test "$(systemctl show -p Result --value bsetup-pushd)" = success'
  echo "     остановка заняла $((SECONDS - t0)) с (shutdown_delay по умолчанию — 5 с)"
  check "последняя запись процесса — «остановка завершена»" push \
    "journalctl -u bsetup-pushd -o cat --no-pager | grep '^{' | tail -1 | grep -q 'остановка завершена'"
  sleep 3
  check "systemctl start" push 'systemctl start bsetup-pushd'
  eventually 30 push 'curl -sf -m 2 http://127.0.0.1:9090/readyz' || fail "/readyz после старта"
  reopened "старт"
  sleep 30

  pid=$(on push 'systemctl show -p MainPID --value bsetup-pushd')
  on client 'touch /tmp/traffic.window'
  check "dpkg -i $new_version под трафиком" push "DEBIAN_FRONTEND=noninteractive dpkg -i /new.deb </dev/null"
  check "пакет ii, сервис перезапущен на новом бинаре (try-restart)" push \
    "dpkg -l bsetup-pushd | grep -q '^ii' && systemctl is-active bsetup-pushd && test \"\$(systemctl show -p MainPID --value bsetup-pushd)\" != '$pid'"
  check "bsetup-pushd version — $new_version" push "test \"\$(bsetup-pushd version)\" = '$new_version'"
  eventually 30 push 'curl -sf -m 2 http://127.0.0.1:9090/readyz' || fail "/readyz после апгрейда"
  reopened "апгрейд"
  sleep 40

  on client 'touch /tmp/traffic.stop'
  eventually 300 client 'test -f /tmp/traffic.code' || fail "трафик не завершился за 5 минут"
  on client 'cat /tmp/traffic.log' || true
  check "перечитывание под трафиком: доставка шла, ни одна подписка не оборвалась" client \
    "grep -Eq '^     окно перечитывания: доставлено [1-9][0-9]*, обрывов подписки 0$' /tmp/traffic.log"
  check "трафик: принятое дошло до всех, 0 инверсий, 0 повторов, отказов 4xx и недоступности вне окон нет, SERVER_RESTART каждого перезапуска у каждого WebSocket" client \
    'test "$(cat /tmp/traffic.code)" = 0'
}

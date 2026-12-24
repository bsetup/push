#!/usr/bin/env bash
# Ручной сценарий: E2E_RUNNER=<контейнер> E2E_KEY=<ключ> source test/acceptance/e2e.sh
# Раннер содержит curl, бинарь и конфиги в /t; слушатели 127.0.0.1:8080
# и 127.0.0.1:9090. Вызовы: e2e_start, e2e_sub, e2e_pub, e2e_stop.

E2E_RUNNER=${E2E_RUNNER:?имя контейнера-раннера}
E2E_KEY=${E2E_KEY:?ключ подписи арендатора — key в [[tenant]]}
E2E_CHANNEL=${E2E_CHANNEL:-0123456789abcdef0123456789abcdef}
E2E_SIGNATURE=$(printf %s "$E2E_CHANNEL" | openssl dgst -sha1 -hmac "$E2E_KEY" | sed 's/^.* //')

e2e_exec() { docker exec "$E2E_RUNNER" "$@"; }

e2e_start() {
  e2e_exec sh -c "/t/bsetup-pushd serve -config /t/$1.toml > /t/$1.log 2>&1 & echo \$! > /t/pid"
  for _ in $(seq 1 50); do
    e2e_exec curl -sf -m1 http://127.0.0.1:9090/healthz >/dev/null 2>&1 && break
    sleep 0.2
  done
  echo "запущен $1"
}

# Без init зомби остаётся в таблице процессов, и kill -0 считает его живым.
e2e_alive() {
  e2e_exec sh -c 'p=$(cat /t/pid); kill -0 "$p" 2>/dev/null && ! grep -q "^State:[[:space:]]*Z" "/proc/$p/status" 2>/dev/null'
}

e2e_stop() {
  e2e_exec sh -c 'kill -TERM $(cat /t/pid)'
  local t0; t0=$(date +%s)
  for _ in $(seq 1 60); do
    if ! e2e_alive; then
      echo "процесс вышел через $(($(date +%s) - t0)) с"
      return
    fi
    sleep 1
  done
  echo "процесс всё ещё жив через 60 с"
}

e2e_sub() {
  e2e_exec sh -c "curl -s -m ${2:-45} 'http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$E2E_CHANNEL.$E2E_SIGNATURE' > /t/sub$1.out 2>&1 &"
}

e2e_pub() {
  e2e_exec curl -s -o /dev/null -m "${2:-60}" -w "публикация $1: http=%{http_code} t=%{time_total}s\n" \
    -X POST -H 'Message-Expiry: 3600' --data "msg-$1" "http://127.0.0.1:8080/bitrix/pub/?CHANNEL_ID=$E2E_CHANNEL"
}

e2e_ready() {
  e2e_exec curl -s -m 15 -w " http=%{http_code} t=%{time_total}s\n" http://127.0.0.1:9090/readyz | tr '\n' ' '
  echo
}

e2e_metrics() {
  e2e_exec curl -s -m 10 http://127.0.0.1:9090/metrics |
    grep -E '^bsetup_push_(driver_up|driver_errors_total|publish|store_op_duration_seconds_count)' | grep -v '_bucket'
}

e2e_subout() {
  e2e_exec sh -c "head -c 300 /t/sub$1.out"
  echo
}

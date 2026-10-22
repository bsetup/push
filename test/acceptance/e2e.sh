#!/usr/bin/env bash
# e2e.sh — набор функций для ручных сквозных сценариев против бинаря,
# запущенного в контейнере-«раннере» рядом с живыми СУБД: пауза Redis, отказ
# Store, сборка мусора MySQL под публикациями (аудит П5 и П6, находки П5-01,
# П5-03 и П6-01, docs/plans/02-audit.md). Подключается через source:
#
#   E2E_RUNNER=bspush-ci-runner E2E_KEY=k source test/acceptance/e2e.sh
#   e2e_start push            # serve -config /t/push.toml в раннере
#   e2e_sub 1; e2e_pub 1      # подписка и публикация на тестовом канале
#   e2e_ready; e2e_metrics    # /readyz и метрики драйверов
#   e2e_subout 1; e2e_stop
#
# Раннер — любой контейнер с curl, в котором по пути /t лежат бинарь
# bsetup-pushd и конфигурации; слушатель — 127.0.0.1:8080, служебный —
# 127.0.0.1:9090, как в пресетах.

E2E_RUNNER=${E2E_RUNNER:?имя контейнера-раннера}
E2E_KEY=${E2E_KEY:?ключ подписи security.key}
E2E_CHANNEL=${E2E_CHANNEL:-0123456789abcdef0123456789abcdef}
E2E_SIGNATURE=$(printf %s "$E2E_CHANNEL" | openssl dgst -sha1 -hmac "$E2E_KEY" | sed 's/^.* //')

e2e_exec() { docker exec "$E2E_RUNNER" "$@"; }

# e2e_start <имя> — serve на /t/<имя>.toml, лог в /t/<имя>.log; ждёт /healthz.
e2e_start() {
  e2e_exec sh -c "/t/bsetup-pushd serve -config /t/$1.toml > /t/$1.log 2>&1 & echo \$! > /t/pid"
  for _ in $(seq 1 50); do
    e2e_exec curl -sf -m1 http://127.0.0.1:9090/healthz >/dev/null 2>&1 && break
    sleep 0.2
  done
  echo "запущен $1"
}

# e2e_alive — процесс сервера жив. Зомби — не жив: в раннере без init (PID 1 —
# sleep) вышедший процесс никто не подбирает, и kill -0 считал бы его живым
# (приёмка шага 27: «жив через 60 с» при записи «остановка завершена»).
e2e_alive() {
  e2e_exec sh -c 'p=$(cat /t/pid); kill -0 "$p" 2>/dev/null && ! grep -q "^State:[[:space:]]*Z" "/proc/$p/status" 2>/dev/null'
}

# e2e_stop — SIGTERM и ожидание выхода до минуты (мягкая остановка, FR-47).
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

# e2e_sub <n> [таймаут] — long-polling в фоне раннера, ответ в /t/sub<n>.out.
e2e_sub() {
  e2e_exec sh -c "curl -s -m ${2:-45} 'http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$E2E_CHANNEL.$E2E_SIGNATURE' > /t/sub$1.out 2>&1 &"
}

# e2e_pub <n> [таймаут] — публикация текстом на доверенный маршрут.
e2e_pub() {
  e2e_exec curl -s -o /dev/null -m "${2:-60}" -w "публикация $1: http=%{http_code} t=%{time_total}s\n" \
    -X POST -H 'Message-Expiry: 3600' --data "msg-$1" "http://127.0.0.1:8080/bitrix/pub/?CHANNEL_ID=$E2E_CHANNEL"
}

# e2e_ready — /readyz с телом и временем ответа.
e2e_ready() {
  e2e_exec curl -s -m 15 -w " http=%{http_code} t=%{time_total}s\n" http://127.0.0.1:9090/readyz | tr '\n' ' '
  echo
}

# e2e_metrics — доступность драйверов, их отказы и публикации.
e2e_metrics() {
  e2e_exec curl -s -m 10 http://127.0.0.1:9090/metrics |
    grep -E '^bsetup_push_(driver_up|driver_errors_total|publish|store_op_duration_seconds_count)' | grep -v '_bucket'
}

# e2e_subout <n> — начало ответа подписки <n>.
e2e_subout() {
  e2e_exec sh -c "head -c 300 /t/sub$1.out"
  echo
}

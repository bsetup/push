#!/usr/bin/env bash
# run.sh — compose из docs/deployment.md §3 работает (шаг 26, аудит П9-02,
# П6-02, П10-10).
#
#   test/compose/run.sh              # make test/compose
#
# Файлы compose извлекаются из документа по первой строке-комментарию, а не
# копируются: правка документа меняет и проверяемый файл, а исчезнувший блок
# — явный отказ. Для каждого: docker compose config, сборка образа из
# секции build, up, проба /healthz на 127.0.0.1:9090, затем публикация PHP на
# 127.0.0.1:9010 и её доставка подписчику на 8080 — из истории по курсору и
# живьём, ожидающему long-poll. Прежние файлы §3.3–§3.4 не поднимались вовсе:
# build: . без Dockerfile в корне, sqlite с адресом Redis, конфиг с
# публикацией на loopback контейнера.
#
# Проект compose — ${BSPUSH_COMPOSE_PROJECT:-bspush-compose}-<сценарий>; он
# снимается с томами (down -v) при любом исходе. Образ сценарий собирает под
# своим тегом bsetup-pushd:<проект> — тег bsetup-pushd:local из документа в
# извлечённом файле подменяется, чтобы не перезаписать образ разработчика, — и
# удаляет его после себя. Порты хоста — те, что в документе: 8080, 9010, 9090;
# занятый порт — отказ до первого контейнера.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
project=${BSPUSH_COMPOSE_PROJECT:-bspush-compose}
image="bsetup-pushd:$project"
work=$(mktemp -d)
export BSPUSH_SECURITY_KEY="compose-probe-key"
active=""

cleanup() {
  if [ -n "$active" ]; then
    docker compose -p "$active" -f "$work/compose.yaml" --project-directory "$root" down -v --remove-orphans >/dev/null 2>&1 || true
  fi
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  printf "compose: ОТКАЗ: %b\n" "$*" >&2
  [ -n "$active" ] && docker compose -p "$active" -f "$work/compose.yaml" --project-directory "$root" logs --no-color >&2 || true
  exit 1
}

# block <первая строка> — содержимое блока ```yaml раздела 3 документа.
block() {
  awk -v head="$1" '
    /^```yaml$/ { inside = 1; first = 1; buf = ""; next }
    inside && /^```$/ { if (hit) { printf "%s", buf; found = 1 } inside = 0; hit = 0; next }
    inside { if (first) { hit = ($0 == head); first = 0 } buf = buf $0 "\n" }
    END { exit found ? 0 : 1 }
  ' "$root/docs/deployment.md" || fail "в docs/deployment.md §3 нет блока «$1»"
}

for port in 8080 9010 9090; do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    fail "порт $port уже занят — файлы compose публикуют его"
  fi
done

sign() { printf '%s' "$1" | openssl dgst -sha1 -hmac "$BSPUSH_SECURITY_KEY" | awk '{print $NF}'; }

# scenario <имя> <первая строка блока> <канал> — один файл compose целиком.
scenario() {
  local name=$1 head=$2 priv=$3 compose
  compose=(docker compose -p "$project-$name" -f "$work/compose.yaml" --project-directory "$root")
  block "$head" | sed "s|^    image: bsetup-pushd:local$|    image: $image|" >"$work/compose.yaml"
  grep -q "^    image: $image$" "$work/compose.yaml" || fail "[$name] в файле нет image: bsetup-pushd:local — подменять нечего"

  "${compose[@]}" config --quiet || fail "[$name] docker compose config отверг файл"
  echo "compose: [$name] docker compose config — файл принят"
  # Без ключа файл отказывает сразу, а не поднимает сервер с пустым ключом.
  if (unset BSPUSH_SECURITY_KEY; "${compose[@]}" config --quiet >/dev/null 2>&1); then
    fail "[$name] без BSPUSH_SECURITY_KEY файл принимается — ключ обязан быть задан"
  fi

  active="$project-$name"
  "${compose[@]}" up -d --build --wait >/dev/null || fail "[$name] docker compose up не поднял сервисы"
  echo "compose: [$name] up — сервисы запущены"

  local ok=""
  for _ in $(seq 1 60); do
    [ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:9090/healthz || true)" = 200 ] && { ok=1; break; }
    sleep 0.5
  done
  [ -n "$ok" ] || fail "[$name] /healthz на 127.0.0.1:9090 не ответил 200"
  [ "$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:9090/readyz || true)" = 200 ] || fail "[$name] /readyz не 200: хранилище недоступно"
  echo "compose: [$name] /healthz и /readyz — 200"

  local ids code out
  ids="$priv.$(sign "$priv")"
  code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"history-$name\",\"params\":{}}" \
    "http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$priv" || true)
  [ "$code" = 200 ] || fail "[$name] публикация на 127.0.0.1:9010 — код $code"
  out=$(curl -s --max-time 50 "http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$ids&mid=00000000010000000000000000&revision=19" || true)
  grep -q "\"command\":\"history-$name\"" <<<"$out" || fail "[$name] докачка по курсору не вернула публикацию:\n$out"
  echo "compose: [$name] публикация :9010 → докачка подписчику :8080"

  curl -s --max-time 50 -o "$work/live" "http://127.0.0.1:8080/bitrix/sub/?CHANNEL_ID=$ids&revision=19" &
  local waiter=$! parked=""
  # Публикация до того, как опрос встал в реестр, ушла бы мимо него: ждём
  # соединение long-poll по метрике, а не по часам.
  for _ in $(seq 1 100); do
    { curl -s http://127.0.0.1:9090/metrics || true; } | grep -q '^bsetup_push_connections{transport="longpoll"} 1$' && { parked=1; break; }
    sleep 0.1
  done
  [ -n "$parked" ] || fail "[$name] ожидающий long-poll не встал в реестр"
  curl -s -o /dev/null -X POST -H 'message-expiry: 3600' \
    --data-binary "{\"module_id\":\"probe\",\"command\":\"live-$name\",\"params\":{}}" \
    "http://127.0.0.1:9010/bitrix/pub/?CHANNEL_ID=$priv" || fail "[$name] публикация на 127.0.0.1:9010 не принята"
  wait "$waiter" || fail "[$name] ожидающий long-poll не ответил"
  grep -q "\"command\":\"live-$name\"" "$work/live" || fail "[$name] живая доставка не дошла:\n$(cat "$work/live")"
  echo "compose: [$name] публикация :9010 → живая доставка подписчику :8080"

  "${compose[@]}" down -v --remove-orphans >/dev/null || fail "[$name] docker compose down"
  active=""
  echo "compose: [$name] down -v — сервисы и тома сняты"
}

scenario standalone '# compose.yaml: standalone — один контейнер, история в томе' aa000000000000000000000000000033
scenario redis '# compose.yaml: связка с Redis — шина, присутствие и история в Redis' bb000000000000000000000000000034
echo "compose: оба файла §3 поднимаются, отвечают /healthz и доставляют публикацию"

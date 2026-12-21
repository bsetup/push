#!/usr/bin/env bash
# run.sh — быстрый старт docs/deployment/quickstart.md исполняется как написан.
#
#   test/quickstart/run.sh           # make test/quickstart
#
# Первый блок запускается в одной оболочке, остальные — в другой. Вторая
# получает только напечатанное присваивание env_file. Перед ней сценарий
# ждёт /healthz: читатель в этом месте открывает второй терминал.
# Проверяются config, доставка опубликованного сообщения и inspect.
#
# Ключ задаёт документ: пресет без ключа отказывает (ADR-0006).
# Путь базы задаёт харнесс, чтобы читать и удалять только данные своего запуска.
# Нужны свободные порты 8080, 9010, 9090 — те, что слушает пресет standalone.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
doc=docs/deployment/quickstart.md
work=$(mktemp -d)

cleanup() {
  if [ -n "${serve_pid:-}" ]; then
    kill "$serve_pid" 2>/dev/null || true
    wait "$serve_pid" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

fail() { printf "quickstart: ОТКАЗ: %b\n" "$*" >&2; [ -f "$work/serve.log" ] && cat "$work/serve.log" >&2; exit 1; }

for port in 8080 9010 9090; do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    fail "порт $port уже занят — быстрый старт его слушает"
  fi
done

# Блоки ```bash раздела «## Быстрый старт», по одному на строку-разделитель.
awk '
  /^## / { section = ($0 == "## Быстрый старт") }
  section && /^```bash$/ { inside = 1; next }
  section && inside && /^```$/ { inside = 0; print "#-- конец блока"; next }
  section && inside { print }
' "$doc" >"$work/blocks.sh"
[ "$(grep -c '^#-- конец блока' "$work/blocks.sh")" -ge 3 ] || fail "в разделе «Быстрый старт» $doc нет трёх блоков bash"
grep -q 'bsetup-pushd serve ' "$work/blocks.sh" || fail "быстрый старт $doc не запускает serve"

awk '
  /^#-- конец блока$/ { exit }
  /bsetup-pushd serve / { sub(/[^[:space:]]/, "exec &") }
  { print }
' "$work/blocks.sh" >"$work/server.sh"
TMPDIR="$work" BSPUSH_STORE_DSN="$work/quickstart.db" bash -eu "$work/server.sh" >"$work/serve.log" 2>&1 &
serve_pid=$!
for _ in $(seq 1 100); do
  if curl -sf -o /dev/null http://127.0.0.1:9090/healthz; then break; fi
  sleep 0.1
done
curl -sf -o /dev/null http://127.0.0.1:9090/healthz || fail "сервер не ответил на /healthz"

{
  grep '^env_file=' "$work/serve.log" || fail "первый терминал не напечатал путь к файлу окружения"
  awk '/^#-- конец блока$/ { client = 1; next } client { print }' "$work/blocks.sh"
} >"$work/client.sh"
env -u BSPUSH_STORE_DSN -u BSPUSH_TENANT_DEFAULT_KEY bash -euo pipefail "$work/client.sh" >"$work/out" 2>&1 ||
  fail "второй терминал отказал:\n$(cat "$work/out")"
grep -q '^конфигурация корректна$' "$work/serve.log" || fail "config не подтвердил конфигурацию"
grep -q '"command":"hello"' "$work/out" || fail "подписчик не получил опубликованное сообщение:\n$(cat "$work/out")"
grep -q '^арендатор: default' "$work/out" || fail "inspect не показал арендатора default:\n$(cat "$work/out")"
grep -q '^история: 1 ' "$work/out" || fail "inspect не показал сообщение в истории канала:\n$(cat "$work/out")"
echo "quickstart: быстрый старт $doc исполнен как написан: config, serve, публикация, подписка, inspect"

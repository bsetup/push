#!/usr/bin/env bash
# run.sh — быстрый старт README.md исполняется так, как написан.
#
#   test/quickstart/run.sh           # make test/quickstart
#
# Блоки ```bash раздела «Быстрый старт» README.md склеиваются в один
# сценарий в порядке документа и исполняются из корня репозитория — так их и
# набирает читатель: export первого блока действуют во втором. Одна правка —
# строка serve уходит в фон, а сценарий ждёт /healthz, прежде чем идти
# дальше: читатель в этом месте открывает второй терминал. Проверяется то, что
# обещает текст: config проходит, подписчик получает опубликованное
# сообщение, inspect видит арендатора и историю канала.
#
# README задаёт ключ портала и путь базы вне /var/lib: пресет без ключа
# подписи отказывает (ADR-0006), а в /var/lib разработчик не пишет. Ключ
# проверяет первая же команда config, базу — serve. Нужны свободные порты
# 8080, 9010, 9090 — те, что слушает пресет standalone.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
work=$(mktemp -d)
db=./data/quickstart.db

cleanup() {
  if [ -f "$work/serve.pid" ]; then
    kill "$(cat "$work/serve.pid")" 2>/dev/null || true
    wait "$(cat "$work/serve.pid")" 2>/dev/null || true
  fi
  rm -f "$db" "$db-wal" "$db-shm"
  rm -rf "$work"
}
trap cleanup EXIT

fail() { printf "quickstart: ОТКАЗ: %b\n" "$*" >&2; [ -f "$work/serve.log" ] && cat "$work/serve.log" >&2; exit 1; }

for port in 8080 9010 9090; do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    fail "порт $port уже занят — быстрый старт его слушает"
  fi
done
rm -f "$db" "$db-wal" "$db-shm"

# Блоки ```bash раздела «## Быстрый старт», по одному на строку-разделитель.
awk '
  /^## / { section = ($0 == "## Быстрый старт") }
  section && /^```bash$/ { inside = 1; next }
  section && inside && /^```$/ { inside = 0; print "#-- конец блока"; next }
  section && inside { print }
' README.md >"$work/blocks.sh"
[ "$(grep -c '^#-- конец блока' "$work/blocks.sh")" -ge 3 ] || fail "в разделе «Быстрый старт» README.md нет трёх блоков bash"
grep -q 'bsetup-pushd serve ' "$work/blocks.sh" || fail "быстрый старт не запускает serve"

{
  echo 'set -euo pipefail'
  while IFS= read -r line; do
    case $line in
      *"bsetup-pushd serve "*)
        printf '%s >"%s/serve.log" 2>&1 &\necho $! >"%s/serve.pid"\n' "$line" "$work" "$work"
        printf 'for _ in $(seq 1 100); do curl -sf -o /dev/null http://127.0.0.1:9090/healthz && break; sleep 0.1; done\n'
        ;;
      *) printf '%s\n' "$line" ;;
    esac
  done <"$work/blocks.sh"
} >"$work/script.sh"

bash "$work/script.sh" >"$work/out" 2>&1 || fail "сценарий быстрого старта отказал:\n$(cat "$work/out")"
grep -q '^конфигурация корректна$' "$work/out" || fail "config не подтвердил конфигурацию:\n$(cat "$work/out")"
grep -q '"command":"hello"' "$work/out" || fail "подписчик не получил опубликованное сообщение:\n$(cat "$work/out")"
grep -q '^арендатор: default' "$work/out" || fail "inspect не показал арендатора default:\n$(cat "$work/out")"
grep -q '^история: 1 ' "$work/out" || fail "inspect не показал сообщение в истории канала:\n$(cat "$work/out")"
echo "quickstart: быстрый старт README.md исполнен как написан: config, serve, публикация, подписка, inspect"

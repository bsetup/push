#!/usr/bin/env bash
# make fuzz: поиск по каждой фазз-цели модуля в течение FUZZTIME (умолчание
# 30 с на цель). Цели находятся сами — go test -list по пакетам internal/, —
# поэтому новая цель попадает в прогон без правки этого файла. Находка
# останавливает прогон с ненулевым кодом, а go test записывает её входные
# данные в testdata/fuzz/<цель>/ пакета: исправив дефект, их коммитят как
# затравку (docs/development.md §6).
set -euo pipefail

fuzztime="${FUZZTIME:-30s}"
targets=0
for pkg in $(go list ./internal/...); do
  for target in $(go test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
    targets=$((targets + 1))
    echo "== ${pkg#bsetup-push/} ${target} (${fuzztime})"
    go test -run '^$' -fuzz "^${target}\$" -fuzztime "$fuzztime" "$pkg"
  done
done
if [ "$targets" -eq 0 ]; then
  echo "fuzz: не найдено ни одной фазз-цели" >&2
  exit 1
fi
echo "fuzz: ${targets} целей по ${fuzztime} — без находок"

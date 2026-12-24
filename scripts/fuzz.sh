#!/usr/bin/env bash
set -euo pipefail

fuzztime="${FUZZTIME:-30s}"
targets=0
for pkg in $(go list ./internal/...); do
  # В конвейере с || true ошибка сборки пакета была бы скрыта.
  list="$(go test -list '^Fuzz' "$pkg")"
  for target in $(printf '%s\n' "$list" | grep '^Fuzz' || true); do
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

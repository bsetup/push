#!/usr/bin/env bash
# run.sh — воспроизводимость SBOM выпуска (финальная проверка, Ф-В6;
# ADR-0047): make sbom дважды — с кешами этой машины и с пустыми GOMODCACHE и
# GOCACHE, каждый раз со своей установкой cyclonedx-gomod, — и оба SBOM каждой
# платформы обязаны совпасть байт в байт. Генератор, собранный go install без
# -trimpath, несёт пути своего кеша модулей, и его хеш в двух прогонах разный —
# это и проверяется первым: если бы хеши совпали, совпадение SBOM ничего бы не
# доказывало.
#
#   test/sbom/run.sh              # make test/sbom (нужна сеть: модули и генератор)
#
# Всё временное — во временном каталоге вне дерева (кеш модулей внутри дерева
# видит IDE, и её синхронизация модулей правила go.sum) и удаляется при любом
# исходе. Дерево после прогона обязано остаться чистым — это проверяется тоже.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
work=$(mktemp -d)
version=0.0.0-sbomtest

cleanup() { chmod -R u+w "$work" 2>/dev/null || true; rm -rf "$work"; }
trap cleanup EXIT
before=$(git status --porcelain)

sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }

echo "sbom: прогон A — кеши машины"
make --no-print-directory sbom VERSION="$version" DIST="$work/a" TOOLS="$work/tools-a" >"$work/a.log" 2>&1 ||
  { tail -20 "$work/a.log" >&2; echo "sbom: make sbom (A) отказал" >&2; exit 1; }
echo "sbom: прогон B — пустые GOMODCACHE и GOCACHE"
GOMODCACHE="$work/gomod" GOCACHE="$work/gocache" GOFLAGS=-modcacherw \
  make --no-print-directory sbom VERSION="$version" DIST="$work/b" TOOLS="$work/tools-b" >"$work/b.log" 2>&1 ||
  { tail -20 "$work/b.log" >&2; echo "sbom: make sbom (B) отказал" >&2; exit 1; }

tool_a=$(sha256 "$work/tools-a/cyclonedx-gomod")
tool_b=$(sha256 "$work/tools-b/cyclonedx-gomod")
if [ "$tool_a" = "$tool_b" ]; then
  echo "sbom: ОТКАЗ: генератор обоих прогонов собран одинаково ($tool_a) — проверка ничего не доказывает" >&2
  exit 1
fi
echo "sbom: генератор A $tool_a, B $tool_b — разные сборки"

failed=0
for arch in amd64 arm64; do
  f="bsetup-pushd-$version-linux-$arch.cdx.json"
  if cmp -s "$work/a/$f" "$work/b/$f"; then
    echo "sbom: OK   linux/$arch: SBOM совпадают байт в байт ($(sha256 "$work/a/$f"))"
  else
    echo "sbom: FAIL linux/$arch: SBOM расходятся:" >&2
    diff "$work/a/$f" "$work/b/$f" | head -20 >&2 || true
    failed=1
  fi
done
if [ "$(git status --porcelain)" != "$before" ]; then
  echo "sbom: FAIL make sbom изменил дерево:" >&2
  git status --porcelain >&2
  failed=1
fi
[ "$failed" -eq 0 ]

#!/usr/bin/env bash
# Архив через stdin: каталоги вне расшаренных Docker на macOS монтируются пустыми.
set -euo pipefail

[ $# -gt 0 ] || { echo "lintian.sh: не названо ни одного пакета" >&2; exit 2; }
for f in "$@"; do
  [ -f "$f" ] || { echo "lintian.sh: нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
image=bspush-lintian:debian13
name="${BSPUSH_CI_PREFIX:-bspush-ci}-lintian"

docker build -q -t "$image" -f "$here/lintian.Dockerfile" "$here" >/dev/null
COPYFILE_DISABLE=1 tar --no-xattrs -cf - "$@" |
  docker run --rm -i --network none --user 65534:65534 -e HOME=/tmp --name "$name" "$image" sh -c '
    set -e
    mkdir /tmp/p
    tar -C /tmp/p -xf -
    find /tmp/p -name "*.deb" -exec lintian --fail-on error,warning --display-info --pedantic {} +'
echo "lintian.sh: замечаний сверх подавленных нет, пакетов: $#"

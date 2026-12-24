#!/usr/bin/env bash
# Архив через stdin: каталоги вне расшаренных Docker на macOS монтируются пустыми.
set -euo pipefail

[ $# -gt 0 ] || { echo "lintian.sh: не названо ни одного пакета" >&2; exit 2; }
for f in "$@"; do
  [ -f "$f" ] || { echo "lintian.sh: нет файла пакета: $f" >&2; exit 2; }
done

here=$(cd "$(dirname "$0")" && pwd)
source "$here/../../scripts/dev-docker.sh"
tag=$(dev_docker_name bspush-lintian)
image="bspush-lintian:$tag"
build_attempted=0

cleanup() {
  if [ "$build_attempted" -eq 1 ]; then
    dev_docker_rm_image "$image"
  fi
}
dev_docker_trap cleanup

dev_docker_require_new_image "$image"
build_attempted=1

docker build -q -t "$image" -f "$here/lintian.Dockerfile" "$here" >/dev/null
COPYFILE_DISABLE=1 tar --no-xattrs -cf - "$@" |
  docker run --rm -i --network none --user 65534:65534 -e HOME=/tmp "$image" sh -c '
    set -e
    mkdir /tmp/p
    tar -C /tmp/p -xf -
    find /tmp/p -name "*.deb" -exec lintian --fail-on error,warning --display-info --pedantic {} +'
echo "lintian.sh: замечаний сверх подавленных нет, пакетов: $#"

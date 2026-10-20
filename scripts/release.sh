#!/usr/bin/env bash
# release.sh — выпуск из тега (шаг 25, ADR-0047): make release.
#
#   scripts/release.sh            # полный набор выпуска в dist/release/
#   scripts/release.sh version    # версия выпуска: тег vX.Y.Z[-пре] на HEAD без «v»
#
# Версия выпуска берётся только из тега на HEAD и только на чистом дереве:
# бинарь, пакеты и образ получают одну и ту же строку (NFR-30, П10-01), а
# выпуск собирается ровно из того, что лежит в теге. Неотслеживаемый файл —
# тоже грязь: контекст сборки образа (COPY . .) увёз бы его в слой.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

die() { echo "release: $*" >&2; exit 1; }

# semver без метаданных сборки: «+» в версии dpkg законен, но версию образа и
# тег реестра он ломает, а выпуск обязан нести одну строку везде.
semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'

release_version() {
  git rev-parse --git-dir >/dev/null 2>&1 || die "каталог $root — не репозиторий git"

  local dirty
  dirty=$(git status --porcelain --untracked-files=normal)
  [ -z "$dirty" ] || die "дерево не чистое — выпуск собирается только из закоммиченного:
$dirty"

  local tags=() tag
  while IFS= read -r tag; do
    [[ $tag =~ $semver ]] && tags+=("$tag")
  done < <(git tag --points-at HEAD)
  case ${#tags[@]} in
    0) die "нет тега vX.Y.Z[-пре] на HEAD ($(git rev-parse --short HEAD)) — выпуск собирается только из тега" ;;
    1) ;;
    *) die "несколько тегов версии на HEAD: ${tags[*]} — версия выпуска неоднозначна" ;;
  esac
  echo "${tags[0]#v}"
}

case "${1:-build}" in
  version)
    release_version
    exit 0
    ;;
  build) ;;
  *) die "неизвестная подкоманда «$1»: build или version" ;;
esac

version=$(release_version)
sde=$(git log -1 --format=%ct HEAD)
revision=$(git rev-parse HEAD)
out=dist/release
echo "release: выпуск $version, коммит $revision, SOURCE_DATE_EPOCH=$sde"

rm -rf "$out"
mkdir -p "$out"
make --no-print-directory VERSION="$version" SOURCE_DATE_EPOCH="$sde" REVISION="$revision" \
  build/linux package/deb

for arch in amd64 arm64; do
  cp "dist/bsetup-pushd-linux-$arch" "$out/bsetup-pushd-$version-linux-$arch"
done
# Имя пакета в выпуске — без «~» версии dpkg: GitHub переименовывает файлы со
# служебными символами при загрузке, и SHA256SUMS разошёлся бы с выложенным.
# Версию dpkg внутри пакета это не трогает.
for dist in bookworm trixie; do
  debversion=$(bash build/package/deb/build.sh debversion --version "$version" --dist "$dist")
  for arch in amd64 arm64; do
    cp "dist/bsetup-pushd_${debversion}_${arch}.deb" "$out/bsetup-pushd_${version}_${dist}_${arch}.deb"
  done
done

sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
(cd "$out" && sha256 -- * > SHA256SUMS)
echo "release: готово — $out"
ls -l "$out"

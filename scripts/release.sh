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
dists=(bookworm trixie)
archs=(amd64 arm64)
echo "release: выпуск $version, коммит $revision, SOURCE_DATE_EPOCH=$sde"

rm -rf "$out"
mkdir -p "$out"
# Образ выпуска — без кеша сборки: слой из кеша несёт mtime той сборки, что
# его положила, — rewrite-timestamp только срезает время новее
# SOURCE_DATE_EPOCH, — и архив зависел бы от истории сборок на машине.
make --no-print-directory VERSION="$version" SOURCE_DATE_EPOCH="$sde" REVISION="$revision" \
  DOCKER_BUILD_FLAGS="--no-cache" build/linux package/deb sbom package/oci

for arch in "${archs[@]}"; do
  cp "dist/bsetup-pushd-linux-$arch" "$out/bsetup-pushd-$version-linux-$arch"
  cp "dist/bsetup-pushd-$version-linux-$arch.cdx.json" "$out/"
done
# Имя пакета в выпуске — без «~» версии dpkg: GitHub переименовывает файлы со
# служебными символами при загрузке, и SHA256SUMS разошёлся бы с выложенным.
# Версию dpkg внутри пакета это не трогает.
for dist in "${dists[@]}"; do
  debversion=$(bash build/package/deb/build.sh debversion --version "$version" --dist "$dist")
  for arch in "${archs[@]}"; do
    cp "dist/bsetup-pushd_${debversion}_${arch}.deb" "$out/bsetup-pushd_${version}_${dist}_${arch}.deb"
  done
done
cp "dist/bsetup-pushd-$version-oci.tar" "$out/"
cp THIRD_PARTY_LICENSES "$out/"

# Проверка набора: версия у бинаря, пакетов и образа — тег. Бинарь этой
# архитектуры запускается в контейнере без сети (сам файл уходит туда через
# stdin, монтировать нечего); пакеты и образ обеих архитектур несут ровно
# этот бинарь — сверяется sha256, — значит и версию.
sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
digest() { sha256 "$1" | cut -d' ' -f1; }
fail=0
check() { if [ "$2" = "$3" ]; then echo "release: OK   $1"; else echo "release: FAIL $1: «$2», ожидалось «$3»" >&2; fail=1; fi; }

host=$(go env GOARCH)
probe_image="debian:13-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f"
printed=$(docker run --rm -i --network none --name "${BSPUSH_CI_PREFIX:-bspush}-release-probe" "$probe_image" \
  sh -c 'cat > /b && chmod +x /b && /b version' < "$out/bsetup-pushd-$version-linux-$host")
check "bsetup-pushd version (linux/$host)" "$printed" "$version"

for dist in "${dists[@]}"; do
  for arch in "${archs[@]}"; do
    deb="$out/bsetup-pushd_${version}_${dist}_${arch}.deb"
    data=$(ar t "$deb" | grep '^data\.tar')
    control=$(ar t "$deb" | grep '^control\.tar')
    check "$dist/$arch: версия пакета" \
      "$(ar p "$deb" "$control" | tar -xOJf - ./control | sed -n 's/^Version: //p')" \
      "$(bash build/package/deb/build.sh debversion --version "$version" --dist "$dist")"
    check "$dist/$arch: бинарь пакета — бинарь выпуска" \
      "$(ar p "$deb" "$data" | tar -xOJf - ./usr/bin/bsetup-pushd | sha256 | cut -d' ' -f1)" \
      "$(digest "$out/bsetup-pushd-$version-linux-$arch")"
  done
done

while read -r plat labels; do
  arch=${plat#linux/}
  check "образ $plat: метка версии" "$(sed -n 's/^version=\([^ ]*\).*/\1/p' <<<"$labels")" "$version"
  check "образ $plat: бинарь образа — бинарь выпуска" "$(sed -n 's/.*binary=\([0-9a-f]*\).*/\1/p' <<<"$labels")" \
    "$(digest "$out/bsetup-pushd-$version-linux-$arch")"
done < <(go run ./scripts/oci inspect "$out/bsetup-pushd-$version-oci.tar")
[ "$fail" -eq 0 ] || die "набор выпуска не прошёл проверку"

(cd "$out" && sha256 -- * > SHA256SUMS)
echo "release: готово — $out"
ls -l "$out"

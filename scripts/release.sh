#!/usr/bin/env bash
# Неотслеживаемые файлы попадают в контекст сборки образа (COPY . .).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

die() { echo "release: $*" >&2; exit 1; }
trap 'echo "release: отказ в строке $LINENO: $BASH_COMMAND" >&2' ERR

# «+» ломает тег образа; пререлиз с цифры делает версию dpkg
# старше выпуска (1.0.0-1-1~bookworm1 > 1.0.0-1~bookworm1).
semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[A-Za-z][0-9A-Za-z-]*(\.[0-9A-Za-z-]+)*)?$'

release_version() {
  git rev-parse --git-dir >/dev/null 2>&1 || die "каталог $root — не репозиторий git"

  # В подстановке команды set -e не действует: отказ git status иначе
  # выглядел бы чистым деревом.
  local dirty
  dirty=$(git status --porcelain --untracked-files=normal) || die "git status не выполнился — чистоту дерева проверить нечем"
  [ -z "$dirty" ] || die "дерево не чистое — выпуск собирается только из закоммиченного:
$dirty"

  local head tags tag
  head=$(git rev-parse --short HEAD) || die "git rev-parse не выполнился — HEAD не определён"
  tags=$(git tag --points-at HEAD --list 'v[0-9]*') || die "git tag не выполнился — теги HEAD не прочитать"
  if [ -n "${RELEASE_TAG:-}" ]; then
    tag=$RELEASE_TAG
    grep -qxF -- "$tag" <<<"$tags" || die "тег $tag не стоит на HEAD ($head) — выпуск собирается только из тега на HEAD"
  else
    case $(grep -c . <<<"$tags" || true) in
      0) die "нет тега vX.Y.Z[-пре] на HEAD ($head) — выпуск собирается только из тега" ;;
      1) tag=$tags ;;
      *) die "несколько тегов версии на HEAD: $(tr '\n' ' ' <<<"$tags")— укажите тег выпуска: RELEASE_TAG=<тег> make release" ;;
    esac
  fi

  if [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[0-9] ]]; then
    die "пререлиз тега $tag начинается с цифры: версия dpkg вышла бы старше выпуска; пререлиз — с буквы (rc.1, beta.2)"
  fi
  [[ $tag =~ $semver ]] || die "тег $tag не вида vX.Y.Z[-пре] (semver без метаданных сборки, пререлиз — с буквы)"
  echo "${tag#v}"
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

# cyclonedx-gomod через go-git отказывает в связанном worktree
# с «git: object not found»; проверяем до сборки.
git_dir=$(cd "$(git rev-parse --git-dir)" && pwd -P) || die "git rev-parse --git-dir не выполнился"
common_dir=$(cd "$(git rev-parse --git-common-dir)" && pwd -P) || die "git rev-parse --git-common-dir не выполнился"
[ "$git_dir" = "$common_dir" ] ||
  die "каталог $root — связанное рабочее дерево (git worktree): SBOM в нём не собрать; выпуск — в обычном клоне тега (docs/development/release.md)"

sde=$(git log -1 --format=%ct HEAD)
revision=$(git rev-parse HEAD)
out="dist/release/$version"
dists=(bookworm trixie)
archs=(amd64 arm64)
echo "release: выпуск $version, коммит $revision, SOURCE_DATE_EPOCH=$sde"

rm -rf "$out"
mkdir -p "$out"
# Кешированный слой может иметь mtime старше SOURCE_DATE_EPOCH:
# rewrite-timestamp его не меняет, и архив зависит от истории сборок.
make --no-print-directory VERSION="$version" SOURCE_DATE_EPOCH="$sde" REVISION="$revision" \
  DOCKER_BUILD_FLAGS="--no-cache" build/linux package/deb sbom package/oci

for arch in "${archs[@]}"; do
  cp "dist/bsetup-pushd-linux-$arch" "$out/bsetup-pushd-$version-linux-$arch"
  cp "dist/bsetup-pushd-$version-linux-$arch.cdx.json" "$out/"
done
# GitHub переименовывает файлы с «~», из-за чего SHA256SUMS
# не совпал бы с опубликованными файлами.
for dist in "${dists[@]}"; do
  debversion=$(bash build/package/deb/build.sh debversion --version "$version" --dist "$dist")
  for arch in "${archs[@]}"; do
    cp "dist/bsetup-pushd_${debversion}_${arch}.deb" "$out/bsetup-pushd_${version}_${dist}_${arch}.deb"
  done
done
cp "dist/bsetup-pushd-$version-oci.tar" "$out/"
cp THIRD_PARTY_LICENSES "$out/"

# Бинарь передаётся контейнеру по stdin: монтировать нечего.
# Присваивание результата команды не даёт её отказу стать пустым циклом.
sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
digest() { sha256 "$1" | cut -d' ' -f1; }
fail=0
check() { if [ "$2" = "$3" ]; then echo "release: OK   $1"; else echo "release: FAIL $1: «$2», ожидалось «$3»" >&2; fail=1; fi; }

host=$(go env GOARCH)
probe_image="debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979"
printed=$(docker run --rm -i --network none --name "${BSPUSH_CI_PREFIX:-bspush}-release-probe" "$probe_image" \
  sh -c 'cat > /b && chmod +x /b && /b version' < "$out/bsetup-pushd-$version-linux-$host") ||
  die "бинарь linux/$host не запустился в контейнере"
check "bsetup-pushd version (linux/$host)" "$printed" "$version"

for dist in "${dists[@]}"; do
  for arch in "${archs[@]}"; do
    deb="$out/bsetup-pushd_${version}_${dist}_${arch}.deb"
    members=$(ar t "$deb") || die "$deb не читается как архив ar"
    control=$(grep '^control\.tar' <<<"$members") || die "$deb без control.tar"
    data=$(grep '^data\.tar' <<<"$members") || die "$deb без data.tar"
    debversion=$(ar p "$deb" "$control" | tar -xOJf - ./control | sed -n 's/^Version: //p')
    check "$dist/$arch: версия пакета" "$debversion" \
      "$(bash build/package/deb/build.sh debversion --version "$version" --dist "$dist")"
    shipped=$(ar p "$deb" "$data" | tar -xOJf - ./usr/bin/bsetup-pushd | sha256 | cut -d' ' -f1)
    check "$dist/$arch: бинарь пакета — бинарь выпуска" "$shipped" "$(digest "$out/bsetup-pushd-$version-linux-$arch")"
  done
done

inspected=$(go run ./scripts/oci inspect "$out/bsetup-pushd-$version-oci.tar") ||
  die "scripts/oci inspect не прочитал архив образа — образ не проверен"
check "платформы образа" "$(cut -d' ' -f1 <<<"$inspected" | sort | tr '\n' ' ')" "linux/amd64 linux/arm64 "
while read -r plat labels; do
  arch=${plat#linux/}
  check "образ $plat: метка версии" "$(sed -n 's/^version=\([^ ]*\).*/\1/p' <<<"$labels")" "$version"
  check "образ $plat: ревизия" "$(sed -n 's/.*revision=\([^ ]*\).*/\1/p' <<<"$labels")" "$revision"
  check "образ $plat: бинарь образа — бинарь выпуска" "$(sed -n 's/.*binary=\([0-9a-f]*\).*/\1/p' <<<"$labels")" \
    "$(digest "$out/bsetup-pushd-$version-linux-$arch")"
done <<<"$inspected"
# cyclonedx-gomod через go-git сам берёт версию из git.
for arch in "${archs[@]}"; do
  sbom=$(go run ./scripts/sbom inspect "$out/bsetup-pushd-$version-linux-$arch.cdx.json") ||
    die "scripts/sbom inspect не прочитал SBOM linux/$arch — SBOM не проверен"
  check "SBOM linux/$arch: версия" "${sbom%% *}" "v$version"
  check "SBOM linux/$arch: платформа" "${sbom#* }" "linux/$arch"
done
[ "$fail" -eq 0 ] || die "набор выпуска не прошёл проверку — SHA256SUMS не записан"

(cd "$out" && sha256 -- * > SHA256SUMS)
echo "release: готово — $out"
ls -l "$out"

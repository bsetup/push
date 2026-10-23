#!/usr/bin/env bash
# release.sh — выпуск из тега (шаг 25, ADR-0047): make release.
#
#   scripts/release.sh            # полный набор выпуска в dist/release/<версия>/
#   scripts/release.sh version    # версия выпуска: тег vX.Y.Z[-пре] на HEAD без «v»
#   RELEASE_TAG=v1.0.0 make release   # тег явно — если их на HEAD несколько
#
# Версия выпуска берётся только из тега на HEAD и только на чистом дереве:
# бинарь, пакеты и образ получают одну и ту же строку (NFR-30, П10-01), а
# выпуск собирается ровно из того, что лежит в теге. Неотслеживаемый файл —
# тоже грязь: контекст сборки образа (COPY . .) увёз бы его в слой. После
# приёмки кандидата без правок на тот же коммит ставится тег выпуска, и тегов
# версии на HEAD становится два: тогда выпуск называет свой тег RELEASE_TAG
# (в CI — имя тега, по которому он запущен).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

die() { echo "release: $*" >&2; exit 1; }
# Ни одного молчаливого отказа: упавшая команда под set -e называет себя.
trap 'echo "release: отказ в строке $LINENO: $BASH_COMMAND" >&2' ERR

# semver без метаданных сборки, пререлиз — с буквы. «+» в версии dpkg законен,
# но версию образа и тег реестра он ломает. Пререлиз с цифры (v1.0.0-1) дал
# бы версию dpkg 1.0.0-1-1~bookworm1 — старше выпуска 1.0.0-1~bookworm1.
semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[A-Za-z][0-9A-Za-z-]*(\.[0-9A-Za-z-]+)*)?$'

release_version() {
  git rev-parse --git-dir >/dev/null 2>&1 || die "каталог $root — не репозиторий git"

  # Функция работает и в подстановке команды (version=$(release_version)),
  # а там set -e не действует ни в bash 3.2, ни в 5.x: каждая команда
  # отказывает явно, иначе упавший git status выглядел бы чистым деревом.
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

# Связанное рабочее дерево (git worktree): .git в нём — файл, и
# cyclonedx-gomod, читающий репозиторий сам (go-git), отказывает «git: object
# not found» уже после сборки бинарей и пакетов. Отказ — до сборки.
git_dir=$(cd "$(git rev-parse --git-dir)" && pwd -P) || die "git rev-parse --git-dir не выполнился"
common_dir=$(cd "$(git rev-parse --git-common-dir)" && pwd -P) || die "git rev-parse --git-common-dir не выполнился"
[ "$git_dir" = "$common_dir" ] ||
  die "каталог $root — связанное рабочее дерево (git worktree): SBOM в нём не собрать; выпуск — в обычном клоне тега (docs/development.md §10)"

sde=$(git log -1 --format=%ct HEAD)
revision=$(git rev-parse HEAD)
out="dist/release/$version"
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
# этот бинарь — сверяется sha256, — значит и версию. Каждый результат — в
# переменную присваиванием: отказ команды останавливает выпуск, а не
# превращается в пустой цикл проверок.
sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
digest() { sha256 "$1" | cut -d' ' -f1; }
fail=0
check() { if [ "$2" = "$3" ]; then echo "release: OK   $1"; else echo "release: FAIL $1: «$2», ожидалось «$3»" >&2; fail=1; fi; }

host=$(go env GOARCH)
probe_image="debian:13-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f"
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

# Образ: ровно две платформы, у каждой — метка версии тега, метка ревизии
# коммита тега и бинарь выпуска своей архитектуры.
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
# SBOM: версия основного компонента — тег выпуска, платформа — своя. Генератор
# берёт версию из git сам (cyclonedx-gomod, go-git), и SBOM чужого коммита
# или чужой платформы иначе ушёл бы в выпуск незамеченным.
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

#!/usr/bin/env bash
# Исходный пакет требует недоступный в Debian Go 1.27 (ADR-0030).

set -euo pipefail
# При umask 002 каталоги получили бы 0775 и сборка зависела бы от оболочки.
umask 022

pkg="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root="$(cd "$pkg/../.." && pwd)"

revision="${DEB_REVISION:-1}"
distrevision="${DEB_DIST_REVISION:-1}"
maintainer="${DEB_MAINTAINER:-Феликс Антуфьев <felix@etih.tech>}"

die() { echo "build.sh: $*" >&2; exit 1; }

usage() {
  cat >&2 <<'EOF'
использование:
  build.sh stage      --dest <каталог> --version <версия> --dist <bookworm|trixie> --arch <amd64|arm64> --binary <файл>
  build.sh deb        --out  <каталог> --version <версия> --dist <bookworm|trixie> --arch <amd64|arm64> --binary <файл>
  build.sh debversion --version <версия> --dist <bookworm|trixie>
EOF
}

command="${1:-}"
[ $# -gt 0 ] && shift || true
case "$command" in
  stage|deb|debversion) ;;
  *) usage; die "неизвестная подкоманда «${command:-нет}»" ;;
esac

dest=""; out=""; version=""; dist=""; arch=""; binary=""
while [ $# -gt 0 ]; do
  [ $# -ge 2 ] || { usage; die "флаг $1 без значения"; }
  case "$1" in
    --dest)    dest="$2" ;;
    --out)     out="$2" ;;
    --version) version="$2" ;;
    --dist)    dist="$2" ;;
    --arch)    arch="$2" ;;
    --binary)  binary="$2" ;;
    *) usage; die "неизвестный флаг $1" ;;
  esac
  shift 2
done

case "$dist" in
  bookworm) image="debian:12-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c" ;;
  trixie)   image="debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979" ;;
  *) die "дистрибутив «${dist}» не поддерживается: пакеты собираются для bookworm и trixie" ;;
esac
image="${DEB_BUILDER_IMAGE:-$image}"

[ -n "$version" ] || die "не задана --version"

if [ "$command" != "debversion" ]; then
  case "$arch" in
    amd64) machine=3e00 ;;  # EM_X86_64
    arm64) machine=b700 ;;  # EM_AARCH64
    *) die "архитектура «${arch}» не поддерживается: пакеты собираются для amd64 и arm64" ;;
  esac

  [ -f "$binary" ] || die "бинаря «${binary}» нет или это не файл"

  header=$(od -An -v -tx1 -N20 "$binary" | tr -d ' \n')
  [ "${header:0:8}" = 7f454c46 ] || die "бинарь «${binary}» — не ELF"
  [ "${header:8:4}" = 0201 ] || die "бинарь «${binary}» — не ELF64 little-endian"
  [ "${header:36:4}" = "$machine" ] ||
    die "архитектура ELF бинаря «${binary}» (e_machine ${header:36:4}) не совпадает с --arch ${arch} (${machine})"

  sde="${SOURCE_DATE_EPOCH:-$(git -C "$root" log -1 --format=%ct 2>/dev/null || echo 0)}"
  [[ $sde =~ ^[0-9]+$ ]] || die "SOURCE_DATE_EPOCH=«${sde}» — не число секунд"
fi

date_of() { LC_ALL=C TZ=UTC date -u -d "@$sde" "$1" 2>/dev/null || LC_ALL=C TZ=UTC date -u -r "$sde" "$1"; }

# dpkg сортирует «~» раньше выпуска; dev-версия должна начинаться с цифры
# и оставаться младше выпусков.
[[ $version =~ ^[0-9A-Za-z.~+-]+$ ]] ||
  die "версия «${version}» содержит символы вне версии dpkg (допустимы буквы, цифры и . + ~ -)"
upstream="$version"
if [[ $upstream =~ ^([0-9]+\.[0-9]+\.[0-9]+)-([A-Za-z].*)$ ]]; then
  upstream="${BASH_REMATCH[1]}~${BASH_REMATCH[2]}"
elif ! [[ $upstream =~ ^[0-9]+\.[0-9]+\.[0-9]+ ]]; then
  upstream="0~$upstream"
fi

# trixie сортируется после bookworm, чтобы обновление дистрибутива обновило пакет.
debversion="$upstream-$revision~$dist$distrevision"

# shellcheck source=build/package/deb/stage.sh
. "$pkg/deb/stage.sh"

case "$command" in
  debversion)
    echo "$debversion"
    ;;

  stage)
    [ -n "$dest" ] || die "не задан --dest"
    stage_tree "$dest"
    ;;

  deb)
    [ -n "$out" ] || die "не задан --out"
    mkdir -p "$out"
    out="$(cd "$out" && pwd)"

    tmp="$(mktemp -d "$out/.build.XXXXXX")"
    trap 'rm -rf "$tmp"' EXIT
    stage_tree "$tmp/tree"
    deb="$out/bsetup-pushd_${debversion}_${arch}.deb"

    case "${DEB_SEAL:-docker}" in
      local)
        command -v dpkg-deb >/dev/null 2>&1 || die "DEB_SEAL=local, но dpkg-deb в системе нет"
        dpkg-deb --build --root-owner-group "$tmp/tree" "$deb"
        ;;
      docker)
        command -v docker >/dev/null 2>&1 ||
          die "нет docker — запечатать пакет нечем (DEB_SEAL=local — системный dpkg-deb)"
        # На macOS нерасшаренный каталог Docker монтирует пустым.
        COPYFILE_DISABLE=1 tar -C "$tmp/tree" --no-xattrs -cf - . |
          docker run --rm -i --network none --name "${BSPUSH_CI_PREFIX:-bspush}-deb-seal-$$" \
            -e SOURCE_DATE_EPOCH="$sde" "$image" sh -c '
              set -e
              mkdir /tree
              tar -C /tree -xf -
              dpkg-deb --build --root-owner-group /tree /out.deb >&2
              cat /out.deb' > "$tmp/out.deb"
        mv "$tmp/out.deb" "$deb"
        ;;
      *) die "DEB_SEAL=«${DEB_SEAL}»: docker или local" ;;
    esac
    echo "build.sh: $deb"
    ;;
esac

#!/usr/bin/env bash
# Сборка DEB-пакета bsetup-pushd для Debian 12 (bookworm) и Debian 13 (trixie).
#
# Пакет собирается dpkg-deb из подготовленного дерева, а не dpkg-buildpackage
# из исходного пакета Debian (ADR-0030): Go 1.26 в этих дистрибутивах нет, и
# Build-Depends на golang-go был бы заведомо неудовлетворим. Практическое
# следствие для здешней дисциплины — раскладка (подкоманда stage) выполняется
# без dpkg вовсе, поэтому состав пакета проверяется обычными тестами Go в
# make audit, а не глазами в контейнере.
#
#   build.sh stage --dest <каталог> --version <версия> --dist <кодовое имя> \
#                  --arch <amd64|arm64> --binary <файл>
#   build.sh deb   --out  <каталог> ... то же самое
#
# Переменные окружения: SOURCE_DATE_EPOCH (момент сборки, по умолчанию —
# время коммита HEAD), DEB_REVISION (по умолчанию 1), DEB_MAINTAINER,
# DEB_SEAL (docker — dpkg-deb закреплённого образа, по умолчанию; local —
# системный), DEB_BUILDER_IMAGE (образ вместо закреплённого),
# BSPUSH_CI_PREFIX (префикс имени контейнера запечатывания).

set -euo pipefail
# Права каталогов дерева не зависят от umask того, кто собирает: под umask 002
# они вышли бы 0775, и пакет зависел бы от настроек оболочки (П10-06).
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

# Запечатывает dpkg-deb образа того дистрибутива, для которого пакет, —
# закреплённого по digest: у разработчика и в CI dpkg один, и пакет одного
# коммита совпадает байт в байт (ADR-0047).
case "$dist" in
  bookworm) image="debian:12-slim@sha256:7c7b2c966bc9ee8cedfeef67e0e279108992c77681fa595db4a9d65c06ccc587" ;;
  trixie)   image="debian:13-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f" ;;
  *) die "дистрибутив «${dist}» не поддерживается: пакеты собираются для bookworm и trixie" ;;
esac
image="${DEB_BUILDER_IMAGE:-$image}"

[ -n "$version" ] || die "не задана --version"

# Архитектура и бинарь нужны только раскладке: debversion печатает версию
# пакета без них.
if [ "$command" != "debversion" ]; then
  case "$arch" in
    amd64) machine=3e00 ;;  # EM_X86_64
    arm64) machine=b700 ;;  # EM_AARCH64
    *) die "архитектура «${arch}» не поддерживается: пакеты собираются для amd64 и arm64" ;;
  esac

  [ -f "$binary" ] || die "бинаря «${binary}» нет или это не файл"

  # Архитектура пакета задаётся флагом, а бинарь подаётся любой: без сверки
  # заголовка ELF пакет arm64 с бинарём amd64 собирался молча (П10-11).
  header=$(od -An -v -tx1 -N20 "$binary" | tr -d ' \n')
  [ "${header:0:8}" = 7f454c46 ] || die "бинарь «${binary}» — не ELF"
  [ "${header:8:4}" = 0201 ] || die "бинарь «${binary}» — не ELF64 little-endian"
  [ "${header:36:4}" = "$machine" ] ||
    die "архитектура ELF бинаря «${binary}» (e_machine ${header:36:4}) не совпадает с --arch ${arch} (${machine})"

  sde="${SOURCE_DATE_EPOCH:-$(git -C "$root" log -1 --format=%ct 2>/dev/null || echo 0)}"
  [[ $sde =~ ^[0-9]+$ ]] || die "SOURCE_DATE_EPOCH=«${sde}» — не число секунд"
fi

# date_of <формат> — момент сборки в UTC: date GNU (-d @N) или BSD (-r N).
date_of() { LC_ALL=C TZ=UTC date -u -d "@$sde" "$1" 2>/dev/null || LC_ALL=C TZ=UTC date -u -r "$sde" "$1"; }

# Апстрим-версия пакета выводится из версии продукта — той же строки, что
# вшита в бинарь (ADR-0047). Пререлиз semver (1.0.0-rc.1) становится «~»:
# dpkg сортирует «~» раньше пустоты, и кандидат на выпуск младше выпуска, а
# с «-» был бы старше. Версия не вида X.Y.Z — dev-сборка из хеша коммита —
# получает «0~»: версия dpkg обязана начинаться с цифры и не может обгонять
# настоящие выпуски.
[[ $version =~ ^[0-9A-Za-z.~+-]+$ ]] ||
  die "версия «${version}» содержит символы вне версии dpkg (допустимы буквы, цифры и . + ~ -)"
upstream="$version"
if [[ $upstream =~ ^([0-9]+\.[0-9]+\.[0-9]+)-([A-Za-z].*)$ ]]; then
  upstream="${BASH_REMATCH[1]}~${BASH_REMATCH[2]}"
elif ! [[ $upstream =~ ^[0-9]+\.[0-9]+\.[0-9]+ ]]; then
  upstream="0~$upstream"
fi

# Ревизия несёт кодовое имя дистрибутива: апстрим один, пакета два, и версия
# trixie обязана быть старше версии bookworm при апгрейде дистрибутива —
# «~» сортируется раньше пустоты, а bookworm лексикографически раньше trixie.
debversion="$upstream-$revision~$dist$distrevision"

# Раскладка дерева — отдельным файлом: функция stage_tree читает переменные,
# вычисленные выше (версии, архитектура, бинарь, момент сборки).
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
        # Дерево уходит в контейнер архивом через stdin, а не монтированием:
        # каталог вне расшаренных в Docker на macOS приезжал в контейнер пустым
        # (П10-15). Без сети: dpkg-deb она не нужна.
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

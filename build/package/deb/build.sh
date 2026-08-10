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
# Переменные окружения: DEB_REVISION (по умолчанию 1), DEB_MAINTAINER,
# DEB_BUILDER_IMAGE (образ, в котором зовётся dpkg-deb, если его нет в
# системе — на macOS его нет).

set -euo pipefail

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
  bookworm) image="debian:12-slim" ;;
  trixie)   image="debian:13-slim" ;;
  *) die "дистрибутив «${dist}» не поддерживается: пакеты собираются для bookworm и trixie" ;;
esac
image="${DEB_BUILDER_IMAGE:-$image}"

[ -n "$version" ] || die "не задана --version"

# Архитектура и бинарь нужны только раскладке: debversion зовётся из Makefile
# до сборки, чтобы вшить в бинарь ту же версию, что уедет в DEBIAN/control.
if [ "$command" != "debversion" ]; then
  case "$arch" in
    amd64|arm64) ;;
    *) die "архитектура «${arch}» не поддерживается: пакеты собираются для amd64 и arm64" ;;
  esac

  [ -f "$binary" ] || die "бинаря «${binary}» нет или это не файл"
fi

# Ревизия несёт кодовое имя дистрибутива: апстрим один, пакета два, и версия
# trixie обязана быть старше версии bookworm при апгрейде дистрибутива —
# «~» сортируется раньше пустоты, а bookworm лексикографически раньше trixie.
debversion="$version-$revision~$dist$distrevision"

md5_of() {
  if command -v md5sum >/dev/null 2>&1; then
    md5sum "$1" | cut -d' ' -f1
  else
    md5 -q "$1"
  fi
}

stage_tree() {
  local tree="$1"

  rm -rf "$tree"
  mkdir -p "$tree"

  install_file() { # <источник> <путь в пакете> <права>
    local src="$1" dst="$2" mode="$3"
    mkdir -p "$(dirname "$tree$dst")"
    cp "$src" "$tree$dst"
    chmod "$mode" "$tree$dst"
  }

  install_file "$binary"                             /usr/bin/bsetup-pushd                            0755
  install_file "$pkg/systemd/bsetup-pushd.service"   /usr/lib/systemd/system/bsetup-pushd.service     0644
  install_file "$root/configs/standalone.toml"       /etc/bsetup-pushd/config.toml                    0640
  install_file "$pkg/default/bsetup-pushd"           /etc/default/bsetup-pushd                        0640
  install_file "$pkg/logrotate/bsetup-pushd"         /etc/logrotate.d/bsetup-pushd                    0644

  # Пресеты едут все, какие есть в репозитории, а не выбранный список: забытый
  # в списке файл обнаружился бы на чужой машине, где его нечем заменить.
  local preset
  for preset in "$root"/configs/*.toml; do
    install_file "$preset" "/usr/share/bsetup-pushd/examples/$(basename "$preset")" 0644
  done

  mkdir -p "$tree/usr/share/doc/bsetup-pushd"
  { cat "$pkg/deb/copyright.head"; cat "$root/LICENSE"; } > "$tree/usr/share/doc/bsetup-pushd/copyright"
  chmod 0644 "$tree/usr/share/doc/bsetup-pushd/copyright"

  {
    echo "bsetup-pushd ($debversion) $dist; urgency=medium"
    echo
    echo "  * Поставка bsetup-pushd $version для Debian $dist."
    echo
    echo " -- $maintainer  $(LC_ALL=C date '+%a, %d %b %Y %H:%M:%S %z')"
  } | gzip -9n > "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"
  chmod 0644 "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"

  # Installed-Size считается до появления DEBIAN: служебные файлы в занятое
  # пакетом место не входят (Debian Policy §5.6.20).
  local size
  size="$(du -sk "$tree" | cut -f1)"

  mkdir -p "$tree/DEBIAN"
  chmod 0755 "$tree/DEBIAN"

  sed -e "s|@VERSION@|$debversion|" \
      -e "s|@ARCH@|$arch|" \
      -e "s|@MAINTAINER@|$maintainer|" \
      -e "s|@INSTALLED_SIZE@|$size|" \
      "$pkg/deb/control.in" > "$tree/DEBIAN/control"
  chmod 0644 "$tree/DEBIAN/control"

  cp "$pkg/deb/conffiles" "$tree/DEBIAN/conffiles"
  chmod 0644 "$tree/DEBIAN/conffiles"

  local script
  for script in postinst prerm postrm; do
    cp "$pkg/deb/$script" "$tree/DEBIAN/$script"
    chmod 0755 "$tree/DEBIAN/$script"
  done

  # md5sums нужен dpkg --verify. Conffiles в него не попадают: их правит
  # администратор, и проверка обязана молчать на изменённом конфиге.
  local rel
  ( cd "$tree"
    find . -type f ! -path './DEBIAN/*' | sed 's|^\./||' | LC_ALL=C sort | while read -r rel; do
      grep -qxF "/$rel" "$pkg/deb/conffiles" && continue
      printf '%s  %s\n' "$(md5_of "$rel")" "$rel"
    done
  ) > "$tree/DEBIAN/md5sums"
  chmod 0644 "$tree/DEBIAN/md5sums"
}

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

    # Дерево готовится рядом с выходным каталогом, а не в TMPDIR: на macOS
    # каталоги /var/folders не проброшены в виртуальную машину Docker, и
    # смонтированное оттуда дерево приезжает в контейнер пустым.
    tmp="$(mktemp -d "$out/.build.XXXXXX")"
    trap 'rm -rf "$tmp"' EXIT
    stage_tree "$tmp/tree"

    # dpkg-deb есть не на всякой машине разработчика (на macOS его нет вовсе),
    # поэтому пакет запечатывается тем же dpkg, что стоит в целевом Debian.
    if command -v dpkg-deb >/dev/null 2>&1; then
      dpkg-deb --build --root-owner-group "$tmp/tree" "$out"
    else
      command -v docker >/dev/null 2>&1 || die "нет ни dpkg-deb, ни docker — запечатать пакет нечем"
      docker run --rm -v "$tmp/tree:/tree" -v "$out:/out" "$image" \
        dpkg-deb --build --root-owner-group /tree /out
    fi
    ;;
esac

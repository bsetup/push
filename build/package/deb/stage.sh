# shellcheck shell=bash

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

  install_file() {
    local src="$1" dst="$2" mode="$3"
    mkdir -p "$(dirname "$tree$dst")"
    cp "$src" "$tree$dst"
    chmod "$mode" "$tree$dst"
  }

  install_file "$binary"                             /usr/bin/bsetup-pushd                            0755
  install_file "$pkg/systemd/bsetup-pushd.service"   /usr/lib/systemd/system/bsetup-pushd.service     0644
  install_file "$pkg/config/config.toml"             /etc/bsetup-pushd/config.toml                    0640
  install_file "$pkg/logrotate/bsetup-pushd"         /etc/logrotate.d/bsetup-pushd                    0644
  install_file "$pkg/deb/lintian-overrides"          /usr/share/lintian/overrides/bsetup-pushd        0644

  # dev.toml содержит общеизвестный ключ и pprof, поэтому не поставляется как пример.
  local preset sample dir
  for preset in "$root"/configs/*.toml; do
    [ "$(basename "$preset")" = dev.toml ] && continue
    install_file "$preset" "/usr/share/bsetup-pushd/examples/$(basename "$preset")" 0644
  done
  for dir in conf.d tenants.d; do
    for sample in "$root/configs/$dir"/*.toml; do
      [ -e "$sample" ] || die "в configs/$dir нет ни одного образца"
      install_file "$sample" "/usr/share/bsetup-pushd/examples/$dir/$(basename "$sample")" 0644
    done
  done

  local holder
  holder=$(sed -n 's/^Copyright (c) //p' "$root/LICENSE" | head -1)
  [ -n "$holder" ] || die "в LICENSE нет строки «Copyright (c) …»"
  mkdir -p "$tree/usr/share/doc/bsetup-pushd"
  {
    cat "$pkg/deb/copyright.head"
    printf '\nFiles: *\nCopyright: %s\nLicense: MIT\n\nLicense: MIT\n' "$holder"
    sed -e 's/[[:space:]]*$//' -e 's/^$/./' -e 's/^/ /' "$root/LICENSE"
  } > "$tree/usr/share/doc/bsetup-pushd/copyright"
  chmod 0644 "$tree/usr/share/doc/bsetup-pushd/copyright"

  # Уведомления не сжимаются: в образе без gzip их читают как есть.
  install_file "$root/THIRD_PARTY_LICENSES"         /usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES 0644

  {
    echo "bsetup-pushd ($debversion) $dist; urgency=medium"
    echo
    echo "  * Поставка bsetup-pushd $version для Debian $dist."
    echo
    echo " -- $maintainer  $(date_of '+%a, %d %b %Y %H:%M:%S +0000')"
  } | gzip -9n > "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"
  chmod 0644 "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"

  # du зависит от файловой системы; process substitution скрывает ошибку find
  # даже при set -euo pipefail.
  local size=0 entry bytes listing
  listing=$(mktemp)
  find "$tree" -mindepth 1 -print0 >"$listing" || { rm -f "$listing"; die "перечень дерева не прочитан — Installed-Size не посчитать"; }
  while IFS= read -r -d '' entry; do
    if [ -d "$entry" ]; then
      size=$((size + 1))
    else
      bytes=$(wc -c < "$entry")
      size=$((size + (bytes + 1023) / 1024))
    fi
  done <"$listing"
  rm -f "$listing"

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

  # Изменённые администратором conffiles не должны проваливать dpkg --verify.
  local rel
  ( cd "$tree"
    find . -type f ! -path './DEBIAN/*' | sed 's|^\./||' | LC_ALL=C sort | while read -r rel; do
      grep -qxF "/$rel" "$pkg/deb/conffiles" && continue
      printf '%s  %s\n' "$(md5_of "$rel")" "$rel"
    done
  ) > "$tree/DEBIAN/md5sums"
  chmod 0644 "$tree/DEBIAN/md5sums"

  local stamp
  stamp=$(date_of '+%Y%m%d%H%M.%S')
  find "$tree" -exec env TZ=UTC touch -h -t "$stamp" {} +
}

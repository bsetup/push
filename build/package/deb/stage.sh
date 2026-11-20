# stage.sh — раскладка дерева DEB-пакета bsetup-pushd (ADR-0030). Не
# запускается сам: его подключает build.sh, и stage_tree пользуется
# переменными, которые тот вычислил: pkg, root, binary, version, debversion,
# dist, arch, maintainer и sde (момент сборки).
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

  install_file() { # <источник> <путь в пакете> <права>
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

  # Пресеты и образцы едут все, какие есть в репозитории, а не выбранный
  # список: забытый в списке файл обнаружился бы на чужой машине, где его
  # нечем заменить. Кроме dev.toml — конфигурации make run с общеизвестным
  # ключом подписи и pprof: conffile отсылает администратора в examples/, ей
  # там не место. Образцы фрагмента conf.d и файла арендаторов tenants.d — не
  # conffile'ы: их копируют в /etc/bsetup-pushd, а не правят на месте.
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

  # copyright — DEP-5: заголовок с отсылкой к лицензиям вкомпилированных
  # модулей, абзац исходников bsetup-pushd и текст MIT из LICENSE в форме поля
  # (отступ в пробел, пустая строка — «.»). Copyright берётся из LICENSE же.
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

  # THIRD_PARTY_LICENSES — тексты лицензий всего, что вкомпилировано в
  # бинарь; его собирает make licenses. Не сжат, как и copyright: это
  # юридические уведомления, и в образе без gzip их тоже читают как есть.
  install_file "$root/THIRD_PARTY_LICENSES"         /usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES 0644

  {
    echo "bsetup-pushd ($debversion) $dist; urgency=medium"
    echo
    echo "  * Поставка bsetup-pushd $version для Debian $dist."
    echo
    echo " -- $maintainer  $(date_of '+%a, %d %b %Y %H:%M:%S +0000')"
  } | gzip -9n > "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"
  chmod 0644 "$tree/usr/share/doc/bsetup-pushd/changelog.Debian.gz"

  # Installed-Size считается до появления DEBIAN: служебные файлы в занятое
  # пакетом место не входят (Debian Policy §5.6.20). Счёт — как у
  # dpkg-gencontrol: килобайты размера файла с округлением вверх и единица на
  # каталог. `du` не годится: занятые блоки зависят от файловой системы.
  # Перечень — во временный файл, а не подстановкой процесса: её код выхода
  # bash не проверяет и под set -euo pipefail, и отказавший find дал бы
  # Installed-Size из того, что успело прочитаться.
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

  # mtime каждого файла и каталога — момент сборки, а не время раскладки:
  # иначе два запуска на одном коммите дают разные архивы.
  local stamp
  stamp=$(date_of '+%Y%m%d%H%M.%S')
  find "$tree" -exec env TZ=UTC touch -h -t "$stamp" {} +
}

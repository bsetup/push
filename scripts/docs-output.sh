#!/bin/sh
set -eu
unset CDPATH

die() {
  printf '%s\n' "$*" >&2
  exit 1
}

# Разрешаем существующую часть пути, не создавая отсутствующие каталоги.
physical_dir() (
  case "$1" in /*) ;; *) set -- "./$1" ;; esac
  suffix=
  until cd -P "$1" 2>/dev/null; do
    [ ! -e "$1" ] && [ ! -L "$1" ] || exit 1
    part=${1##*/}
    case "$part" in
      .|..) exit 1 ;;
      '') ;;
      *) suffix=/$part$suffix ;;
    esac
    parent=${1%/*}
    set -- "${parent:-/}"
  done
  resolved=${PWD%/}$suffix
  # Подстановка команды не должна отрезать значимый перевод строки.
  case "$resolved" in *'
'*) exit 1 ;; esac
  printf '%s\n' "${resolved:-/}"
)

# Сравнение по inode учитывает псевдонимы регистра на файловых системах macOS.
within() (
  while :; do
    if [ "$1" = "$2" ] || [ "$1" -ef "$2" ]; then
      return 0
    fi
    [ "$1" != / ] || return 1
    parent=${1%/*}
    set -- "${parent:-/}" "$2"
  done
)

out=$(physical_dir "$1") || die "Не удалось разрешить каталог вывода Hugo: $1"
# Docker разбирает --mount как CSV; путь не должен менять поля монтирования.
case "$out" in *','*|*'"'*|*'
'*) die "Недопустимый путь для монтирования каталога вывода Hugo: $out" ;; esac

repo=$(physical_dir .) || die "Не удалось разрешить корень репозитория"
if within "$repo" "$out"; then
  die "Каталог вывода Hugo пересекается с корнем репозитория: $out"
fi
for input in "$repo/site" "$repo/docs" "$2" "$3"; do
  protected=$(physical_dir "$input") || die "Не удалось разрешить защищённый каталог: $input"
  if within "$out" "$protected" || within "$protected" "$out"; then
    die "Каталог вывода Hugo пересекается с защищённым каталогом: $out ($protected)"
  fi
done
printf '%s\n' "$out"

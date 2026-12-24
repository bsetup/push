# Общие операции с временными ресурсами разработки. Подключение ничего не запускает.

dev_docker_name() (
  LC_ALL=C
  export LC_ALL
  case ${1-} in
    ''|[!a-z0-9]*|*[!a-z0-9_-]*)
      printf '%s\n' 'dev-docker: основа имени должна соответствовать [a-z0-9][a-z0-9_-]*' >&2
      exit 2 ;;
  esac
  dir=$(mktemp -d "${TMPDIR:-/tmp}/bspush-run.XXXXXXXXXXXX") || {
    echo 'dev-docker: не удалось создать каталог для суффикса' >&2
    exit 1
  }
  rmdir -- "$dir" || {
    echo "dev-docker: не удалось удалить каталог для суффикса: $dir" >&2
    exit 1
  }
  suffix=$(printf '%s' "${dir##*.}" | tr '[:upper:]' '[:lower:]') || exit 1
  # 43 знака + дефис + 12 знаков + «-server» укладываются в 63 знака DNS.
  printf '%.43s-%s\n' "$1" "$suffix"
)

dev_docker_trap() {
  _dev_docker_cleanup=$1
  _dev_docker_busy=0
  _dev_docker_cancel=0
  trap 'dev_docker_exit "$?"' EXIT
  trap 'dev_docker_cancel 130' INT
  trap 'dev_docker_cancel 143' TERM
}

dev_docker_cancel() {
  [ "$_dev_docker_busy" -ne 0 ] || exit "$1"
  if [ "$_dev_docker_cancel" -eq 0 ]; then
    _dev_docker_cancel=$1
  fi
}

dev_docker_defer_signals() { _dev_docker_busy=1; }

dev_docker_resume_signals() {
  _dev_docker_busy=0
  [ "$_dev_docker_cancel" -eq 0 ] || exit "$_dev_docker_cancel"
}

dev_docker_exit() {
  dev_docker_defer_signals
  trap - EXIT
  _dev_docker_cleanup_status=0
  "$_dev_docker_cleanup" || _dev_docker_cleanup_status=$?
  [ "$1" -eq 0 ] || exit "$1"
  dev_docker_resume_signals
  exit "$_dev_docker_cleanup_status"
}

# Даже при сигнале между create и записью ID уборка должна увидеть новый объект.
dev_docker_create() {
  dev_docker_defer_signals
  _dev_docker_target=$1
  shift
  _dev_docker_status=0
  _dev_docker_id=$(
    # При Ctrl+C сигнал получает вся foreground-группа. Клиенту create нужно
    # дописать ID, поэтому запускаем его отдельной фоновой группой.
    trap '' INT TERM
    set -m || exit 1
    if [ "${-#*m}" = "$-" ]; then
      echo 'dev-docker: для create недоступна отдельная группа процессов' >&2
      exit 1
    fi
    docker "$@" </dev/null &
    wait "$!"
  ) || _dev_docker_status=$?
  if [ -n "$_dev_docker_id" ]; then
    IFS= read -r "$_dev_docker_target" <<EOF
$_dev_docker_id
EOF
  fi
  dev_docker_resume_signals
  return "$_dev_docker_status"
}

dev_docker_rm() (
  status=0
  for id do
    [ -n "$id" ] || continue
    if ! docker rm -fv "$id" >/dev/null; then
      echo "dev-docker: не удалось удалить контейнер $id" >&2
      status=1
    fi
  done
  exit "$status"
)

# Досрочное удаление: снятый ID уже не должен попасть в EXIT trap.
dev_docker_remove() {
  [ -n "$2" ] || return 0
  dev_docker_defer_signals
  _dev_docker_status=0
  if dev_docker_rm "$2"; then
    IFS= read -r "$1" <<EOF

EOF
  else
    _dev_docker_status=1
  fi
  dev_docker_resume_signals
  return "$_dev_docker_status"
}

dev_docker_rm_network() {
  [ -n "$1" ] || return 0
  docker network rm "$1" >/dev/null || {
    echo "dev-docker: не удалось удалить сеть $1" >&2
    return 1
  }
}

dev_docker_down() (
  project=$1
  shift
  "$@" down -v --remove-orphans >/dev/null || {
    echo "dev-docker: не удалось снять проект Compose $project" >&2
    exit 1
  }
)

dev_docker_require_new_image() (
  ids=$(docker image ls --quiet "$1") || {
    echo "dev-docker: не удалось проверить тег $1" >&2
    exit 1
  }
  if [ -n "$ids" ]; then
    echo "dev-docker: тег уже занят: $1" >&2
    exit 1
  fi
)

dev_docker_rm_image() (
  ids=$(docker image ls --quiet "$1") || {
    echo "dev-docker: не удалось проверить тег $1 перед удалением" >&2
    exit 1
  }
  [ -n "$ids" ] || exit 0
  docker image rm --no-prune "$1" >/dev/null || {
    echo "dev-docker: не удалось удалить тег $1" >&2
    exit 1
  }
)

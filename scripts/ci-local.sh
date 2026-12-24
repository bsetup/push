#!/usr/bin/env bash
# Разбор workflow зависит от фиксированных отступов: несовпадение может
# привести к неверному разбору секций или отказу.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
prefix=${BSPUSH_CI_PREFIX:-bspush-ci}
started=()

# Образы СУБД объявляют VOLUME: без -v анонимные тома накапливаются.
cleanup() {
  for c in "${started[@]+"${started[@]}"}"; do
    docker rm -fv "$c" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

job_block() {
  awk -v job="$2" '
    $0 == "  " job ":" { inside = 1; next }
    inside && /^  [^ #]/ { exit }
    inside { print }
  ' "$1"
}

section() {
  awk -v pad="$1" -v key="$2" '
    function indent(s) { match(s, /^ */); return RLENGTH }
    $0 == pad key ":" { inside = 1; n = length(pad); next }
    inside && /[^ ]/ && $0 !~ /^ *#/ && indent($0) <= n { exit }
    inside { print }
  '
}

# Неподдерживаемые формы значения отвергаются: иначе job могла бы
# запуститься без переменной.
mapping() {
  local where=$1 line
  while IFS= read -r line; do
    [[ $line =~ ^[[:space:]]*(#|$) ]] && continue
    if [[ ! $line =~ ^\ +[A-Za-z_][A-Za-z0-9_]*:\ (.*)$ ]] || [[ ${BASH_REMATCH[1]} =~ ^[\|\>] ]]; then
      echo "ci-local: ${where}: строка «${line}» не в форме «ключ: значение» — разбирать её скрипт не умеет" >&2
      exit 2
    fi
    sed -E 's/^ +([A-Za-z_][A-Za-z0-9_]*): (.*)$/\1=\2/' <<<"$line"
  done
}

start_services() {
  local block=$1 services name svc image env_args port_args health c host_port line ports
  services=$(printf '%s\n' "$block" | section "    " services)
  [ -n "$services" ] || return 0
  for name in $(printf '%s\n' "$services" | sed -n -E 's/^      ([a-z0-9_-]+):$/\1/p'); do
    svc=$(printf '%s\n' "$services" | section "      " "$name")
    image=$(printf '%s\n' "$svc" | sed -n -E 's/^        image: (.*)$/\1/p')
    env_args=()
    # Подстановка процесса скрыла бы код выхода mapping от bash.
    local svc_env
    svc_env=$(printf '%s\n' "$svc" | section "        " env | mapping "сервис ${name}, env")
    while IFS='=' read -r k v; do
      [ -n "$k" ] && env_args+=(-e "$k=$v")
    done <<<"$svc_env"
    port_args=()
    ports=$(printf '%s\n' "$svc" | section "        " ports)
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      [[ $line =~ ^\ +-\ [0-9]+:([0-9]+)$ ]] || { echo "ci-local: сервис ${name}: порт «${line}» не в форме «- хост:контейнер»" >&2; exit 2; }
      port_args+=(-p "127.0.0.1::${BASH_REMATCH[1]}")
    done <<<"$ports"
    health=$(printf '%s\n' "$svc" | sed -n -E 's/^.*--health-cmd "([^"]*)".*$/\1/p')
    c="$prefix-$name"
    docker rm -fv "$c" >/dev/null 2>&1 || true
    echo "ci-local: сервис $name ($image) → $c"
    docker run -d --name "$c" "${env_args[@]+"${env_args[@]}"}" "${port_args[@]+"${port_args[@]}"}" "$image" >/dev/null
    started+=("$c")
    if [ -n "$health" ]; then
      for _ in $(seq 1 120); do
        docker exec "$c" sh -c "$health" >/dev/null 2>&1 && break
        sleep 1
      done
      docker exec "$c" sh -c "$health" >/dev/null 2>&1 || { echo "ci-local: $name не готов: $health" >&2; exit 1; }
    fi
    # redis и redis-lru имеют одинаковый порт контейнера; TEST_*_DSN
    # различает их по порту хоста.
    while read -r hp cp; do
      [ -n "$hp" ] || continue
      host_port=$(docker port "$c" "$cp/tcp" | head -1)
      remap+=("127.0.0.1:$hp=$host_port")
    done < <(printf '%s\n' "$svc" | sed -n -E 's/^ +- ([0-9]+):([0-9]+)$/\1 \2/p')
  done
}

run_job() {
  local file=$1 job=$2 block
  block=$(job_block "$file" "$job")
  [ -n "$block" ] || { echo "ci-local: в $file нет job'а $job" >&2; exit 2; }
  echo "ci-local: === $file / $job"

  remap=()
  start_services "$block"

  local -a envs=()
  local job_env
  job_env=$(printf '%s\n' "$block" | section "    " env | mapping "job ${job}, env")
  while IFS='=' read -r k v; do
    [ -n "$k" ] || continue
    for r in "${remap[@]+"${remap[@]}"}"; do
      v=${v//"${r%%=*}"/"${r#*=}"}
    done
    envs+=("$k=$v")
  done <<<"$job_env"

  # Неподдерживаемый формат run иначе мог бы остаться невыполненным
  # при зелёном результате job.
  local -a steps=()
  local line
  while IFS= read -r line; do
    [[ $line =~ ^\ *(-\ )?run: ]] || continue
    if [[ ! $line =~ ^\ {8}run:\ ([^\|\>].*)$ ]]; then
      echo "ci-local: ${file} / ${job}: шаг «${line}» не в форме «        run: команда» — разбирать его скрипт не умеет" >&2
      exit 2
    fi
    steps+=("${BASH_REMATCH[1]}")
  done <<<"$block"
  [ ${#steps[@]} -gt 0 ] || { echo "ci-local: $file / $job: ни одного шага run: — нечего исполнять" >&2; exit 2; }

  local step
  for step in "${steps[@]}"; do
    echo "ci-local: \$ $step"
    env "${envs[@]+"${envs[@]}"}" bash -c "$step"
  done

  cleanup
  started=()
}

jobs=("$@")
[ ${#jobs[@]} -gt 0 ] || jobs=(audit nginx compose redis-ha sql-ha backends deb image acceptance)
for j in "${jobs[@]}"; do
  case "$j" in
    nightly:*) run_job .github/workflows/nightly.yml "${j#nightly:}" ;;
    *) run_job .github/workflows/ci.yml "$j" ;;
  esac
done
echo "ci-local: все job'ы зелёные: ${jobs[*]}"

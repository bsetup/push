#!/usr/bin/env bash
# ci-local.sh — повтор job'ов GitHub Actions на этой машине: CI ничего не
# пушит и не запускает сам (план 1.0.0 исполняется локально), поэтому
# workflow-файлы проверяются здесь тем же набором шагов.
#
#   scripts/ci-local.sh                  # все job'ы ci.yml
#   scripts/ci-local.sh backends         # одна job из ci.yml
#   scripts/ci-local.sh nightly:vuln     # job из nightly.yml
#
# Шаги (run:), образы сервисов, их окружение, порты, проверки готовности
# (--health-cmd) и адреса TEST_*_DSN читаются из самого workflow-файла, а не
# выписаны здесь второй раз: расходиться копии негде. Сервисы поднимаются
# временными контейнерами ${BSPUSH_CI_PREFIX:-bspush-ci}-<сервис> на
# 127.0.0.1 со случайным портом и удаляются при любом исходе; job nginx
# поднимает свой контейнер сама (test/nginx/run.sh, имя — по
# BSPUSH_NGINX_PREFIX, сеть отключена) и так же убирает его. Тулчейн Go —
# тот же go1.26.10: его закрепляет Makefile (GOTOOLCHAIN), а в CI — setup-go.
#
# Разбор YAML здесь ровно настолько общий, насколько общ формат наших
# workflow-файлов: ключ job'а с отступом 2, services/env/steps — 4, сервисы —
# 6, их поля — 8. Отступ иной — job не найдётся, и скрипт откажет явно.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
prefix=${BSPUSH_CI_PREFIX:-bspush-ci}
started=()

# Контейнер удаляется вместе со своими анонимными томами (-v): образы redis,
# mysql и postgres объявляют VOLUME под данные, и без -v каждый прогон
# оставлял в Docker четыре тома по сотне мегабайт — гигабайту; диск виртуальной
# машины Docker в конце концов заполнялся, и СУБД падали посреди прогона.
cleanup() {
  for c in "${started[@]+"${started[@]}"}"; do
    docker rm -fv "$c" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

# job_block <файл> <job> — строки job'а: от «  job:» до следующего ключа
# того же уровня.
job_block() {
  awk -v job="$2" '
    $0 == "  " job ":" { inside = 1; next }
    inside && /^  [^ #]/ { exit }
    inside { print }
  ' "$1"
}

# section <отступ> <ключ> — подблок «<отступ>ключ:» до следующего ключа того же
# или меньшего отступа; читает stdin.
section() {
  awk -v pad="$1" -v key="$2" '
    function indent(s) { match(s, /^ */); return RLENGTH }
    $0 == pad key ":" { inside = 1; n = length(pad); next }
    inside && /[^ ]/ && $0 !~ /^ *#/ && indent($0) <= n { exit }
    inside { print }
  '
}

# mapping — строки «ключ: значение» одного уровня, без комментариев. Строка
# иной формы — многострочное значение (| или >), ключ в кавычках, пустое
# значение — отказ, а не молча пропущенная переменная: job ушёл бы без неё.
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
    # Разбор — присваиванием, а не подстановкой процесса: её код выхода bash не
    # проверяет, и отказ mapping потерялся бы вместе с переменной.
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
    # Ключ подмены — порт хоста из workflow, а не порт контейнера: два
    # сервиса одного образа (redis и redis-lru) слушают внутри один и тот же
    # порт, а в TEST_*_DSN различаются портом хоста.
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

  # Шаги — однострочные run: с отступом 8. Иная форма (многострочный «run: |»,
  # «- run:» без name) разбором ниже не нашлась бы, и job прошёл бы зелёным,
  # не исполнив её; поэтому каждая строка с run: обязана быть в нашей форме, а
  # job без единого шага — отказ (отложенное шага 25).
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
[ ${#jobs[@]} -gt 0 ] || jobs=(audit nginx compose backends deb image acceptance)
for j in "${jobs[@]}"; do
  case "$j" in
    nightly:*) run_job .github/workflows/nightly.yml "${j#nightly:}" ;;
    *) run_job .github/workflows/ci.yml "$j" ;;
  esac
done
echo "ci-local: все job'ы зелёные: ${jobs[*]}"

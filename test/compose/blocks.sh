#!/usr/bin/env bash
doc_block() {
  DOC_BLOCK_LANGUAGE="$2" DOC_BLOCK_MARKER="$3" awk '
    {
      # Ограждения других языков тоже учитываются: внутри них могут быть примеры Markdown.
      match($0, /^ */)
      line = (RLENGTH <= 3 ? substr($0, RLENGTH + 1) : "")
      n = (match(line, /^(```+|~~~+)/) ? RLENGTH : 0)
      tail = substr(line, n + 1)
      if (width) {
        if (n >= width && substr(line, 1, 1) == fence && tail ~ /^[ \t]*$/) {
          if (hit && ++found == 1) body = buf
          width = hit = 0
        } else {
          if (NR == start + 1) hit = target && $0 == ENVIRON["DOC_BLOCK_MARKER"]
          if (hit) buf = buf $0 "\n"
        }
      } else if (n && (substr(line, 1, 1) == "~" || tail !~ /`/)) {
        fence = substr(line, 1, 1)
        width = n
        start = NR
        sub(/^[ \t]+/, "", tail)
        sub(/[ \t].*$/, "", tail)
        target = (tail == ENVIRON["DOC_BLOCK_LANGUAGE"])
        buf = ""
      }
    }
    END {
      if (hit) reason = "незакрытый блок"
      else if (found > 1) reason = "повтор блока"
      else if (found == 0) reason = "нет блока"
      else { printf "%s", body; exit }
      printf "%s: %s «%s»\n", FILENAME, reason, ENVIRON["DOC_BLOCK_MARKER"] > "/dev/stderr"
      exit 1
    }
  ' "$1"
}

compose_loopback_port() {
  local service=$1 target=$2 port
  shift 2
  if port=$(
    set -o pipefail
    "$@" port "$service" "$target" | LC_ALL=C awk '
      NR == 1 && /^127[.]0[.]0[.]1:[1-9][0-9]*$/ { port = substr($0, 11) }
      END {
        if (NR != 1 || port == "" || length(port) > 5 || port + 0 > 65535) exit 1
        print port
      }'
  ); then
    printf '%s\n' "$port"
  else
    printf 'compose: не удалось определить loopback-порт %s:%s\n' "$service" "$target" >&2
    return 1
  fi
}

compose_require_project() {
  local name=$1 ids filter="label=com.docker.compose.project=$1"
  local kind
  for kind in containers networks volumes; do
    case $kind in
      containers) ids=$(docker ps -aq --filter "$filter") || return ;;
      networks) ids=$(docker network ls -q --filter "$filter") || return ;;
      volumes) ids=$(docker volume ls -q --filter "$filter") || return ;;
    esac
    if [[ -n $ids ]]; then
      printf 'compose: проект %s уже содержит %s\n' "$name" "$kind" >&2
      return 1
    fi
  done
}

compose_check_original() {
  local kind=$1 var error status
  shift
  compose_command 10 config --format json |
    python3 -I "$root/test/compose/ports.py" check "$kind" original || return
  for var do
    status=0
    error=$(export "$var="; compose_command 10 config --quiet 2>&1 >/dev/null) || status=$?
    if [[ $status == 0 || $status == 124 || $status == 137 ||
          $error != *"required variable $var "* ]]; then
      printf 'compose: config не подтвердил отказ при пустой переменной %s\n' "$var" >&2
      return 1
    fi
  done
}

compose_use_loopback() {
  local kind=$1 reset="$work/ports-reset.yaml" loopback="$work/ports-loopback.yaml"
  python3 -I "$root/test/compose/ports.py" write "$kind" "$reset" "$loopback" || return
  # Compose 2.23.1 применяет !reset после каждого файла, а не до слияния с ним.
  compose+=(-f "$reset" -f "$loopback")
  compose_command 10 config --format json |
    python3 -I "$root/test/compose/ports.py" check "$kind" loopback
}

compose_stop_waiter() {
  [[ -n $waiter ]] || return 0
  kill "$waiter" 2>/dev/null || true
  wait "$waiter" 2>/dev/null || true
  waiter=''
}

http_is() {
  local expected=$1 status
  shift
  status=$(http -w '%{http_code}' "$@") && [[ $status == "$expected" ]]
}

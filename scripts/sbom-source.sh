#!/usr/bin/env bash
set -euo pipefail

cwd=$(pwd -P)
git_dir=$(git rev-parse --absolute-git-dir)
common_dir=$(git rev-parse --path-format=absolute --git-common-dir)
git_dir=$(cd "$git_dir" && pwd -P)
common_dir=$(cd "$common_dir" && pwd -P)

make_scratch() {
  local physical_work
  work=$(mktemp -d)
  case "$work" in /*) ;; *) work="$cwd/$work" ;; esac
  trap 'rm -rf -- "$work"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  physical_work=$(cd "$work" && pwd -P)
  work=$physical_work
}

describe_version() {
  local described
  if described=$(git "$@" describe --tags --always --dirty --match 'v[0-9]*' 2>/dev/null) &&
    [[ -n "${described#v}" ]]; then
    printf '%s\n' "${described#v}"
  else
    printf '%s\n' dev
  fi
}

if [[ "$1" == --describe ]]; then
  if [[ "$git_dir" == "$common_dir" ]]; then
    describe_version
  else
    # git describe --dirty обновляет индекс даже при GIT_OPTIONAL_LOCKS=0.
    index=$(git rev-parse --path-format=absolute --git-path index)
    make_scratch
    if [[ -e "$index" ]]; then
      cp -p -- "$index" "$work/index"
    fi
    GIT_INDEX_FILE="$work/index" describe_version -c core.splitIndex=false -c core.hooksPath=/dev/null
  fi
  exit 0
fi

dist=$1
tool=$2
version=$3
shift 3
case "$dist" in /*) ;; *) dist="$cwd/$dist" ;; esac
case "$tool" in /*) ;; *) tool="$cwd/$tool" ;; esac
mkdir -p -- "$dist"
dist=$(cd "$dist" && pwd -P)
tool_dir=$(cd "${tool%/*}/" && pwd -P)
tool="${tool_dir%/}/${tool##*/}"

generate() {
  GOOS=linux GOARCH="$1" CGO_ENABLED=0 "$tool" app -json -std -noserial -notimestamp \
    -main cmd/bsetup-pushd -output "$2"
}

if [[ "$git_dir" == "$common_dir" ]]; then
  for arch; do
    out="$dist/bsetup-pushd-$version-linux-$arch.cdx.json"
    generate "$arch" "$out"
    go run ./scripts/sbom normalize "$out"
  done
  exit 0
fi

root=$(git rev-parse --show-toplevel)
root=$(cd "$root" && pwd -P)
head=$(git rev-parse HEAD)
make_scratch
source="$work/source"
git rev-parse --local-env-vars > "$work/git-env"
git -C "$root" ls-files -z --cached --others --exclude-standard > "$work/files"
git for-each-ref --format='%(objectname) %(refname)' refs/tags |
  while IFS=' ' read -r oid ref; do
    [[ -f "$common_dir/$ref" ]] || continue
    printf '%s %s\n' "$oid" "$ref"
  done > "$work/loose-tags"

unset_git_context() {
  local name
  while IFS= read -r name; do
    unset "$name"
  done < "$work/git-env"
}

source_paths() {
  local path abs parent arch
  while IFS= read -r -d '' path; do
    abs="$root/$path"
    case "$abs" in "$root/.git"|"$root/.git/"*|"$tool"|"$work"|"$work/"*) continue ;; esac
    for arch; do
      [[ "$abs" != "$dist/bsetup-pushd-$version-linux-$arch.cdx.json" ]] || continue 2
    done
    # Ссылку переносим, но её потомки из индекса уже не в дереве.
    parent=$path
    while [[ "$parent" == */* ]]; do
      parent=${parent%/*}
      [[ ! -L "$parent" ]] || continue 2
    done
    [[ -f "$path" || -L "$path" ]] || continue
    printf './%s\0' "$path"
  done < "$work/files"
}

(
  unset_git_context
  git -c core.hooksPath=/dev/null clone --no-checkout -- "$common_dir" "$source"
  snapshot_git() { git -C "$source" -c core.hooksPath=/dev/null "$@"; }
  # Git клонирует shallow-репозиторий по протоколу, не копируя недостижимый HEAD.
  if ! snapshot_git cat-file -e "$head^{commit}" 2>/dev/null; then
    snapshot_git -c protocol.version=2 fetch --no-tags --no-write-fetch-head \
      --no-auto-maintenance --update-shallow -- "$common_dir" "$head"
  fi
  snapshot_git update-ref --no-deref HEAD "$head"
  snapshot_git read-tree "$head"
  # Сначала закрепляем HEAD: его объекты могут быть только в alternates.
  if [[ -f "$source/.git/objects/info/alternates" ]]; then
    snapshot_git repack -a -d
    rm -- "$source/.git/objects/info/alternates"
  fi
  # При равных датах go-git отдаёт loose-теги раньше packed.
  while IFS=' ' read -r oid ref; do
    snapshot_git update-ref --no-deref -d "$ref"
    snapshot_git update-ref --no-deref "$ref" "$oid"
  done < "$work/loose-tags"
  unset TAR_OPTIONS
  source_paths "$@" | tar -cf - --no-recursion --null -T - | tar -xf - -C "$source"
)

for arch; do
  out="$dist/bsetup-pushd-$version-linux-$arch.cdx.json"
  (
    unset_git_context
    cd "$source"
    generate "$arch" "$out"
  )
  # Go вызывает git status при сборке нормализатора; индекс должен остаться нетронут.
  (cd "$root" && GIT_OPTIONAL_LOCKS=0 go run ./scripts/sbom normalize "$out")
done

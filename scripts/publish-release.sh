#!/usr/bin/env bash
set -euo pipefail

die() { printf 'publish-release: %s\n' "$*" >&2; exit 1; }

case "${1:-}" in
  state|publish) ;;
  *) die 'укажите подкоманду: state | publish' ;;
esac

version=${RELEASE_TAG#v}
image="ghcr.io/$(printf '%s' "$GH_REPO" | LC_ALL=C tr '[:upper:]' '[:lower:]')"
remote="docker://$image"
out="dist/release/$version"
archive=bsetup-pushd-oci.tar

# Токен нужен gh, а в Skopeo передаётся только на stdin при входе.
export -n GH_TOKEN
gh() { GH_TOKEN="$GH_TOKEN" command gh "$@"; }

classify() {
  local releases tag draft pre greatest
  local stable='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
  local versions=("$version")
  releases=$(gh api --paginate "repos/$GH_REPO/releases?per_page=100" \
    --jq '.[] | [.tag_name, (.draft|tostring), (.prerelease|tostring)] | @tsv') ||
    die "не удалось получить список выпусков для $RELEASE_TAG"

  prerelease=false
  [[ $version != *-* ]] || prerelease=true
  release_state=new
  while IFS=$'\t' read -r tag draft pre; do
    if [[ $tag == "$RELEASE_TAG" ]]; then
      if [[ $draft == true ]]; then
        release_state=draft
      else
        [[ $pre == "$prerelease" ]] || die "$RELEASE_TAG: опубликованный флаг prerelease не соответствует тегу"
        release_state=published
      fi
    fi
    if [[ $draft == false && $pre == false && $tag =~ $stable ]]; then
      versions+=("${tag#v}")
    fi
  done <<< "$releases"

  promote=false
  if [[ $RELEASE_TAG =~ $stable ]]; then
    greatest=$(printf '%s\n' "${versions[@]}" | LC_ALL=C sort -t '.' -k1,1n -k2,2n -k3,3n | tail -n 1)
    [[ $version != "$greatest" ]] || promote=true
  fi
  mode=build
  if [[ $release_state == published ]]; then
    if [[ $promote == true ]]; then mode=repair; else mode=skip; fi
  fi
}

sha256() {
  local sum
  if command -v sha256sum >/dev/null; then
    sum=$(sha256sum < "$1") || return
  else
    sum=$(shasum -a 256 < "$1") || return
  fi
  printf '%s\n' "${sum%% *}"
}

verify_assets() {
  local id file digest
  id=$(gh release view "$RELEASE_TAG" --json databaseId --jq '.databaseId') ||
    die "$RELEASE_TAG: не удалось получить id черновика"
  [[ $id =~ ^[0-9]+$ ]] || die "$RELEASE_TAG: нет id черновика"
  gh api --paginate "repos/$GH_REPO/releases/$id/assets?per_page=100" \
    --jq '.[] | [.name, .state, .digest] | @tsv' > "$tmp/assets" ||
    die "$RELEASE_TAG: не удалось получить список вложений черновика"
  for file in "$out"/*; do
    digest=$(sha256 "$file") || die "$file: не удалось вычислить SHA-256"
    printf '%s\tuploaded\tsha256:%s\n' "${file##*/}" "$digest"
  done > "$tmp/expected-assets"
  LC_ALL=C sort -o "$tmp/assets" "$tmp/assets"
  LC_ALL=C sort -o "$tmp/expected-assets" "$tmp/expected-assets"
  diff -u "$tmp/expected-assets" "$tmp/assets" >&2 ||
    die "$RELEASE_TAG: имена, состояния или SHA-256 вложений черновика не совпадают с набором"
}

read_archive() {
  skopeo inspect --raw "$1" > "$tmp/verified-index" || die "$RELEASE_TAG: не удалось прочитать индекс $1"
  [[ -s $tmp/verified-index ]] || die "$RELEASE_TAG: пустой индекс $1"
}

login() {
  [[ ! -f $authfile ]] || return 0
  printf '%s' "$GH_TOKEN" | skopeo login --authfile "$authfile" --username "$GITHUB_ACTOR" --password-stdin ghcr.io
}

registry_missing() {
  local tag=$1 diagnostic prefix
  local fatal='^time="[^"]+" level=fatal msg="(.*)"$'
  diagnostic=$(< "$tmp/inspect-error") || return 1
  [[ $diagnostic != *$'\n'* ]] || return 1
  if [[ $diagnostic =~ $fatal ]]; then
    diagnostic=${BASH_REMATCH[1]}
  fi
  prefix="Error parsing image name \\\"$remote:$tag\\\": "
  diagnostic=${diagnostic#"$prefix"}
  prefix="reading manifest $tag in $image: "
  case "${diagnostic#"$prefix"}" in
    'manifest unknown'|'manifest unknown: manifest unknown'|'name unknown'|\
    'name unknown: repository name not known to registry') return 0 ;;
    *) return 1 ;;
  esac
}

# 1 означает только подтверждённое отсутствие; любой другой отказ
# останавливает выкладку, а не разрешает запись тега.
inspect_tag() {
  local tag=$1
  shift
  if LC_ALL=C skopeo inspect --raw "$@" "$remote:$tag" > "$tmp/remote-index" 2> "$tmp/inspect-error"; then
    [[ -s $tmp/remote-index ]] || die "$image:$tag: пустой индекс"
    return 0
  fi
  if registry_missing "$tag"; then return 1; fi
  cat "$tmp/inspect-error" >&2
  die "$image:$tag: не удалось прочитать индекс"
}

publish_draft() {
  local source="oci-archive:$out/$archive:$version" notes=".github/release-notes/$RELEASE_TAG.md"
  local flags=(--draft --verify-tag --title "bsetup-pushd $version" --generate-notes)
  local file
  for file in SHA256SUMS "$archive"; do
    [[ -f $out/$file ]] || die "$RELEASE_TAG: отсутствует $out/$file"
  done
  if [[ $release_state == draft ]]; then
    gh release upload "$RELEASE_TAG" "$out"/* --clobber
  else
    [[ $prerelease != true ]] || flags+=(--prerelease)
    [[ ! -f $notes ]] || flags+=(--notes-file "$notes")
    gh release create "$RELEASE_TAG" "$out"/* "${flags[@]}"
  fi
  verify_assets

  read_archive "$source"
  login
  if inspect_tag "$version" --authfile "$authfile"; then
    cmp -s "$tmp/verified-index" "$tmp/remote-index" || die "$RELEASE_TAG: тег $image:$version занят другим индексом"
  else
    skopeo copy --all --preserve-digests --authfile "$authfile" "$source" "$remote:$version"
  fi

  local pull="oci:$tmp/pull:$version"
  skopeo copy --all --preserve-digests --src-no-creds "$remote:$version" "$pull" ||
    die "$RELEASE_TAG: анонимная загрузка образа не удалась; при отказе доступа выберите Package settings → Public и повторите job"
  skopeo inspect --raw "$pull" > "$tmp/pulled-index" || die "$RELEASE_TAG: не удалось прочитать скачанный индекс"
  cmp -s "$tmp/verified-index" "$tmp/pulled-index" || die "$RELEASE_TAG: скачанный индекс не совпадает с архивом"
  gh release edit "$RELEASE_TAG" --draft=false --prerelease="$prerelease" --latest="$promote"
}

verify_published() {
  local expected actual
  gh release view "$RELEASE_TAG" --json assets \
    --jq '.assets[] | select(.name=="bsetup-pushd-oci.tar" and .state=="uploaded") | .digest' > "$tmp/archive-digest" ||
    die "$RELEASE_TAG: не удалось получить digest опубликованного OCI-архива"
  expected=$(LC_ALL=C awk '
    NR == 1 { digest = $0 }
    END {
      if (NR != 1 || length(digest) != 71 || digest !~ /^sha256:[0-9a-fA-F]+$/) exit 1
      print tolower(digest)
    }
  ' "$tmp/archive-digest") || die "$RELEASE_TAG: нужен один digest sha256 опубликованного OCI-архива"
  gh release download "$RELEASE_TAG" --pattern "$archive" --dir "$tmp"
  actual=$(sha256 "$tmp/$archive") || die "$RELEASE_TAG: не удалось вычислить SHA-256 опубликованного OCI-архива"
  [[ sha256:$actual == "$expected" ]] ||
    die "$RELEASE_TAG: SHA-256 опубликованного OCI-архива не совпадает: sha256:$actual вместо $expected"
  read_archive "oci-archive:$tmp/$archive:$version"
  skopeo inspect --raw --no-creds "$remote:$version" > "$tmp/remote-index" ||
    die "$RELEASE_TAG: не удалось анонимно прочитать индекс $image:$version"
  cmp -s "$tmp/verified-index" "$tmp/remote-index" || die "$RELEASE_TAG: индекс $image:$version не совпадает с архивом"
}

promote_latest() {
  local latest digest status
  latest=$(gh api "repos/$GH_REPO/releases/latest" --jq '.tag_name') ||
    die "$RELEASE_TAG: не удалось проверить GitHub latest"
  [[ $latest == "$RELEASE_TAG" ]] || die "GitHub latest — $latest, текущий тег — $RELEASE_TAG; GHCR latest не изменён"
  if inspect_tag latest --no-creds; then
    if cmp -s "$tmp/verified-index" "$tmp/remote-index"; then
      printf 'publish-release: %s: %s:latest уже указывает на проверенный индекс\n' "$RELEASE_TAG" "$image"
      return
    else
      status=$?
      [[ $status == 1 ]] || die "$image:latest: не удалось сравнить индекс"
    fi
  fi

  digest=$(sha256 "$tmp/verified-index") || die "$RELEASE_TAG: не удалось вычислить digest проверенного индекса"
  login
  skopeo copy --all --preserve-digests --authfile "$authfile" "$remote@sha256:$digest" "$remote:latest"
  skopeo inspect --raw --no-creds "$remote:latest" > "$tmp/remote-index" ||
    die "$RELEASE_TAG: не удалось анонимно прочитать $image:latest после записи"
  cmp -s "$tmp/verified-index" "$tmp/remote-index" || die "$RELEASE_TAG: $image:latest не совпадает с проверенным индексом"
}

classify
if [[ $1 == state ]]; then
  if [[ $mode == skip ]]; then
    printf 'publish-release: %s уже опубликован; изменений нет\n' "$RELEASE_TAG" >&2
  fi
  printf 'mode=%s\n' "$mode"
  exit 0
fi
if [[ $mode == skip ]]; then
  printf 'publish-release: %s уже опубликован; изменений нет\n' "$RELEASE_TAG"
  exit 0
fi

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
authfile="$tmp/auth.json"
if [[ $mode == build ]]; then
  publish_draft
else
  verify_published
fi
if [[ $promote == true ]]; then promote_latest; fi

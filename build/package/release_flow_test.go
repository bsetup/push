package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Подменные инструменты выпуска: make раскладывает в dist/ поддельный набор
// (бинари, пакеты с настоящими control и data, SBOM, архив), go отвечает
// GOARCH и отчётами scripts/oci и scripts/sbom по сценариям FAKE_OCI и
// FAKE_SBOM, docker печатает версию из присланного бинаря. Настоящие git, ar,
// tar и sha256: самопроверка выпуска читает пакеты так же, как на настоящем
// наборе.
const fakeMake = `#!/usr/bin/env bash
set -euo pipefail
for a in "$@"; do case "$a" in VERSION=*) V=${a#VERSION=} ;; esac; done
mkdir -p dist
for arch in amd64 arm64; do
  printf 'бинарь %s %s\n' "$V" "$arch" > "dist/bsetup-pushd-linux-$arch"
  printf '{"arch":"%s"}\n' "$arch" > "dist/bsetup-pushd-$V-linux-$arch.cdx.json"
done
printf 'архив\n' > "dist/bsetup-pushd-$V-oci.tar"
for dist in bookworm trixie; do
  dv=$(bash build/package/deb/build.sh debversion --version "$V" --dist "$dist")
  for arch in amd64 arm64; do
    w=$(mktemp -d)
    mkdir -p "$w/c" "$w/d/usr/bin"
    printf 'Package: bsetup-pushd\nVersion: %s\n' "$dv" > "$w/c/control"
    cp "dist/bsetup-pushd-linux-$arch" "$w/d/usr/bin/bsetup-pushd"
    (cd "$w/c" && COPYFILE_DISABLE=1 tar -cJf ../control.tar.xz ./control)
    (cd "$w/d" && COPYFILE_DISABLE=1 tar -cJf ../data.tar.xz ./usr/bin/bsetup-pushd)
    printf '2.0\n' > "$w/debian-binary"
    (cd "$w" && ar rcS pkg.deb debian-binary control.tar.xz data.tar.xz)
    mv "$w/pkg.deb" "dist/bsetup-pushd_${dv}_${arch}.deb"
    rm -rf "$w"
  done
done
`

const fakeGo = `#!/usr/bin/env bash
set -euo pipefail
sum() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1; }
case "$1 $2" in
  "env GOARCH") echo arm64 ;;
  "run ./scripts/oci")
    archive=$4
    V=$(basename "$archive"); V=${V#bsetup-pushd-}; V=${V%-oci.tar}
    rev=$(git rev-parse HEAD)
    case "${FAKE_OCI:-ok}" in
      fail) echo "oci: архив не читается" >&2; exit 1 ;;
      foreign) rev=0123456789abcdef0123456789abcdef01234567 ;;
      label) V=0.0.0-чужая ;;
    esac
    for arch in amd64 arm64; do
      [ "${FAKE_OCI:-ok}" = one ] && [ "$arch" = arm64 ] && continue
      bin="dist/bsetup-pushd-linux-$arch"
      [ "${FAKE_OCI:-ok}" = binary ] && [ "$arch" = amd64 ] && bin="dist/bsetup-pushd-linux-arm64"
      echo "linux/$arch version=$V revision=$rev binary=$(sum "$bin")"
    done ;;
  "run ./scripts/sbom")
    file=$(basename "$4"); arch=${file##*-linux-}; arch=${arch%.cdx.json}
    V=${file#bsetup-pushd-}; V=${V%-linux-*}
    case "${FAKE_SBOM:-ok}" in
      fail) echo "sbom: не SBOM CycloneDX" >&2; exit 1 ;;
      version) V=0.0.0-чужая ;;
      platform) arch=s390x ;;
    esac
    echo "v$V linux/$arch" ;;
  *) echo "подменный go: $*" >&2; exit 2 ;;
esac
`

const fakeDocker = `#!/usr/bin/env bash
read -r _ version _
echo "$version"
`

// runRelease — make release в репозитории dir настоящим make, а внутренние
// make, go и docker — подменные.
func runRelease(t *testing.T, dir string, env ...string) (string, error) {
	t.Helper()

	realMake, err := exec.LookPath("make")
	require.NoErrorf(t, err, "make обязан быть в системе")

	realGit, err := exec.LookPath("git")
	require.NoErrorf(t, err, "git обязан быть в системе")
	// git — настоящий, кроме подкоманды FAKE_GIT_FAIL: она отказывает.
	fakeGit := "#!/usr/bin/env bash\n[ \"${FAKE_GIT_FAIL:-}\" = \"$1\" ] && { echo \"fatal: подменный сбой git $1\" >&2; exit 128; }\nexec " +
		realGit + " \"$@\"\n"

	bin := t.TempDir()
	for name, body := range map[string]string{"make": fakeMake, "go": fakeGo, "docker": fakeDocker, "git": fakeGit} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
	}

	cmd := exec.Command(realMake, "--no-print-directory", "release")
	cmd.Dir = dir
	cmd.Env = append(
		gitEnv(t),
		append([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Набор выпуска ложится в dist/release/<версия>/: выпуск и его кандидат одного
// коммита лежат рядом — dist/release/1.0.0/ и dist/release/1.0.0-rc.1/.
func TestReleaseLaysOutTheSetUnderItsVersion(t *testing.T) {
	dir := releaseRepo(t)
	git(t, dir, "tag", "v1.0.0-rc.1")

	out, err := runRelease(t, dir)
	require.NoErrorf(t, err, "make release на подменных инструментах:\n%s", out)

	entries, err := os.ReadDir(filepath.Join(dir, "dist", "release", "1.0.0-rc.1"))
	require.NoErrorf(t, err, "набор выпуска обязан лежать в dist/release/1.0.0-rc.1:\n%s", out)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	want := []string{
		"SHA256SUMS", "THIRD_PARTY_LICENSES",
		"bsetup-pushd-1.0.0-rc.1-linux-amd64", "bsetup-pushd-1.0.0-rc.1-linux-amd64.cdx.json",
		"bsetup-pushd-1.0.0-rc.1-linux-arm64", "bsetup-pushd-1.0.0-rc.1-linux-arm64.cdx.json",
		"bsetup-pushd-1.0.0-rc.1-oci.tar",
		"bsetup-pushd_1.0.0-rc.1_bookworm_amd64.deb", "bsetup-pushd_1.0.0-rc.1_bookworm_arm64.deb",
		"bsetup-pushd_1.0.0-rc.1_trixie_amd64.deb", "bsetup-pushd_1.0.0-rc.1_trixie_arm64.deb",
	}
	sort.Strings(names)
	assert.Equalf(t, want, names, "состав набора выпуска")

	sums, err := os.ReadFile(filepath.Join(dir, "dist", "release", "1.0.0-rc.1", "SHA256SUMS"))
	require.NoError(t, err)
	assert.Equalf(
		t,
		len(want)-1,
		strings.Count(string(sums), "\n"),
		"SHA256SUMS перечисляет каждый файл набора, кроме себя:\n%s",
		sums,
	)
	assert.Containsf(t, out, "release: OK   образ linux/arm64: ревизия", "самопроверка образа обязана пройти:\n%s", out)
	assert.Containsf(t, out, "release: OK   SBOM linux/amd64: платформа", "самопроверка SBOM обязана пройти:\n%s", out)
}

// Самопроверка SBOM: генератор берёт версию из git сам, и SBOM с чужой
// версией или платформой иначе ушёл бы в выпуск. Непрочитанный SBOM тоже даёт
// отказ.
func TestReleaseRefusesWhenTheSBOMSelfCheckFails(t *testing.T) {
	for _, tc := range []struct{ scenario, says string }{
		{"fail", "scripts/sbom"},
		{"version", "SBOM linux/amd64: версия"},
		{"platform", "SBOM linux/arm64: платформа"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", "v1.0.0-rc.1")

			out, err := runRelease(t, dir, "FAKE_SBOM="+tc.scenario)

			require.Errorf(t, err, "make release обязан отказать при FAKE_SBOM=%s:\n%s", tc.scenario, out)
			assert.Containsf(t, out, tc.says, "отказ обязан назвать причину %q:\n%s", tc.says, out)
			assert.NoFileExistsf(t, filepath.Join(dir, "dist", "release", "1.0.0-rc.1", "SHA256SUMS"),
				"у непроверенного набора нет SHA256SUMS")
		})
	}
}

// Самопроверка образа останавливает выпуск. Отчёт scripts/oci читается
// подстановкой команды с `|| die`: код выхода подстановки процесса bash не
// проверяет даже под set -euo pipefail, и упавший inspect дал бы «готово» без
// единой проверки образа. Сценарии: fail (inspect не прочитал архив), one (в
// отчёте одна платформа), foreign (ревизия чужого коммита), label (метка
// версии не тега), binary (бинарь образа не бинарь выпуска). Каждый называет
// причину, «release: готово» не печатается, SHA256SUMS не пишется.
func TestReleaseRefusesWhenTheImageSelfCheckFails(t *testing.T) {
	for _, tc := range []struct{ scenario, says string }{
		{"fail", "scripts/oci"},
		{"one", "платформы образа"},
		{"foreign", "ревизия"},
		{"label", "метка версии"},
		{"binary", "бинарь образа"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", "v1.0.0-rc.1")

			out, err := runRelease(t, dir, "FAKE_OCI="+tc.scenario)

			require.Errorf(t, err, "make release обязан отказать при FAKE_OCI=%s:\n%s", tc.scenario, out)
			assert.Containsf(t, out, tc.says, "отказ обязан назвать причину %q:\n%s", tc.says, out)
			assert.NotContainsf(t, out, "release: готово", "отказавший выпуск не объявляется готовым:\n%s", out)
			assert.NoFileExistsf(t, filepath.Join(dir, "dist", "release", "1.0.0-rc.1", "SHA256SUMS"),
				"у непроверенного набора нет SHA256SUMS — его нечем выложить")
		})
	}
}

// Версия выпуска считается в подстановке команды, а там set -e в bash не
// действует (ни в 3.2, ни в 5.x без inherit_errexit): отказавший git status дал
// бы пустой список изменений, и выпуск собрался бы будто с чистого дерева.
// Поэтому каждая команда функции версии отказывает явно.
func TestReleaseRefusesWhenGitFailsWhileComputingTheVersion(t *testing.T) {
	for _, sub := range []string{"status", "tag"} {
		t.Run(sub, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", "v1.0.0-rc.1")

			out, err := runRelease(t, dir, "FAKE_GIT_FAIL="+sub)

			require.Errorf(t, err, "make release обязан отказать, когда git %s не выполнился:\n%s", sub, out)
			assert.Containsf(t, out, "release: git "+sub+" не выполнился", "отказ обязан назвать команду git:\n%s", out)
			assert.NotContainsf(t, out, "release: выпуск ", "сборка не начинается без версии:\n%s", out)
			assert.NoDirExistsf(t, filepath.Join(dir, "dist"), "до версии выпуска dist/ не появляется")
		})
	}
}

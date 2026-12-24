package packaging

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Git и архиваторы настоящие: самопроверка читает полученные пакеты.
const fakeMake = `#!/usr/bin/env bash
set -euo pipefail
for a in "$@"; do case "$a" in VERSION=*) V=${a#VERSION=} ;; esac; done
mkdir -p dist
for arch in amd64 arm64; do
  printf 'бинарь %s %s\n' "$V" "$arch" > "dist/bsetup-pushd-linux-$arch"
  printf '%s %s\n' "$V" "$arch" > "dist/bsetup-pushd-$V-linux-$arch.cdx.json"
done
printf '%s\n' "$V" > "dist/bsetup-pushd-$V-oci.tar"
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
    V=$(cat "$archive")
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
    read -r V arch < "$4"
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

func runRelease(t *testing.T, dir string, env ...string) (string, error) {
	t.Helper()

	realMake, err := exec.LookPath("make")
	require.NoErrorf(t, err, "make обязан быть в системе")

	realGit, err := exec.LookPath("git")
	require.NoErrorf(t, err, "git обязан быть в системе")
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

func TestReleaseLaysOutTheSetUnderItsVersion(t *testing.T) {
	for _, tc := range []struct{ tag, debVersion string }{
		{"v1.0.0-rc.1", "1.0.0~rc.1-1~"},
		{"v1.0.0", "1.0.0-1~"},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			dir := releaseRepo(t)
			git(t, dir, "tag", tc.tag)
			out, err := runRelease(t, dir)
			require.NoErrorf(t, err, "make release на подменных инструментах:\n%s", out)

			releaseDir := filepath.Join(dir, "dist", "release", strings.TrimPrefix(tc.tag, "v"))
			entries, err := os.ReadDir(releaseDir)
			require.NoError(t, err)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			want := []string{
				"SHA256SUMS", "THIRD_PARTY_LICENSES",
				"bsetup-pushd-linux-amd64", "bsetup-pushd-linux-amd64.cdx.json",
				"bsetup-pushd-linux-arm64", "bsetup-pushd-linux-arm64.cdx.json",
				"bsetup-pushd-oci.tar",
				"bsetup-pushd_bookworm_amd64.deb", "bsetup-pushd_bookworm_arm64.deb",
				"bsetup-pushd_trixie_amd64.deb", "bsetup-pushd_trixie_arm64.deb",
			}
			sort.Strings(names)
			require.Equalf(t, want, names, "состав набора выпуска")

			sums, err := os.ReadFile(filepath.Join(releaseDir, "SHA256SUMS"))
			require.NoError(t, err)
			expected := make(map[string]string, len(want)-1)
			for _, name := range want[1:] {
				data, readErr := os.ReadFile(filepath.Join(releaseDir, name))
				require.NoError(t, readErr)
				expected[name] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
			for _, line := range strings.Split(strings.TrimSuffix(string(sums), "\n"), "\n") {
				parts := strings.SplitN(line, "  ", 2)
				require.Lenf(t, parts, 2, "строка SHA256SUMS: %q", line)
				hash, ok := expected[parts[1]]
				require.Truef(t, ok, "лишнее или повторное имя в SHA256SUMS: %q", parts[1])
				assert.Equalf(t, hash, parts[0], "SHA-256 файла %s", parts[1])
				delete(expected, parts[1])
			}
			assert.Emptyf(t, expected, "файлы без суммы")
			for _, dist := range []string{"bookworm", "trixie"} {
				assert.Containsf(t, out, "release: OK   "+dist+"/amd64: версия пакета", "версия пакета проверена")
				deb := filepath.Join(releaseDir, "bsetup-pushd_"+dist+"_amd64.deb")
				cmd := exec.Command("ar", "p", deb, "control.tar.xz")
				tar := exec.Command("tar", "-xOJf", "-", "./control")
				tar.Stdin, err = cmd.StdoutPipe()
				require.NoError(t, err)
				require.NoError(t, cmd.Start())
				control, err := tar.Output()
				require.NoError(t, err)
				require.NoError(t, cmd.Wait())
				assert.Containsf(t, string(control), "Version: "+tc.debVersion+dist+"1\n", "версия dpkg")
			}
			assert.Containsf(t, out, "release: OK   образ linux/arm64: ревизия", "самопроверка образа:\n%s", out)
			assert.Containsf(t, out, "release: OK   SBOM linux/amd64: платформа", "самопроверка SBOM:\n%s", out)
		})
	}
}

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

package packaging

import (
	"crypto/md5" //nolint:gosec // формат DEBIAN/md5sums задан dpkg, выбора алгоритма здесь нет
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackageInstallsBinaryUnitAndConfig(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	assert.Equalf(t, fakeELF("amd64"), readTree(t, dest, installedBinary),
		"в пакет обязан попасть переданный скрипту бинарь")
	assert.Equalf(t, fs.FileMode(0o755), modeOf(t, dest, installedBinary), "бинарь ставится исполняемым")

	unitInPackage := readTree(t, dest, "/usr/lib/systemd/system/bsetup-pushd.service")
	unitInRepo, err := os.ReadFile(unitFilePath)
	require.NoError(t, err)
	assert.Equalf(t, string(unitInRepo), string(unitInPackage),
		"юнит в пакете обязан быть тем же файлом, что лежит в build/package/systemd")
	assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, "/usr/lib/systemd/system/bsetup-pushd.service"),
		"юнит — не исполняемый файл")

	assert.Equalf(t, fs.FileMode(0o640), modeOf(t, dest, installedEnv),
		"в /etc/default кладут BSPUSH_TENANT_DEFAULT_KEY — тот же режим, что у конфига")
}

// Всё, на что ссылается юнит, обязано приезжать тем же пакетом: разъехавшийся
// путь виден не при установке, а при первом запуске.
func TestPackageShipsEverythingTheUnitReferences(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	u := readUnit(t)

	referenced := map[string]string{}
	for _, key := range []string{"ExecStart", "ExecStartPre"} {
		for _, line := range u.values(t, "Service", key) {
			fields := strings.Fields(line)
			referenced[fields[0]] = key
			referenced[fields[len(fields)-1]] = key
		}
	}
	referenced[strings.TrimPrefix(u.one(t, "Service", "EnvironmentFile"), "-")] = "EnvironmentFile"

	for path, key := range referenced {
		assert.FileExistsf(t, inTree(t, dest, path),
			"юнит ссылается на %s в %s, но пакет этого файла не содержит", path, key)
	}
}

func TestPackageShipsEveryPresetAsExample(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	for _, preset := range presets(t) {
		name := filepath.Base(preset)
		body, err := os.ReadFile(preset)
		require.NoError(t, err)

		shipped := "/usr/share/bsetup-pushd/examples/" + name
		assert.Equalf(t, string(body), string(readTree(t, dest, shipped)),
			"пресет %s обязан ехать в пакете дословной копией", name)
		assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, shipped),
			"пресет %s — справочный файл, а не исполняемый", name)
	}

	assert.FileExistsf(t, inTree(t, dest, "/usr/share/bsetup-pushd/examples/bitrix-env.toml"),
		"пресет топологии bitrix-env входит в поставку как файл конфигурации (FR-46)")
	assert.NoFileExistsf(t, inTree(t, dest, "/usr/share/bsetup-pushd/examples/"+devPreset),
		"%s с общеизвестным ключом подписи и pprof — конфигурация разработки, не пресет поставки", devPreset)
}

func TestPackageContainsNothingBesidesTheDeclaredLayout(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	expected := []string{
		"/DEBIAN/conffiles",
		"/DEBIAN/control",
		"/DEBIAN/md5sums",
		"/DEBIAN/postinst",
		"/DEBIAN/postrm",
		"/DEBIAN/prerm",
		installedBinary,
		installedConfig,
		installedEnv,
		"/etc/logrotate.d/bsetup-pushd",
		"/usr/lib/systemd/system/bsetup-pushd.service",
		"/usr/share/doc/bsetup-pushd/changelog.Debian.gz",
		"/usr/share/doc/bsetup-pushd/copyright",
		"/usr/share/doc/bsetup-pushd/" + thirdPartyLicenses,
		lintianOverrides,
	}
	for _, preset := range presets(t) {
		expected = append(expected, "/usr/share/bsetup-pushd/examples/"+filepath.Base(preset))
	}
	sort.Strings(expected)

	assert.Equalf(t, expected, treeFiles(t, dest),
		"состав пакета разошёлся с объявленным в docs/deployment.md §4")
}

// Под /etc едет только то, что администратор вправе править, и всё такое —
// conffile: иначе апгрейд пакета молча затрёт правку.
func TestConffilesCoverEveryFileUnderEtc(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	var underEtc []string
	for _, path := range treeFiles(t, dest) {
		if strings.HasPrefix(path, "/etc/") {
			underEtc = append(underEtc, path)
		}
	}

	declared := strings.Fields(string(readTree(t, dest, "/DEBIAN/conffiles")))
	sort.Strings(declared)

	assert.Equalf(t, underEtc, declared,
		"список conffiles обязан совпадать с содержимым /etc в пакете")
}

// md5sums нужен dpkg --verify. Conffiles в него не попадают: их правит
// администратор, и проверка обязана молчать на изменённом конфиге.
func TestMd5sumsCoverEveryShippedFileExceptConffiles(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	conffiles := map[string]bool{}
	for _, path := range strings.Fields(string(readTree(t, dest, "/DEBIAN/conffiles"))) {
		conffiles[path] = true
	}

	expected := map[string]string{}
	for _, path := range treeFiles(t, dest) {
		if strings.HasPrefix(path, "/DEBIAN/") || conffiles[path] {
			continue
		}
		sum := md5.Sum(readTree(t, dest, path)) //nolint:gosec // формат md5sums задан dpkg
		expected[strings.TrimPrefix(path, "/")] = hex.EncodeToString(sum[:])
	}

	listed := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(readTree(t, dest, "/DEBIAN/md5sums"))), "\n") {
		sum, path, ok := strings.Cut(strings.TrimSpace(line), "  ")
		require.Truef(t, ok, "строка md5sums %q не в формате «сумма␣␣путь»", line)
		listed[path] = sum
	}

	assert.Equalf(t, expected, listed,
		"md5sums обязан перечислять каждый неконфигурационный файл пакета с верной суммой")
}

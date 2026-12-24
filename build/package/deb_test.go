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

	assert.NoFileExistsf(t, inTree(t, dest, installedEnv),
		"/etc/default/bsetup-pushd — файл администратора: пакет его не несёт (ADR-0073)")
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
	// EnvironmentFile с «-» необязателен, и пакет его не несёт: это файл
	// администратора (TestUnitReadsEnvironmentFileWithoutRequiringIt).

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

	assert.NoFileExistsf(t, inTree(t, dest, "/usr/share/bsetup-pushd/examples/"+devPreset),
		"%s с общеизвестным ключом подписи и pprof — конфигурация разработки, не пресет поставки", devPreset)
}

// Образцы фрагмента conf.d и файла порталов tenants.d едут в examples/ своими
// каталогами — дословными копиями configs/, а не conffile'ами: их копируют в
// /etc/bsetup-pushd, и апгрейд копию не трогает. Фрагмент bitrix-env — то, чем
// пакет встаёт под nginx bitrix-env (FR-46).
func TestPackageShipsSamplesOfFragmentsAndTenantFiles(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	shipped := samples(t)
	require.Containsf(t, shipped, "conf.d/bitrix-env.toml", "образец топологии bitrix-env (FR-46)")
	require.Containsf(t, shipped, "tenants.d/example.toml", "образец файла порталов")
	for _, name := range shipped {
		path := "/usr/share/bsetup-pushd/examples/" + name
		assert.Equalf(t, readSample(t, name), string(readTree(t, dest, path)), "образец %s — дословная копия configs/", name)
		assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, path), "образец %s — справочный файл", name)
	}
	assert.NotContainsf(t, string(readTree(t, dest, "/DEBIAN/conffiles")), "/usr/share/",
		"образцы — не conffile'ы: их копируют, а не правят на месте")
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
	for _, sample := range samples(t) {
		expected = append(expected, "/usr/share/bsetup-pushd/examples/"+sample)
	}
	sort.Strings(expected)

	assert.Equalf(t, expected, treeFiles(t, dest),
		"состав пакета разошёлся с объявленным в site/content/docs/deployment/debian.md")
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

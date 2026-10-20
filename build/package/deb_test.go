package packaging

import (
	"compress/gzip"
	"crypto/md5" //nolint:gosec // формат DEBIAN/md5sums задан dpkg, выбора алгоритма здесь нет
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	buildScript = "deb/build.sh"

	testVersion = "1.2.3"
	// Момент сборки, который тест подаёт раскладке: им обязаны быть датированы
	// changelog и mtime каждого файла дерева (П10-06).
	testSourceDateEpoch = 1760000000
)

// elfMachine — поле e_machine заголовка ELF по архитектуре Debian.
var elfMachine = map[string]byte{"amd64": 0x3e, "arm64": 0xb7}

// fakeELF — заголовок ELF64 little-endian под архитектуру и метка после него.
// Раскладка проверяет архитектуру бинаря по заголовку (П10-11), но собирать Go
// ради теста раскладки незачем: настоящего исполняемого содержимого ей не
// нужно.
func fakeELF(arch string) []byte {
	header := make([]byte, 64)
	copy(header, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	header[16] = 2 // ET_EXEC
	header[18] = elfMachine[arch]
	header[20] = 1 // EV_CURRENT
	return append(header, "метка теста раскладки\n"...)
}

// stageArgs раскладывает дерево пакета скриптом сборки с заданным бинарём и
// возвращает каталог дерева, вывод и ошибку. Ни dpkg, ни Docker, ни сеть не
// нужны: dpkg-deb вызывается отдельной подкомандой скрипта.
func stageWith(t *testing.T, dist, arch string, binary []byte, extraEnv ...string) (string, string, error) {
	t.Helper()

	dest := filepath.Join(t.TempDir(), "tree")
	path := filepath.Join(t.TempDir(), "bsetup-pushd")
	require.NoError(t, os.WriteFile(path, binary, 0o755))

	cmd := exec.Command("bash", buildScript, "stage",
		"--dest", dest,
		"--version", testVersion,
		"--dist", dist,
		"--arch", arch,
		"--binary", path,
	)
	cmd.Env = append(os.Environ(), append([]string{"SOURCE_DATE_EPOCH=" + strconv.Itoa(testSourceDateEpoch)}, extraEnv...)...)
	out, err := cmd.CombinedOutput()
	return dest, string(out), err
}

// stage раскладывает дерево пакета тем же скриптом, которым его собирает make
// package/deb, с бинарём той же архитектуры.
func stage(t *testing.T, dist, arch string) string {
	t.Helper()

	dest, out, err := stageWith(t, dist, arch, fakeELF(arch))
	require.NoErrorf(t, err, "%s stage завершился ошибкой:\n%s", buildScript, out)
	return dest
}

func inTree(t *testing.T, dest, path string) string {
	t.Helper()
	return filepath.Join(dest, filepath.FromSlash(strings.TrimPrefix(path, "/")))
}

func readTree(t *testing.T, dest, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(inTree(t, dest, path))
	require.NoErrorf(t, err, "пакет обязан содержать %s", path)
	return body
}

func modeOf(t *testing.T, dest, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(inTree(t, dest, path))
	require.NoErrorf(t, err, "пакет обязан содержать %s", path)
	return info.Mode().Perm()
}

// treeFiles — все обычные файлы дерева путями от корня пакета.
func treeFiles(t *testing.T, dest string) []string {
	t.Helper()

	var files []string
	require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(dest, path)
		if relErr != nil {
			return relErr
		}
		files = append(files, "/"+filepath.ToSlash(rel))
		return nil
	}))
	sort.Strings(files)
	return files
}

// presets — пресеты конфигурации репозитория: пакет обязан нести их все,
// включая bitrix-env.toml (FR-46), а не выборочный список.
func presets(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join("..", "..", "configs", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, found, "в configs/ нет ни одного пресета")
	return found
}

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
		"в /etc/default кладут BSPUSH_SECURITY_KEY — тот же режим, что у конфига")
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
}

// copyright — в машиночитаемом формате DEP-5: lintian и инструменты аудита
// лицензий читают его как данные, а не как прозу. Текст MIT — дословно
// LICENSE репозитория (в форме поля DEP-5: отступ в пробел, пустая строка —
// «.»): второе изложение тех же условий разошлось бы с первым.
func TestPackageShipsCopyrightInDEP5(t *testing.T) {
	dest := stage(t, "trixie", "arm64")
	paragraphs := dep5(t, string(readTree(t, dest, "/usr/share/doc/bsetup-pushd/copyright")))

	header := paragraphs[0]
	assert.Equalf(t, "https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/", header["Format"],
		"первый абзац copyright — заголовок DEP-5")
	assert.Equalf(t, "bsetup-pushd", header["Upstream-Name"], "Upstream-Name")
	assert.Containsf(t, header["Comment"], "/usr/share/doc/bsetup-pushd/THIRD_PARTY_LICENSES",
		"статический бинарь несёт чужой код: copyright обязан указать, где его лицензии")

	licence, err := os.ReadFile(filepath.Join("..", "..", "LICENSE"))
	require.NoError(t, err)
	var files, text bool
	for _, p := range paragraphs[1:] {
		if p["Files"] == "*" {
			files = true
			assert.Equalf(t, "MIT", p["License"], "лицензия исходников bsetup-pushd")
			assert.Containsf(t, string(licence), "Copyright (c) "+p["Copyright"], "Copyright — тот же, что в LICENSE")
		}
		if name, body, ok := strings.Cut(p["License"], "\n"); ok && name == "MIT" {
			text = true
			assert.Equalf(t, strings.TrimSpace(string(licence)), body, "текст MIT в copyright — дословно LICENSE")
		}
	}
	assert.Truef(t, files, "в copyright нет абзаца Files: *")
	assert.Truef(t, text, "в copyright нет отдельного абзаца License: MIT с текстом лицензии")
}

// Б7: тексты лицензий вкомпилированных модулей едут в пакете рядом с
// copyright — тот же файл, что в корне репозитория и в выпуске.
func TestPackageShipsThirdPartyLicenses(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")

	want, err := os.ReadFile(filepath.Join("..", "..", thirdPartyLicenses))
	require.NoError(t, err)
	assert.Equalf(t, string(want), string(readTree(t, dest, "/usr/share/doc/bsetup-pushd/"+thirdPartyLicenses)),
		"пакет обязан нести THIRD_PARTY_LICENSES репозитория")
	assert.Equalf(t, fs.FileMode(0o644), modeOf(t, dest, "/usr/share/doc/bsetup-pushd/"+thirdPartyLicenses),
		"лицензии читаются всеми")
}

func TestPackageShipsChangelog(t *testing.T) {
	dest := stage(t, "trixie", "arm64")

	packed := readTree(t, dest, "/usr/share/doc/bsetup-pushd/changelog.Debian.gz")
	reader, err := gzip.NewReader(strings.NewReader(string(packed)))
	require.NoError(t, err, "changelog обязан быть сжат gzip — так требует Debian Policy §12.7")
	body, err := io.ReadAll(reader)
	require.NoError(t, err)

	assert.Containsf(t, string(body), testVersion+"-1~trixie1",
		"changelog обязан называть версию собираемого пакета, вышло:\n%s", body)
	assert.Containsf(t, string(body), "trixie", "changelog обязан называть дистрибутив")
}

// dep5 разбирает copyright: абзацы через пустую строку, продолжения полей —
// строки с ведущим пробелом, «.» — пустая строка внутри поля.
func dep5(t *testing.T, doc string) []map[string]string {
	t.Helper()

	var paragraphs []map[string]string
	for _, block := range strings.Split(strings.TrimSpace(doc), "\n\n") {
		p := map[string]string{}
		last := ""
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, " ") {
				require.NotEmptyf(t, last, "продолжение %q вне поля", line)
				cont := strings.TrimPrefix(line, " ")
				if cont == "." {
					cont = ""
				}
				p[last] += "\n" + cont
				continue
			}
			key, value, ok := strings.Cut(line, ":")
			require.Truef(t, ok, "строка copyright %q не вида «Поле: значение»", line)
			last = key
			p[key] = strings.TrimSpace(value)
		}
		paragraphs = append(paragraphs, p)
	}
	require.NotEmpty(t, paragraphs, "copyright пуст")
	return paragraphs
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

func TestControlNamesDistributionRevisionAndArchitecture(t *testing.T) {
	for _, tc := range []struct {
		dist, arch, version string
	}{
		{"bookworm", "amd64", testVersion + "-1~bookworm1"},
		{"bookworm", "arm64", testVersion + "-1~bookworm1"},
		{"trixie", "amd64", testVersion + "-1~trixie1"},
		{"trixie", "arm64", testVersion + "-1~trixie1"},
	} {
		t.Run(tc.dist+"/"+tc.arch, func(t *testing.T) {
			fields := controlFields(t, stage(t, tc.dist, tc.arch))

			assert.Equalf(t, "bsetup-pushd", fields["Package"], "имя пакета совпадает с именем бинаря и юнита")
			assert.Equalf(t, tc.version, fields["Version"],
				"ревизия обязана нести кодовое имя дистрибутива: один апстрим, два пакета")
			assert.Equalf(t, tc.arch, fields["Architecture"], "архитектура пакета задаётся сборкой, а не хостом")
		})
	}
}

// NFR-28: установка не требует доступа в сеть. Единственная зависимость —
// passwd: из него postinst берёт useradd. Пакет adduser зависимостью не
// годится — в Debian 13 его в базовой установке нет вовсе, и dpkg -i без сети
// на чистой системе отказал бы; passwd там есть, у него Priority: required.
// Бинарь собран с CGO_ENABLED=0 и не тянет ни libsqlite3, ни клиентских
// библиотек СУБД.
func TestControlDependsOnPasswdAndNothingElse(t *testing.T) {
	fields := controlFields(t, stage(t, "bookworm", "amd64"))

	assert.Equalf(t, "passwd", fields["Depends"],
		"любая зависимость сверх passwd — это поход в сеть на боевой машине при установке")
	assert.Emptyf(t, fields["Recommends"], "Recommends ставятся apt по умолчанию — это тот же поход в сеть")
	assert.Emptyf(t, fields["Pre-Depends"], "Pre-Depends не нужны: до распаковки пакету ничего не требуется")
}

func TestControlCarriesSizeMaintainerAndDescription(t *testing.T) {
	dest := stage(t, "bookworm", "amd64")
	fields := controlFields(t, dest)

	size, err := strconv.Atoi(fields["Installed-Size"])
	require.NoErrorf(t, err, "Installed-Size обязан быть числом килобайт, вышло %q", fields["Installed-Size"])
	assert.Positivef(t, size, "Installed-Size обязан быть больше нуля — apt показывает его до установки")

	assert.Containsf(t, fields["Maintainer"], "@", "Maintainer обязан содержать адрес почты")
	assert.NotEmptyf(t, fields["Description"], "без Description пакет не показывается в apt search")
	assert.Containsf(t, fields["Description"], "\n",
		"Description обязан иметь развёрнутую часть, а не только однострочную аннотацию")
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

// Версию пакета скрипт выводит из версии продукта — той же строки, что вшита в
// бинарь, — а не берёт отдельной (ADR-0047): пререлиз semver становится «~»,
// иначе dpkg считал бы 1.0.0-rc.1 новее 1.0.0 и апгрейд с кандидата на выпуск
// был бы понижением; dev-сборка из хеша коммита получает «0~» — версия dpkg
// обязана начинаться с цифры и не может обгонять настоящие выпуски.
func TestDebVersionDerivesFromTheProductVersion(t *testing.T) {
	for _, tc := range []struct {
		version, dist, want string
	}{
		{"1.0.0", "bookworm", "1.0.0-1~bookworm1"},
		{"1.0.0", "trixie", "1.0.0-1~trixie1"},
		{"1.0.0-rc.1", "bookworm", "1.0.0~rc.1-1~bookworm1"},
		{"1.0.0-rc.1", "trixie", "1.0.0~rc.1-1~trixie1"},
		// git describe после кандидата и после выпуска
		{"1.0.0-rc.1-3-gabc1234", "bookworm", "1.0.0~rc.1-3-gabc1234-1~bookworm1"},
		{"1.0.0-3-gabc1234", "bookworm", "1.0.0-3-gabc1234-1~bookworm1"},
		{"70a24d4-dirty", "bookworm", "0~70a24d4-dirty-1~bookworm1"},
		{"dev", "trixie", "0~dev-1~trixie1"},
	} {
		t.Run(tc.version+"/"+tc.dist, func(t *testing.T) {
			out, err := exec.Command("bash", buildScript, "debversion",
				"--version", tc.version, "--dist", tc.dist).CombinedOutput()
			require.NoErrorf(t, err, "подкоманда debversion обязана работать без бинаря и архитектуры:\n%s", out)

			assert.Equalf(t, tc.want, strings.TrimSpace(string(out)), "версия пакета из версии продукта %q", tc.version)
		})
	}
}

// debversion и раскладка считают версию одним кодом: строка, которую печатает
// debversion, обязана быть ровно той, что попадает в DEBIAN/control.
func TestDebversionPrintsWhatControlCarries(t *testing.T) {
	for _, dist := range []string{"bookworm", "trixie"} {
		t.Run(dist, func(t *testing.T) {
			out, err := exec.Command("bash", buildScript, "debversion",
				"--version", testVersion, "--dist", dist).CombinedOutput()
			require.NoErrorf(t, err, "debversion:\n%s", out)

			fields := controlFields(t, stage(t, dist, "amd64"))

			assert.Equalf(t, fields["Version"], strings.TrimSpace(string(out)),
				"debversion обязан печатать ровно ту версию, что попадает в DEBIAN/control")
		})
	}
}

func TestStagingRefusesUnknownDistributionArchitectureOrBinary(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "bsetup-pushd")
	require.NoError(t, os.WriteFile(binary, fakeELF("amd64"), 0o755))

	// Отказ проверяется и по коду выхода, и по тексту: «упало где-то дальше по
	// скрипту» — не то же самое, что «отказано с объяснением». Без второй
	// половины проверки снятая проверка аргумента выглядит исправной, потому
	// что раскладка всё равно спотыкается на первом же копировании.
	for _, tc := range []struct {
		name, says string
		args       []string
	}{
		{"неизвестный дистрибутив", "дистрибутив", []string{"--dist", "sid", "--arch", "amd64", "--binary", binary}},
		{"неизвестная архитектура", "архитектура", []string{"--dist", "bookworm", "--arch", "riscv64", "--binary", binary}},
		{"бинаря нет", "бинар", []string{"--dist", "bookworm", "--arch", "amd64", "--binary", "/нет/такого"}},
		{"версия не задана", "version", []string{"--dist", "bookworm", "--arch", "amd64", "--binary", binary, "--version", ""}},
		{"символ вне версии dpkg", "версия", []string{"--dist", "bookworm", "--arch", "amd64", "--binary", binary, "--version", "1.0.0/beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{buildScript, "stage", "--dest", filepath.Join(t.TempDir(), "tree")}, tc.args...)
			if !strings.Contains(strings.Join(tc.args, " "), "--version") {
				args = append(args, "--version", testVersion)
			}

			out, err := exec.Command("bash", args...).CombinedOutput()

			require.Errorf(t, err, "раскладка обязана отказать: %s\n%s", tc.name, out)
			assert.Containsf(t, string(out), tc.says,
				"отказ обязан назвать причину %q, а не свалиться на первом же копировании:\n%s", tc.says, out)
		})
	}
}

// controlFields разбирает DEBIAN/control: продолжения полей (строки с
// ведущим пробелом у Description) приклеиваются к своему полю.
func controlFields(t *testing.T, dest string) map[string]string {
	t.Helper()

	fields := map[string]string{}
	last := ""
	body := strings.TrimRight(string(readTree(t, dest, "/DEBIAN/control")), "\n")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			require.NotEmptyf(t, last, "продолжение %q не относится ни к одному полю", line)
			fields[last] += "\n" + strings.TrimSpace(line)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		require.Truef(t, ok, "строка control %q не в формате «Поле: значение»", line)
		last = key
		fields[key] = strings.TrimSpace(value)
	}
	return fields
}

package packaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

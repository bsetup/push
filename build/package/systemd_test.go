// Пакет packaging не содержит кода — только тесты артефактов поставки
// (шаг 15). Юнит systemd, дерево DEB-пакета и Dockerfile проверяются здесь
// как файлы: ни dpkg, ни Docker, ни сеть для этого не нужны, поэтому состав
// поставки остаётся под make audit наравне с кодом.
package packaging

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// Пути, которые юнит и DEB-пакет обязаны понимать одинаково. Здесь они
	// заданы один раз и сверяются с обоими артефактами по отдельности.
	installedBinary = "/usr/bin/bsetup-pushd"
	installedConfig = "/etc/bsetup-pushd/config.toml"
	installedEnv    = "/etc/default/bsetup-pushd"
	serviceUser     = "bsetup-pushd"
	stateDir        = "/var/lib/bsetup-pushd"
	logDir          = "/var/log/bsetup-pushd"

	unitFilePath = "systemd/bsetup-pushd.service"
)

// unit — разобранный юнит: секция → ключ → значения в порядке объявления.
// Значения складываются в срез, потому что systemd разрешает повторять ключ
// (ExecStartPre, Environment), и потеря второго вхождения спрятала бы ровно
// ту ошибку, ради которой этот разбор написан.
type unit map[string]map[string][]string

func (u unit) values(t *testing.T, section, key string) []string {
	t.Helper()
	got, ok := u[section][key]
	require.Truef(t, ok, "в юните нет ключа %s в секции [%s]", key, section)
	return got
}

func (u unit) one(t *testing.T, section, key string) string {
	t.Helper()
	got := u.values(t, section, key)
	require.Lenf(t, got, 1, "ключ %s секции [%s] задан %d раз, ожидалось одно значение", key, section, len(got))
	return got[0]
}

func readUnit(t *testing.T) unit {
	t.Helper()

	f, err := os.Open(unitFilePath)
	require.NoErrorf(t, err, "юнит systemd обязан лежать в %s — его ставит DEB-пакет", unitFilePath)
	t.Cleanup(func() { _ = f.Close() })

	parsed := unit{}
	section := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
			continue
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.Trim(line, "[]")
			if parsed[section] == nil {
				parsed[section] = map[string][]string{}
			}
		default:
			key, value, ok := strings.Cut(line, "=")
			require.Truef(t, ok, "строка юнита %q не похожа ни на секцию, ни на пару ключ=значение", line)
			require.NotEmptyf(t, section, "пара %q объявлена вне секции", line)
			parsed[section][strings.TrimSpace(key)] = append(parsed[section][strings.TrimSpace(key)], strings.TrimSpace(value))
		}
	}
	require.NoError(t, scanner.Err(), "чтение юнита")
	return parsed
}

func TestUnitStartsServeWithTheInstalledConfig(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, installedBinary+" serve -config "+installedConfig, u.one(t, "Service", "ExecStart"),
		"ExecStart обязан запускать установленный пакетом бинарь с установленным пакетом конфигом")
	assert.Equalf(t, "simple", u.one(t, "Service", "Type"),
		"один бинарь — один процесс — один юнит Type=simple, супервизор поверх systemd не нужен")
}

// ExecStartPre прогоняет config (FR-49) до старта: неверная конфигурация — это
// отказ юнита с понятным логом, а не сервер, упавший на первом запросе.
func TestUnitChecksTheSameConfigBeforeStart(t *testing.T) {
	u := readUnit(t)

	pre := u.one(t, "Service", "ExecStartPre")

	assert.Equalf(t, installedBinary+" config -config "+installedConfig, pre,
		"ExecStartPre обязан проверять ровно тот файл, который потом читает ExecStart")
}

func TestUnitRunsAsTheUnprivilegedPackageUser(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, serviceUser, u.one(t, "Service", "User"),
		"юнит обязан работать под системным пользователем пакета, а не под root")
	assert.Equalf(t, serviceUser, u.one(t, "Service", "Group"),
		"группа юнита обязана совпадать с группой, которой открыт доступ к конфигу")
}

func TestUnitConfinesWritesToStateAndLogDirectories(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, "strict", u.one(t, "Service", "ProtectSystem"),
		"ProtectSystem=strict — иначе процесс пишет куда угодно за пределами своих каталогов")
	assert.Equalf(t, "yes", u.one(t, "Service", "ProtectHome"), "ProtectHome=yes")
	assert.Equalf(t, "yes", u.one(t, "Service", "NoNewPrivileges"), "NoNewPrivileges=yes")
	assert.Equalf(t, "yes", u.one(t, "Service", "PrivateTmp"), "PrivateTmp=yes")

	writable := strings.Fields(u.one(t, "Service", "ReadWritePaths"))
	for _, dir := range []string{stateDir, logDir} {
		assert.Containsf(t, writable, dir,
			"при ProtectSystem=strict каталог %s остаётся только для чтения, пока не объявлен в ReadWritePaths", dir)
	}

	// StateDirectory/LogsDirectory заводят те же каталоги с нужными правами и
	// владельцем: без них ReadWritePaths ссылается на несуществующий путь, и
	// юнит не стартует вовсе.
	assert.Equalf(t, filepath.Base(stateDir), u.one(t, "Service", "StateDirectory"),
		"StateDirectory обязан заводить каталог %s", stateDir)
	assert.Equalf(t, filepath.Base(logDir), u.one(t, "Service", "LogsDirectory"),
		"LogsDirectory обязан заводить каталог %s", logDir)
}

// EnvironmentFile с ведущим «-»: файл /etc/default — conffile, администратор
// вправе его выпотрошить, и отсутствующий файл не должен валить юнит.
func TestUnitReadsEnvironmentFileWithoutRequiringIt(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, "-"+installedEnv, u.one(t, "Service", "EnvironmentFile"),
		"EnvironmentFile обязан быть необязательным (ведущий дефис) и указывать на %s", installedEnv)
}

// LimitNOFILE — с запасом выше планки NFR-23: каждое WS-соединение это
// файловый дескриптор, плюс слушающие сокеты и пул соединений к драйверам.
func TestUnitRaisesFileDescriptorLimitAboveTenThousandConnections(t *testing.T) {
	u := readUnit(t)

	limit, err := strconv.Atoi(u.one(t, "Service", "LimitNOFILE"))
	require.NoError(t, err, "LimitNOFILE обязан быть числом")

	assert.Greaterf(t, limit, 10_000,
		"LimitNOFILE=%d не оставляет запаса над планкой NFR-23 в 10 000 соединений", limit)
}

// GOMEMLIMIT — мягкий предел кучи: без него сборщик мусора доводит процесс до
// OOM-killer раньше штатной деградации (ADR-0005), а OOM-kill это SIGKILL без
// рассылки SERVER_RESTART и без ожидания активных запросов (ADR-0007).
func TestUnitCapsHeapForTheGarbageCollector(t *testing.T) {
	u := readUnit(t)

	env := u.values(t, "Service", "Environment")

	var found bool
	for _, e := range env {
		if strings.HasPrefix(strings.Trim(e, `"`), "GOMEMLIMIT=") {
			found = true
		}
	}
	assert.Truef(t, found, "в юните нет Environment=GOMEMLIMIT=…, задано: %v", env)
}

func TestUnitRestartsAndComesUpAfterReboot(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, "always", u.one(t, "Service", "Restart"),
		"Restart=always — процесс обязан подниматься после падения")
	assert.NotEmptyf(t, u.one(t, "Service", "RestartSec"),
		"RestartSec обязан быть задан, иначе рестарт идёт по умолчанию в 100 мс")
	assert.Equalf(t, "multi-user.target", u.one(t, "Install", "WantedBy"),
		"без [Install] WantedBy юнит нельзя включить в автозапуск")
	assert.Equalf(t, "network-online.target", u.one(t, "Unit", "After"),
		"слушатели биндятся на конкретные адреса — сеть обязана быть поднята")
	assert.Equalf(t, "network-online.target", u.one(t, "Unit", "Wants"),
		"After без Wants не тянет network-online.target в транзакцию")
}

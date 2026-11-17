// Пакет packaging не содержит кода — только тесты артефактов поставки.
// Юнит systemd, дерево DEB-пакета и Dockerfile проверяются здесь как файлы: ни
// dpkg, ни Docker, ни сеть для этого не нужны, поэтому состав поставки
// остаётся под make audit наравне с кодом.
package packaging

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// Пути, которые юнит и DEB-пакет обязаны понимать одинаково. Здесь они
	// заданы один раз и сверяются с обоими артефактами по отдельности.
	installedBinary = "/usr/bin/bsetup-pushd"
	installedConfig = "/etc/bsetup-pushd/config.toml"
	serviceUser     = "bsetup-pushd"
	stateDir        = "/var/lib/bsetup-pushd"
	logDir          = "/var/log/bsetup-pushd"

	// Каталоги фрагментов и порталов и портал default: их заводит postinst,
	// а не архив пакета (ADR-0073).
	etcConfD          = "/etc/bsetup-pushd/conf.d"
	etcTenantsD       = "/etc/bsetup-pushd/tenants.d"
	defaultTenantPath = etcTenantsD + "/default.toml"

	// installedEnv — EnvironmentFile юнита: файл администратора, пакет его
	// не несёт, и юнит обходится без него (ведущий «-»).
	installedEnv = "/etc/default/bsetup-pushd"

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
	return parseUnit(t, f)
}

// parseUnit разбирает текст юнита или дроп-ина: секции, пары ключ=значение,
// комментарии пропускаются.
func parseUnit(t *testing.T, r io.Reader) unit {
	t.Helper()

	parsed := unit{}
	section := ""
	scanner := bufio.NewScanner(r)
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
	require.NoErrorf(t, scanner.Err(), "юнит systemd обязан читаться до конца")
	return parsed
}

func TestUnitStartsServeWithTheInstalledConfig(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, installedBinary+" serve -config "+installedConfig, u.one(t, "Service", "ExecStart"),
		"ExecStart обязан запускать установленный пакетом бинарь с установленным пакетом конфигом")
}

// Type=notify (NFR-31, ADR-0071): процесс сам сообщает systemd о готовности,
// и systemctl start, перезапуск при апгрейде и postinst видят, поднялся ли
// процесс, а не только то, что он запущен. Уведомления принимаются только от
// главного процесса — умолчание NotifyAccess=main: ExecReload и ExecStartPre
// уведомлять не должны. Срок старта — умолчание systemd: долгие шаги старта
// процесс продлевает сам (EXTEND_TIMEOUT_USEC), и зависание вне них systemd
// ловит в обычный срок.
func TestUnitWaitsForReadinessOfTheProcess(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, "notify", u.one(t, "Service", "Type"),
		"Type=notify — systemctl start возвращается, когда процесс обслуживает, а не когда он запущен")
	assert.NotContainsf(t, u["Service"], "NotifyAccess",
		"NotifyAccess — умолчание main: уведомлять о состоянии сервиса может только сам процесс serve")
	assert.NotContainsf(t, u["Service"], "TimeoutStartSec",
		"срок старта — умолчание systemd: долгие шаги процесс продлевает сам, и поднимать его незачем")
}

// ExecStartPre прогоняет config (FR-49) до старта: неверная конфигурация — это
// отказ юнита с понятным логом, а не сервер, упавший на первом запросе.
func TestUnitChecksTheSameConfigBeforeStart(t *testing.T) {
	u := readUnit(t)

	pre := u.one(t, "Service", "ExecStartPre")

	assert.Equalf(t, installedBinary+" config -config "+installedConfig, pre,
		"ExecStartPre обязан проверять ровно тот файл, который потом читает ExecStart")
}

// systemctl reload перечитывает конфигурацию (FR-57, ADR-0070): ExecReload —
// подкоманда reload с тем же файлом, что у ExecStart, а каталог, через
// который она передаёт процессу свежее окружение, — RuntimeDirectory,
// закрытый от всех, кроме пользователя сервиса: в снимке ключи арендаторов.
func TestUnitReloadRunsReloadCommand(t *testing.T) {
	u := readUnit(t)

	assert.Equalf(t, installedBinary+" reload -config "+installedConfig, u.one(t, "Service", "ExecReload"),
		"ExecReload обязан перечитывать ровно тот файл, который читает ExecStart")
	assert.Equalf(t, serviceUser, u.one(t, "Service", "RuntimeDirectory"),
		"RuntimeDirectory даёт reload и serve общий каталог передачи окружения — /run/%s", serviceUser)
	assert.Equalf(t, "0700", u.one(t, "Service", "RuntimeDirectoryMode"),
		"каталог передачи окружения не читается никем, кроме пользователя сервиса")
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

// EnvironmentFile с ведущим «-»: /etc/default/bsetup-pushd пакет не ставит —
// его заводит администратор, если переменные BSPUSH_* ему нужны, — и без
// файла юнит обязан стартовать.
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
	require.NoErrorf(t, err, "LimitNOFILE обязан быть числом")

	assert.Greaterf(t, limit, 10_000,
		"LimitNOFILE=%d не оставляет запаса над планкой NFR-23 в 10 000 соединений", limit)
}

// GOMEMLIMIT — только в паре с MemoryMax. Мягкий предел без жёсткого
// не защищает от OOM, а под нагрузкой выше него сборщик мусора работает
// непрерывно: прежние 450MiB в юните — около 10 тысяч WebSocket при планке
// NFR-23 в десять. Пара задаётся дроп-ином по памяти машины
// (docs/deployment.md §2.3); в пакетном юните нет ни того, ни другого.
func TestUnitPairsGOMEMLIMITWithMemoryMax(t *testing.T) {
	u := readUnit(t)

	var limit string
	for _, e := range u["Service"]["Environment"] {
		if v, ok := strings.CutPrefix(strings.Trim(e, `"`), "GOMEMLIMIT="); ok {
			limit = v
		}
	}
	memoryMax := u["Service"]["MemoryMax"]

	assert.Equalf(
		t,
		limit == "",
		len(memoryMax) == 0,
		"GOMEMLIMIT (%q) задаётся только вместе с MemoryMax (%v): без жёсткого предела мягкий лишь гоняет сборщик",
		limit,
		memoryMax,
	)
	assert.Emptyf(t, limit, "размер памяти зависит от машины — пару задаёт дроп-ин администратора, а не пакет")
}

// Без ключа ExecStartPre отказывает, и Restart=always повторял старт
// без конца — 17 раз за 40 с: умолчание systemd (5 запусков за 10 с) при
// RestartSec=2 не срабатывает никогда. Предел обязан успевать сработать:
// StartLimitBurst перезапусков с паузой RestartSec укладываются в
// StartLimitIntervalSec.
func TestUnitStopsRestartingAConfigurationThatCannotStart(t *testing.T) {
	u := readUnit(t)

	interval := seconds(t, u.one(t, "Unit", "StartLimitIntervalSec"))
	burst, err := strconv.Atoi(u.one(t, "Unit", "StartLimitBurst"))
	require.NoErrorf(t, err, "StartLimitBurst обязан быть числом")
	pause := seconds(t, u.one(t, "Service", "RestartSec"))

	assert.Lessf(t, time.Duration(burst)*pause, interval,
		"%d перезапусков по %v не укладываются в StartLimitIntervalSec=%v — предел не сработает", burst, pause, interval)
	assert.Equalf(t, 60*time.Second, interval, "StartLimitIntervalSec=60")
	assert.Equalf(t, 5, burst, "StartLimitBurst=5")
}

// Срок остановки задан явно и покрывает весь бюджет мягкой остановки
// конфигурации пакета — shutdown_delay + shutdown_timeout и три последних
// шага по 250 мс (ADR-0042), — иначе systemd добивает процесс SIGKILL посреди
// рассылки SERVER_RESTART и ожидания запросов.
func TestUnitStopTimeoutCoversTheShutdownBudget(t *testing.T) {
	u := readUnit(t)
	fsys := layout(readSource(t, conffileSource), map[string]string{"tenants.d/default.toml": defaultTenantFile(testKey)})
	cfg, _, err := load(fsys, nil)
	require.NoErrorf(t, err, "конфигурация пакета с порталом default")

	budget := cfg.Server.ShutdownDelay.Duration() + cfg.Server.ShutdownTimeout.Duration() + 3*250*time.Millisecond
	stop := seconds(t, u.one(t, "Service", "TimeoutStopSec"))

	assert.Greaterf(t, stop, budget, "TimeoutStopSec=%v не покрывает остановку конфигурации пакета (%v)", stop, budget)
}

// seconds разбирает время юнита: число секунд или длительность Go.
func seconds(t *testing.T, v string) time.Duration {
	t.Helper()
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second
	}
	d, err := time.ParseDuration(v)
	require.NoErrorf(t, err, "значение %q — не секунды и не длительность", v)
	return d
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

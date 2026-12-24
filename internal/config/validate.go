package config

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// validate проверяет конфигурацию целиком и возвращает предупреждения (старт
// не блокируют) вместе с ошибкой, если хоть одно жёсткое правило нарушено
// (site/content/docs/configuration/validation.md).
//
// Ошибки собираются все сразу: оператор, правящий конфиг, видит полный список
// за один запуск `config`, а не чинит их по одной.
// problems — нарушения, найденные раньше валидатора (слой key_file и
// наследование лимитов арендаторов): они печатаются тем же списком.
func (c Config) validate(problems []string) ([]string, error) {
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	c.checkEnums(add)
	c.checkServer(add)
	c.checkPaths(add)
	c.checkClusterCombination(add)
	c.checkSecurity(add)
	c.checkTenants(add)
	c.checkTenantEnv(add)
	c.checkDrivers(add)
	c.checkDSNs(add)
	c.checkRedisDSNs(add)
	c.checkFileDSNs(add)
	c.checkLimits(add)
	c.checkListeners(add)
	c.checkNetworks(add)

	return c.collectWarnings(), refusal(problems)
}

// refusal — отказ со всеми нарушениями списком; без нарушений — nil.
func refusal(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return errors.New("конфигурация неработоспособна:\n  - " + strings.Join(problems, "\n  - "))
}

type reporter func(format string, args ...any)

func (c Config) checkEnums(add reporter) {
	if !oneOf(c.Server.Mode, Modes) {
		add("server.mode = %q — допустимы %s", c.Server.Mode, strings.Join(Modes, ", "))
	}
	if !oneOf(c.Store.Name, StoreDrivers) {
		add("store.driver = %q — допустимы %s", c.Store.Name, strings.Join(StoreDrivers, ", "))
	}
	if !oneOf(c.Bus.Name, BusDrivers) {
		add("bus.driver = %q — допустимы %s", c.Bus.Name, strings.Join(BusDrivers, ", "))
	}
	if !oneOf(c.Presence.Name, PresenceDrivers) {
		add("presence.driver = %q — допустимы %s", c.Presence.Name, strings.Join(PresenceDrivers, ", "))
	}
	if !oneOf(c.Security.Algo, SignAlgos) {
		add("security.algo = %q — допустимы %s", c.Security.Algo, strings.Join(SignAlgos, ", "))
	}
	if !oneOf(c.Log.Level, LogLevels) {
		add("log.level = %q — допустимы %s", c.Log.Level, strings.Join(LogLevels, ", "))
	}
	if !oneOf(c.Log.Format, LogFormats) {
		add("log.format = %q — допустимы %s", c.Log.Format, strings.Join(LogFormats, ", "))
	}
	if !oneOf(c.Tenants.Source, TenantSources) {
		add("tenants.source = %q — допустимы %s", c.Tenants.Source, strings.Join(TenantSources, ", "))
	}
}

// checkPaths проверяет литеральные пути маршрутов. Пустой путь опаснее всего:
// роутер сопоставляет HTTP-маршруты по префиксу, а префикс "" совпадает с любым
// запросом — маршрут, оставшийся без пути, молча перехватил бы весь слушатель.
// Неканонический путь недостижим: роутер отвергает такой запрос раньше
// сопоставления (CheckPath, ADR-0033). Два ключа с одним путём делают
// маршруты неразличимыми: запрос получил бы тот, кого роутер проверит первым.
func (c Config) checkPaths(add reporter) {
	paths := []struct{ key, path string }{
		{"paths.sub", c.Paths.Sub},
		{"paths.subws", c.Paths.SubWS},
		{"paths.pub", c.Paths.Pub},
		{"paths.rest", c.Paths.Rest},
	}
	for i, p := range paths {
		if p.path == "" {
			add("%s пуст: префикс пустой строки совпадает с любым запросом и перехватил бы весь слушатель", p.key)
			continue
		}
		if err := CheckPath(p.path); err != nil {
			add("%s = %q: %v — роутер отвергает такой запрос, и маршрут был бы недостижим", p.key, p.path, err)
		}
		for _, q := range paths[i+1:] {
			if q.path == p.path {
				add("%s и %s совпадают (%q): маршруты стали бы неразличимы для роутера", p.key, q.key, p.path)
			}
		}
	}
}

func (c Config) checkClusterCombination(add reporter) {
	if c.Server.Mode != ModeCluster {
		return
	}
	if c.Store.Name == DriverSQLite || c.Store.Name == DriverMemory {
		add("режим cluster со store.driver = %q: история не реплицируется между узлами, у каждого своя", c.Store.Name)
	}
	if c.Bus.Name == DriverLocal {
		add("режим cluster с bus.driver = \"local\": публикация с одного узла не достигнет подписчиков на других (FR-37)")
	}
	if c.Presence.Name == DriverMemory {
		add("режим cluster с presence.driver = \"memory\": channelStats и восстановление шины увидят " +
			"только свой процесс, а inspect -processes со стороны — ни одного")
	}
	if c.Presence.Name == DriverSQL && fileDSN(c.Presence.DSN) {
		// Адрес печатается без пароля: отказ валидатора уходит в journald
		// так же, как вывод config (NFR-22).
		add(
			"режим cluster с presence.dsn = %q: путь к файлу — это база SQLite, у каждого узла своя, и разделяемого состояния в ней нет",
			RedactDSN(c.Presence.DSN),
		)
	}
}

// fileDSN отвечает, указывает ли строка подключения на локальный файл, а не на
// сетевую СУБД: валидатору нужен ответ на вопрос «разделяемое ли это
// состояние». Правило то же, по которому драйвер выбирает диалект
// (SQLDialect).
func fileDSN(dsn string) bool {
	return strings.TrimSpace(dsn) != "" && SQLDialect(dsn) == DriverSQLite
}

// MinBusRetention — нижняя граница bus.retention, санитарный минимум: потолок
// одной паузы переподключения шины redis. Короче него поток обрезал бы
// позицию процесса, пока тот ждёт одну паузу. Дочитывания граница не обещает:
// дочитывается разрыв, который вместе с обнаружением и последней паузой
// короче срока, а разрыв, дошедший до потолка паузы, возвращается к потоку
// больше чем через минуту пауз — его дочитывает только срок длиннее, и
// умолчание в 5 минут взято с запасом (ADR-0080).
// Экспортирована ради теста драйвера, который сверяет её с потолком паузы:
// config не может импортировать драйвер — тот сам импортирует config.
const MinBusRetention = 30 * time.Second

// checkDrivers проверяет секции портов: строку подключения у драйвера,
// которому она необходима, и границы работы с сервисом. Ноль в op_timeout и
// max_open_conns драйвер понимал бы как умолчание, а отрицательное значение —
// тоже: записанное оператором число молча не действовало бы. Срок хранения
// потока проверяется и при шине local, как op_timeout: негодное значение не
// должно ждать смены драйвера.
func (c Config) checkDrivers(add reporter) {
	check := func(port string, d Driver) {
		if driversRequiringDSN[port][d.Name] && d.DSN == "" {
			add("%s.driver = %q требует непустой %s.dsn", port, d.Name, port)
		}
		if d.OpTimeout <= 0 {
			add("%s.op_timeout = %s: срок операции обязан быть больше нуля", port, d.OpTimeout)
		}
		if d.MaxOpenConns <= 0 {
			add("%s.max_open_conns = %d: предел пула обязан быть больше нуля", port, d.MaxOpenConns)
		}
	}
	check("store", c.Store)
	check("bus", c.Bus.Driver)
	check("presence", c.Presence)
	if c.Bus.Retention < Duration(MinBusRetention) {
		add("bus.retention = %s: срок не меньше %s, потолка одной паузы переподключения шины — иначе поток "+
			"обрезал бы позицию процесса, пока тот ждёт одну паузу, и пропущенное за разрыв не дочитывалось бы "+
			"(ADR-0080)", c.Bus.Retention, MinBusRetention)
	}
}

// checkNetworks проверяет, что списки адресов записаны в нотации CIDR:
// сопоставление сетями вместо подстроки — осознанное отклонение от оригинала
// (NFR-20, ADR-0015), и оно требует, чтобы запись была разбираема.
func (c Config) checkNetworks(add reporter) {
	validate := func(key string, cidrs []string) {
		for _, s := range cidrs {
			if _, _, err := net.ParseCIDR(s); err != nil {
				add("%s: %q не является сетью в нотации CIDR (нужно, например, 10.0.0.0/8)", key, s)
			}
		}
	}
	validate("security.trusted_proxies", c.Security.TrustedProxies)
	validate("observability.pprof_allow", c.Observability.PprofAllow)
}

package config

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// validate проверяет конфигурацию целиком и возвращает предупреждения (старт
// не блокируют) вместе с ошибкой, если хоть одно жёсткое правило нарушено
// (docs/configuration.md §7).
//
// Ошибки собираются все сразу, а не по первой найденной: оператор, правящий
// конфиг, должен увидеть полный список проблем за один запуск `config`, а не
// чинить их по одной.
func (c Config) validate() ([]string, error) {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	c.checkEnums(add)
	c.checkPaths(add)
	c.checkClusterCombination(add)
	c.checkSecurityAndTenants(add)
	c.checkDrivers(add)
	c.checkPayloadCeiling(add)
	c.checkChannelsCeiling(add)
	c.checkListeners(add)
	c.checkNetworks(add)

	warnings := c.collectWarnings()

	if len(problems) > 0 {
		return warnings, errors.New("конфигурация неработоспособна:\n  - " + strings.Join(problems, "\n  - "))
	}
	return warnings, nil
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
// сопоставления (CheckPath, ADR-0033).
func (c Config) checkPaths(add reporter) {
	for key, path := range map[string]string{
		"paths.sub":   c.Paths.Sub,
		"paths.subws": c.Paths.SubWS,
		"paths.pub":   c.Paths.Pub,
		"paths.rest":  c.Paths.Rest,
		"paths.stat":  c.Paths.Stat,
	} {
		if path == "" {
			add("%s пуст: префикс пустой строки совпадает с любым запросом и перехватил бы весь слушатель", key)
			continue
		}
		if err := CheckPath(path); err != nil {
			add("%s = %q: %v — роутер отвергает такой запрос, и маршрут был бы недостижим", key, path, err)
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
		add("режим cluster с presence.driver = \"memory\": /server-stat/ и channelStats увидят только свой процесс")
	}
	if c.Presence.Name == DriverSQL && fileDSN(c.Presence.DSN) {
		// Адрес печатается без пароля: отказ валидатора уходит в journald
		// так же, как вывод config (NFR-22).
		add("режим cluster с presence.dsn = %q: путь к файлу — это база SQLite, у каждого узла своя, и разделяемого состояния в ней нет", RedactDSN(c.Presence.DSN))
	}
}

// fileDSN отвечает, указывает ли строка подключения на локальный файл, а не на
// сетевую СУБД. Проверка узкая намеренно: разбор диалекта целиком живёт в
// драйвере (sqldb.Dialect), импортировать его сюда нельзя — sqldb зависит от
// этого пакета через push, и получился бы цикл. Валидатору нужен ответ на один
// вопрос: «разделяемое ли это состояние», а на него хватает отсутствия схемы
// подключения.
func fileDSN(dsn string) bool {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return false
	}
	for _, prefix := range []string{"postgres://", "postgresql://", "mysql://"} {
		if strings.HasPrefix(trimmed, prefix) {
			return false
		}
	}
	// Форма go-sql-driver/mysql: user:pass@tcp(host:port)/db — схемы у неё нет
	// вовсе, но и файлом она не является.
	return !strings.Contains(trimmed, "@tcp(")
}

func (c Config) checkSecurityAndTenants(add reporter) {
	if c.Security.Key == "" && len(c.TenantList) == 0 {
		add("не задан ни security.key, ни один [[tenant]]: работоспособная конфигурация без ключа подписи невозможна (NFR-18, ADR-0006)")
	}

	seenID := map[string]bool{}
	seenHost := map[string]string{}
	seenClientID := map[string]string{}
	for i, t := range c.TenantList {
		where := fmt.Sprintf("tenant[%d]", i)
		if t.ID == "" {
			add("%s: пустой id", where)
		}
		if t.Key == "" {
			add("%s (id = %q): пустой key — арендатор не сможет проверить ни одной подписи", where, t.ID)
		}
		if t.Algo != "" && !oneOf(t.Algo, SignAlgos) {
			add("%s: algo = %q — допустимы %s", where, t.Algo, strings.Join(SignAlgos, ", "))
		}
		if t.ID != "" && seenID[t.ID] {
			add("два арендатора с одинаковым id = %q: нарушает изоляцию по tenant_id (FR-43)", t.ID)
		}
		seenID[t.ID] = true

		for _, h := range t.Hosts {
			if prev, dup := seenHost[h]; dup {
				add("хост %q объявлен и у арендатора %q, и у %q: арендатор запроса не определяется однозначно (FR-41)", h, prev, t.ID)
			}
			seenHost[h] = t.ID
		}
		if t.ClientID != "" {
			if prev, dup := seenClientID[t.ClientID]; dup {
				add("client_id %q объявлен и у арендатора %q, и у %q: арендатор запроса не определяется однозначно (FR-41)", t.ClientID, prev, t.ID)
			}
			seenClientID[t.ClientID] = t.ID
		}
	}

	if c.Tenants.Source != TenantSourceConfig && c.Tenants.DSN == "" {
		add("tenants.source = %q, но tenants.dsn пуст: источник арендаторов в БД включён, а подключаться некуда", c.Tenants.Source)
	}
}

func (c Config) checkDrivers(add reporter) {
	check := func(port string, d Driver) {
		if driversRequiringDSN[port][d.Name] && d.DSN == "" {
			add("%s.driver = %q требует непустой %s.dsn", port, d.Name, port)
		}
	}
	check("store", c.Store)
	check("bus", c.Bus)
	check("presence", c.Presence)
}

func (c Config) checkListeners(add reporter) {
	seenAddr := map[string]bool{}
	for i, l := range c.Listeners {
		where := fmt.Sprintf("listener[%d]", i)
		if l.Address == "" {
			add("%s: не задан address", where)
		}
		if len(l.Routes) == 0 {
			add("%s (%s): пустой routes — слушатель не обслуживает ни одного запроса", where, l.Address)
		}
		for _, r := range l.Routes {
			if !oneOf(r, Routes) {
				add("%s: маршрут %q не поддерживается — допустимы %s", where, r, strings.Join(Routes, ", "))
			}
		}
		if bindable(l.Address) && seenAddr[l.Address] {
			add("два слушателя на одном адресе %q: конфликт биндинга при старте", l.Address)
		}
		seenAddr[l.Address] = true

		switch {
		case l.TLS.CertFile != "" && l.TLS.KeyFile == "":
			add("%s: задан tls.cert_file без tls.key_file — TLS требует оба файла", where)
		case l.TLS.KeyFile != "" && l.TLS.CertFile == "":
			add("%s: задан tls.key_file без tls.cert_file — TLS требует оба файла", where)
		}

		if bindable(l.Address) && l.Address == c.Observability.Address {
			add("observability.address %q совпадает с адресом %s: конфликт биндинга при старте", l.Address, where)
		}
	}
}

// bindable отвечает, занимает ли запись конкретный адрес. Пустая — нет, и
// нулевой порт — тоже: он означает «любой свободный», а такие адреса не
// конфликтуют никогда, потому что порт выдаёт ядро и выдаёт разный.
func bindable(address string) bool {
	if address == "" {
		return false
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		// Запись не разбирается как host:port — сравнивать её можно только
		// целиком, и совпадение двух таких записей конфликтом остаётся.
		return true
	}
	return port != "0"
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

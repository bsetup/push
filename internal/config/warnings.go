package config

import "fmt"

// Предупреждения валидатора: сочетания, которые работают, но почти наверняка
// означают ошибку эксплуатанта. Вынесено из validate.go по сущности: отказ и
// предупреждение — разные решения, и держать их в одном файле сверх ~250 строк
// незачем (NFR-03).

func (c Config) collectWarnings() []string {
	var w []string
	add := func(format string, args ...any) { w = append(w, fmt.Sprintf(format, args...)) }

	storeIsLocal := c.Store.Name == DriverSQLite || c.Store.Name == DriverMemory

	if storeIsLocal && c.Bus.Name == DriverRedis {
		add("store.driver = %q при bus.driver = \"redis\": история останется локальной для инстанса — межинстансная шина есть, читать историю с других узлов нечем", c.Store.Name)
	}
	if c.Server.Mode == ModeSingle && c.Store.Name == DriverMemory {
		add("режим single со store.driver = \"memory\": данные не переживут перезапуск процесса")
	}
	if c.Server.Mode == ModeSingle && c.Presence.Name == DriverMemory {
		add("режим single с presence.driver = \"memory\": не соответствует смыслу режима, хотя корректно для одного процесса")
	}
	// У single шина на Redis — умолчание самого режима: задел на переход к
	// cluster без правки конфигурации шины, и предупреждать о ней значило бы
	// спорить с пресетом. У standalone её называют явно.
	if c.Server.Mode == ModeStandalone && c.Bus.Name == DriverRedis {
		add("режим standalone с bus.driver = \"redis\": внешняя шина не даёт выигрыша при одном процессе — " +
			"задел на несколько инстансов даёт режим single")
	}
	if !c.Limits.RateLimitEnabled && (c.Limits.RateLimitPubRPS > 0 || c.Limits.RateLimitSubRPS > 0) {
		add("пороги частоты заданы, но limits.rate_limit_enabled = false — значения игнорируются")
	}
	if l := c.Limits; l.MaxConnections > 0 && l.MaxConnectionsPerAddr >= l.MaxConnections {
		add("limits.max_connections_per_addr = %d не меньше limits.max_connections = %d: предел адреса не действует — "+
			"один адрес и так не займёт больше мест, чем есть у процесса (ADR-0056)", l.MaxConnectionsPerAddr, l.MaxConnections)
	}
	c.trustedRoutesOnWildcard(add)
	keyUnused := c.Security.Key != "" && len(c.TenantList) > 0 && c.Tenants.Source != TenantSourceSQL
	if keyUnused {
		add("security.key не действует: при явных [[tenant]] неявный арендатор default не создаётся, и запрос без " +
			"совпавшего clientId или Host получает 4036 (FR-45)")
	}
	if c.Tenants.Source == TenantSourceSQL && len(c.TenantList) > 0 {
		add("tenants.source = \"sql\": [[tenant]] из файла не читаются — арендаторы берутся только из таблицы; " +
			"файл и таблица вместе — tenants.source = \"both\"")
	}
	c.shortSigningKeys(add, keyUnused)
	if c.Security.TestKey != "" {
		add("security.test_key задан: им подписываются каналы всех арендаторов — в бою оставьте его пустым (ADR-0028)")
		if c.Security.TestKey == c.Security.Key {
			add("security.test_key совпадает с security.key: диагностический трафик неотличим от боевого")
		}
		for _, t := range c.TenantList {
			if c.Security.TestKey == t.Key {
				add("security.test_key совпадает с ключом арендатора %q: диагностический трафик неотличим от боевого", t.ID)
			}
		}
	}
	return w
}

// shortSigningKeys предупреждает о ключах портала короче MinKeyBytes. Отказом
// это не сделано: ключ задаёт портал (pull.signature_key), и сервер, не
// принявший его, не обслуживал бы портал вовсе (ADR-0060). Ключ, который
// уже отвергнут (пустой, пробелы, плейсхолдер), и ключ, который не действует
// (security.key при явных [[tenant]], [[tenant]] при source = "sql"), о длине
// не предупреждают: о нём уже сказано.
func (c Config) shortSigningKeys(add reporter, keyUnused bool) {
	weak := func(key string) bool { return CheckSigningKey(key) == nil && len(key) < MinKeyBytes }
	advice := fmt.Sprintf("подпись коротким ключом подбирается быстрее — задайте на портале случайный ключ не короче %d байт "+
		"(ADR-0060)", MinKeyBytes)
	if !keyUnused && weak(c.Security.Key) {
		add("security.key короче %d байт: %s", MinKeyBytes, advice)
	}
	if c.Tenants.Source == TenantSourceSQL {
		return
	}
	for _, t := range c.TenantList {
		if weak(t.Key) {
			add("ключ арендатора %q короче %d байт: %s", t.ID, MinKeyBytes, advice)
		}
	}
}

// trustedRoutesOnWildcard предупреждает о доверенных маршрутах на адресе,
// открытом всем сетям: pub и stat не спрашивают подписи, и защищает их только
// сетевая изоляция (NFR-21). Отказом это не сделано: в контейнере и в
// топологии bitrix-env с WS_HOST слушать шире loopback законно, если сеть
// закрыта снаружи (docs/deployment.md §3.2).
func (c Config) trustedRoutesOnWildcard(add func(format string, args ...any)) {
	for i, l := range c.Listeners {
		ep, err := parseEndpoint(l.Address)
		if err != nil || !ep.wildcard {
			continue
		}
		for _, r := range l.Routes {
			if r == RoutePub || r == RouteStat {
				add("listener[%d]: маршрут %s на %s открыт всем сетям — доверенные pub и stat защищены только сетевой "+
					"изоляцией, закройте порт снаружи или слушайте внутренний адрес (NFR-21)", i, r, l.Address)
			}
		}
	}
}

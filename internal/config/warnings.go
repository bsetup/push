package config

import (
	"fmt"
	"net"
)

// Предупреждения валидатора: сочетания, которые работают, но почти наверняка
// означают ошибку эксплуатанта. Вынесено из validate.go по сущности: отказ и
// предупреждение — разные решения, и держать их в одном файле сверх ~250 строк
// незачем (NFR-03).

func (c Config) collectWarnings() []string {
	var w []string
	add := func(format string, args ...any) { w = append(w, fmt.Sprintf(format, args...)) }

	storeIsLocal := c.Store.Name == DriverSQLite || c.Store.Name == DriverMemory

	if storeIsLocal && c.Bus.Name == DriverRedis {
		add(
			"store.driver = %q при bus.driver = \"redis\": история останется локальной для инстанса — межинстансная шина есть, читать историю с других узлов нечем",
			c.Store.Name,
		)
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
	// Отказом это не сделано: на прямом слушателе без прокси доверенные сети
	// не нужны, и такая конфигурация верна (СК-192).
	if n := c.Limits.MaxConnectionsPerAddr; n > 0 && len(c.Security.TrustedProxies) == 0 {
		add("limits.max_connections_per_addr = %d при пустом security.trusted_proxies: за обратным прокси все клиенты "+
			"приходят с его адреса, и предел адреса становится пределом всего портала — впишите адрес прокси в "+
			"security.trusted_proxies; на прямом слушателе без прокси предупреждение можно не учитывать (ADR-0056)", n)
	}
	c.trustedRoutesOnWildcard(add)
	c.trustEveryForwardedFor(add)
	if c.Observability.PprofEnabled && c.Observability.Address == "" {
		add("observability.pprof_enabled = true при пустом observability.address: профилировщик не поднимется: " +
			"служебный слушатель не задан")
	}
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
	advice := fmt.Sprintf(
		"подпись коротким ключом подбирается быстрее — задайте на портале случайный ключ не короче %d байт "+
			"(ADR-0060)",
		MinKeyBytes,
	)
	if !keyUnused && IsShortSigningKey(c.Security.Key) {
		add("security.key короче %d байт: %s", MinKeyBytes, advice)
	}
	if c.Tenants.Source == TenantSourceSQL {
		return
	}
	for _, t := range c.TenantList {
		if IsShortSigningKey(t.Key) {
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

// trustEveryForwardedFor предупреждает о сети /0 в trusted_proxies: заголовку
// X-Forwarded-For тогда верят от любого пира, и адрес в журнале, ключ
// ограничителя частоты и предел соединений адреса выбирает сам клиент
// (СК-427). Отказом это не сделано — как и широкая сеть пресета cluster
// (СК-30), это решение эксплуатанта.
func (c Config) trustEveryForwardedFor(add reporter) {
	for _, s := range c.Security.TrustedProxies {
		if _, n, err := net.ParseCIDR(s); err == nil {
			if ones, _ := n.Mask.Size(); ones == 0 {
				add("security.trusted_proxies содержит %s: доверие X-Forwarded-For любого клиента — адрес в журнале, "+
					"ключ ограничителя частоты и предел соединений на адрес выбирает клиент; укажите адреса своих прокси", s)
			}
		}
	}
}

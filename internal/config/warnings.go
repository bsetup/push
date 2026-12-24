package config

import (
	"fmt"
	"net"
)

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
	if n := c.Limits.MaxConnectionsPerAddr; n > 0 && len(c.Security.TrustedProxies) == 0 {
		add("limits.max_connections_per_addr = %d при пустом security.trusted_proxies: за обратным прокси все клиенты "+
			"приходят с его адреса, и предел адреса становится пределом всего портала — впишите адрес прокси в "+
			"security.trusted_proxies; на прямом слушателе без прокси предупреждение можно не учитывать (ADR-0056)", n)
	}
	c.trustEveryForwardedFor(add)
	if c.Observability.PprofEnabled && c.Observability.Address == "" {
		add("observability.pprof_enabled = true при пустом observability.address: профилировщик не поднимется: " +
			"служебный слушатель не задан")
	}
	if c.Tenants.Source == TenantSourceSQL && len(c.TenantList) > 0 {
		main := ""
		if file := c.TenantList[0].Origin(); file != "" {
			main = " " + file
		}
		add("tenants.source = \"sql\": [[tenant]] основного файла%s не действуют — арендаторы берутся только из "+
			"таблицы; файл и таблица вместе — tenants.source = \"both\"", main)
	}
	c.shortSigningKeys(add)
	c.unreachableTenants(add)
	c.exposureWarnings(add)
	if c.Security.TestKey != "" {
		add("security.test_key задан: им подписываются каналы всех арендаторов — в бою оставьте его пустым (ADR-0028)")
		for _, t := range c.TenantList {
			if c.Security.TestKey == t.Key {
				add("%s: ключ совпадает с security.test_key: диагностический трафик неотличим от боевого", tenantRef(t))
			}
		}
	}
	return w
}

func (c Config) shortSigningKeys(add reporter) {
	advice := fmt.Sprintf(
		"подпись коротким ключом подбирается быстрее — задайте на портале случайный ключ не короче %d байт "+
			"(ADR-0060)",
		MinKeyBytes,
	)
	if c.Tenants.Source == TenantSourceSQL {
		return
	}
	for _, t := range c.TenantList {
		if IsShortSigningKey(t.Key) {
			add("%s: ключ короче %d байт: %s", tenantRef(t), MinKeyBytes, advice)
		}
	}
}

func (c Config) unreachableTenants(add reporter) {
	if c.Tenants.Source == TenantSourceSQL {
		return
	}
	for _, w := range ReachWarnings(c.Server.CloudMode, c.TenantList) {
		t := c.TenantList[w.Index]
		add("%s %s — %s", tenantRef(t), w.Issue.Summary(), w.Issue.Advice(t.ID))
	}
}

// Широкая доверенная сеть — решение эксплуатанта, а не ошибка конфигурации.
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

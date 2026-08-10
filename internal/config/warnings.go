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
	if (c.Server.Mode == ModeStandalone || c.Server.Mode == ModeSingle) && c.Bus.Name == DriverRedis {
		add("режим %s с bus.driver = \"redis\": внешняя шина не даёт выигрыша при одном процессе", c.Server.Mode)
	}
	if !c.Limits.RateLimitEnabled && (c.Limits.RateLimitPubRPS > 0 || c.Limits.RateLimitSubRPS > 0) {
		add("пороги частоты заданы, но limits.rate_limit_enabled = false — значения игнорируются")
	}
	if c.Security.TestKey != "" {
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

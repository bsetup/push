package config

import (
	"fmt"
	"reflect"
)

// Наследование после окружения учитывает BSPUSH_LIMITS_* (FR-44).

var processWideLimits = []struct{ key, why string }{
	{"channel_ttl", ttlPerProcess},
	{"online_ttl", ttlPerProcess},
	{"online_delta", ttlPerProcess},
	{"max_connections", connectionsPerProcess},
	{"max_connections_per_addr", connectionsPerProcess},
}

const (
	ttlPerProcess = "срок задаётся только общей секцией [limits] — драйверы хранилища и присутствия " +
		"читают его один на процесс, и поарендное значение не действовало бы"
	connectionsPerProcess = "предел соединений задаётся только общей секцией [limits] — места считаются " +
		"на процесс и на адрес клиента, а не на арендатора, и поарендное значение не действовало бы (ADR-0056)"
)

// own[i] — ключи лимитов i-го арендатора в порядке разбора файла.
func inheritTenantLimits(cfg *Config, own []map[string]bool, getenv func(string) (string, bool)) ([]string, error) {
	var problems []string
	for i := range cfg.TenantList {
		t := &cfg.TenantList[i]
		named := map[string]bool{}
		if i < len(own) {
			for key := range own[i] {
				named[key] = true
			}
		}
		t.Limits = overlayLimits(cfg.Limits, t.Limits, named)

		for _, b := range tenantLimitBindings(t) {
			v, ok := getenv(b.name)
			if !ok {
				continue
			}
			if err := b.set(v); err != nil {
				return nil, fmt.Errorf("%s: %w", b.name, err)
			}
			named[b.key] = true
		}

		t.ownLimits = named
		problems = append(problems, inheritanceProblems(cfg.Limits, *t)...)
	}
	return problems, nil
}

// При перечитывании лимиты пересобираются от действующей конфигурации.
func inheritanceProblems(general Limits, t Tenant) []string {
	var problems []string
	ref := tenantRef(t)
	for _, w := range processWideLimits {
		if t.ownLimits[w.key] {
			problems = append(problems, fmt.Sprintf("%s: limits.%s: %s", ref, w.key, w.why))
		}
	}
	if t.ownLimits["message_ttl"] && t.Limits.MessageTTL > general.MessageTTL {
		problems = append(problems, fmt.Sprintf(
			"%s: limits.message_ttl = %s больше общего limits.message_ttl = %s: арендатор может только понизить "+
				"срок истории — хранилище держит её не дольше общего срока, и больший не действовал бы", ref,
			t.Limits.MessageTTL, general.MessageTTL))
	}
	if t.ownLimits["rate_limit_enabled"] && !t.Limits.RateLimitEnabled && general.RateLimitEnabled {
		problems = append(problems, fmt.Sprintf(
			"%s: limits.rate_limit_enabled = false при общем limits.rate_limit_enabled = true не действует: "+
				"выключить ограничитель одному арендатору нельзя, снять с него ограничение можно порогами "+
				"rate_limit_*_rps и rate_limit_*_burst", ref))
	}
	return problems
}

// TOML-теги связывают имена заданных ключей с полями Limits.
func overlayLimits(base, own Limits, named map[string]bool) Limits {
	dst := reflect.ValueOf(&base).Elem()
	src := reflect.ValueOf(own)
	for i := range dst.NumField() {
		if named[dst.Type().Field(i).Tag.Get("toml")] {
			dst.Field(i).Set(src.Field(i))
		}
	}
	return base
}

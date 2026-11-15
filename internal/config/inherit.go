package config

import (
	"fmt"
	"reflect"
)

// Наследование поарендных лимитов (FR-44). Арендатор получает итоговые общие
// [limits] — уже после переменных окружения — и поверх них свои ключи из
// файла и из BSPUSH_TENANT_<ID>_LIMITS_* (ADR-0066). Наследование от значений
// файла не донесло бы BSPUSH_LIMITS_* до арендатора вовсе.

// processWideLimits — ключи [limits], у которых значение одно на процесс, и
// почему: сроки читают драйверы хранилища и присутствия и цикл публикации
// записи процесса, места соединений считает транспорт процесса (ADR-0056) —
// не ядро по арендатору. Поарендное значение принималось бы и не
// действовало, поэтому оно отвергается.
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

// inheritTenantLimits собирает лимиты каждого арендатора и возвращает
// нарушения правил наследования для валидатора. Ошибка — неразбираемое
// значение переменной окружения: молча подставленный ноль означал бы,
// например, нулевой предел тела. own[i] — ключи лимитов, названные в файле
// i-м арендатором: порядок own — порядок разбора файла, а наружу, в
// переменные и сообщения, номер не выходит.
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

// inheritanceProblems — нарушения правил наследования у арендатора t, чьи
// лимиты уже собраны поверх общих general. Отдельно от сборки потому, что
// перечитывание конфигурации пересаживает арендаторов на общие лимиты
// работающего процесса и проверяет их заново (WithTenantsOf).
func inheritanceProblems(general Limits, t Tenant) []string {
	var problems []string
	ref := tenantRef(t)
	for _, w := range processWideLimits {
		if t.ownLimits[w.key] {
			problems = append(problems, fmt.Sprintf("%s: limits.%s: %s", ref, w.key, w.why))
		}
	}
	if t.ownLimits["message_ttl"] && t.Limits.MessageTTL > general.MessageTTL {
		// Ядро обрезает expiry по сроку арендатора, а хранилище держит
		// историю не дольше общего: больший срок действовал бы у живого
		// подписчика и не действовал бы у докачки (FR-29).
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

// overlayLimits возвращает общие лимиты, в которых ключи, названные
// арендатором, заменены его значениями. Ключ узнаётся по тегу toml поля: тот
// же, что пишется в файле и в имени переменной окружения.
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

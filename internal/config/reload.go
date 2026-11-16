package config

import (
	"fmt"
	"reflect"
	"slices"
)

// Перечитывание конфигурации работающим процессом (FR-57, ADR-0070). Процесс
// применяет из свежей конфигурации только арендаторов: слушатели, драйверы,
// реестр соединений и общие лимиты собраны один раз при старте, и замена
// любого из них — перезапуск. Поэтому свежие арендаторы пересаживаются на
// настройки работающего процесса (WithTenantsOf), а о разделах, изменённых вне
// арендаторов, процесс предупреждает (RestartRequired).

// WithTenantsOf возвращает действующую конфигурацию c с арендаторами свежей
// fresh. Лимиты арендатора заново наследуются от действующих [limits] с теми же
// собственными ключами — из файла и из окружения, — и арендаторы проходят
// проверки валидатора против действующих настроек: max_payload против
// действующего server.max_buffer_bytes, message_ttl против действующего общего.
// Свежая конфигурация, поднявшая общий предел, могла пропустить арендатора,
// которого работающий процесс с прежним пределом не примет.
//
// Источник арендаторов (tenants.source) меняется только перезапуском: при
// другом источнике свежий список собран по другим правилам — при "sql" в нём
// нет арендаторов файлов tenants.d, — и применённый он отнял бы у процесса
// действующие порталы.
func (c Config) WithTenantsOf(fresh Config) (Config, error) {
	if fresh.Tenants.Source != c.Tenants.Source {
		return Config{}, fmt.Errorf("tenants.source = %q вместо действующего %q: источник арендаторов меняется "+
			"только перезапуском, арендаторы не применены", fresh.Tenants.Source, c.Tenants.Source)
	}
	next := c
	next.TenantList = make([]Tenant, len(fresh.TenantList))
	var problems []string
	for i, t := range fresh.TenantList {
		// Хосты копируются: срез остаётся у свежей конфигурации, а
		// пересаженный арендатор уходит в реестр работающего процесса.
		t.Hosts = slices.Clone(t.Hosts)
		t.Limits = overlayLimits(c.Limits, t.Limits, t.ownLimits)
		problems = append(problems, inheritanceProblems(c.Limits, t)...)
		next.TenantList[i] = t
	}
	if err := next.validateTenants(problems); err != nil {
		return Config{}, fmt.Errorf("арендаторы проверены против настроек работающего процесса — общие настройки "+
			"меняет только перезапуск: %w", err)
	}
	return next, nil
}

// validateTenants — проверки валидатора, которые зависят от арендаторов:
// идентификаторы и их префиксы против путей работающего процесса, ключи,
// хосты и clientId, правила режима публикации, имена переменных окружения,
// лимиты арендатора и его max_payload против буфера писателя. Остальные правила
// действующая конфигурация прошла при старте, а файлы, которые читают они
// (сертификаты TLS), к арендаторам отношения не имеют.
func (c Config) validateTenants(problems []string) error {
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	c.checkTenants(add)
	c.checkUnimplemented(add)
	c.checkTenantEnv(add)
	c.checkWriterBuffer(add)
	c.checkLimits(add)
	return refusal(problems)
}

// RestartRequired называет разделы, в которых свежая конфигурация fresh
// отличается от действующей running вне арендаторов: их перечитывание не
// применяет, и новое значение вступит в силу только после перезапуска.
// Изменения файлами и переменными BSPUSH_ здесь неотличимы — сравниваются
// итоговые значения. Не сравниваются арендаторы ([[tenant]]), шаблоны include и
// tenants.include и список прочитанных файлов: арендаторов перечитывание
// применяет, а шаблоны и файлы говорят лишь, откуда пришли значения.
//
// Разделы перебираются по полям Config, а не списком: раздел, добавленный в
// схему, иначе выпадал бы из сравнения молча, и его правка выглядела бы
// применённой.
func RestartRequired(running, fresh Config) []string {
	running.Tenants.Include, fresh.Tenants.Include = nil, nil
	a, b := reflect.ValueOf(running), reflect.ValueOf(fresh)
	var changed []string
	for i := range a.NumField() {
		field := a.Type().Field(i)
		name := field.Tag.Get("toml")
		if !field.IsExported() || name == "include" || name == "tenant" {
			continue
		}
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			changed = append(changed, name)
		}
	}
	return changed
}

package config

import (
	"fmt"
	"reflect"
	"slices"
)

// Свежие арендаторы проверяются по действующим пределам процесса (ADR-0070).
func (c Config) WithTenantsOf(fresh Config) (Config, error) {
	if fresh.Tenants.Source != c.Tenants.Source {
		return Config{}, fmt.Errorf("tenants.source = %q вместо действующего %q: источник арендаторов меняется "+
			"только перезапуском, арендаторы не применены", fresh.Tenants.Source, c.Tenants.Source)
	}
	next := c
	next.TenantList = make([]Tenant, len(fresh.TenantList))
	var problems []string
	for i, t := range fresh.TenantList {
		// Новый реестр не должен разделять срез хостов со свежей конфигурацией.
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

func (c Config) validateTenants(problems []string) error {
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	c.checkTenants(add)
	c.checkTenantEnv(add)
	c.checkWriterBuffer(add)
	c.checkLimits(add)
	return refusal(problems)
}

// Перебор полей Config не позволяет новому разделу выпасть из сравнения.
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

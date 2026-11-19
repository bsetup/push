package config

import "strings"

// Адресация арендатора окружением (ADR-0066). Переменная находит арендатора
// по id, а не по месту в файле: порядковый номер сдвигается, когда
// арендатора добавляют или убирают, и ключ одного портала молча доставался
// бы другому. Окружение арендаторов не создаёт, а только переопределяет
// объявленных в файле. id окружением не переопределяется: по нему переменная
// арендатора и находит.

// envIDReplacer заменяет знаки id, которых в имени переменной не бывает.
var envIDReplacer = strings.NewReplacer(".", "_", "-", "_")

// envID — id в имени переменной арендатора: «.» и «-» заменены на «_»;
// верхний регистр, как всему имени, даёт envName.
func envID(id string) string { return envIDReplacer.Replace(id) }

// tenantEnvName — имя переменной поля арендатора: BSPUSH_TENANT_<ID>_<ПУТЬ>.
func tenantEnvName(id string, path ...string) string {
	return envName(append([]string{"tenant", envID(id)}, path...)...)
}

// envAddressable отвечает, адресует ли окружение арендатора. Арендатора без
// id или с негодным id отвергает валидатор, и имя переменной из такого id —
// BSPUSH_TENANT__KEY — ни действовать, ни служить подсказкой не может.
func envAddressable(id string) bool { return CheckTenantID(id) == nil }

// tenantBindings — переменные полей арендатора, кроме лимитов: лимиты
// собирает наследование после общих [limits] (inherit.go). Поле,
// переопределяемое окружением, добавляется сюда одной строкой — и с ней
// попадает в проверку совпадений имён и в список известных переменных.
func tenantBindings(t *Tenant) []binding {
	if !envAddressable(t.ID) {
		return nil
	}
	at := func(field string, set func(string) error) binding {
		return binding{tenantEnvName(t.ID, field), set}
	}
	return []binding{
		at("name", str(&t.Name)),
		at("key", str(&t.Key)),
		at("key_file", str(&t.KeyFile)),
		at("algo", str(&t.Algo)),
		at("hosts", list(&t.Hosts)),
		at("client_id", str(&t.ClientID)),
		at("enabled", boolean(&t.Enabled)),
		at("publish_auth", str(&t.PublishAuth)),
		at("publish_secret", str(&t.PublishSecret)),
		at("publish_secret_file", str(&t.PublishSecretFile)),
	}
}

// tenantLimitBindings — переменные лимитов арендатора
// BSPUSH_TENANT_<ID>_LIMITS_*: набор ключей тот же, что у [limits] (FR-44).
func tenantLimitBindings(t *Tenant) []limitBinding {
	if !envAddressable(t.ID) {
		return nil
	}
	return limitBindings(&t.Limits, "tenant", envID(t.ID), "limits")
}

// tenantEnvNames — имена всех переменных арендатора.
func tenantEnvNames(t *Tenant) []string {
	var names []string
	for _, b := range tenantBindings(t) {
		names = append(names, b.name)
	}
	for _, b := range tenantLimitBindings(t) {
		names = append(names, b.name)
	}
	return names
}

// checkTenantEnv отвергает арендаторов, у которых совпало имя хотя бы одной
// переменной: такая переменная задала бы значение обоим, и ключ одного
// портала молча стал бы ключом другого. Совпадают id, различимые только
// регистром, «.», «-» и «_» (portal-a и portal_a), и id, один из которых
// продолжает другой именем поля (x и x_limits_rate_limit дают
// BSPUSH_TENANT_X_LIMITS_RATE_LIMIT_ENABLED). Пара называется один раз:
// переменной ключа подписи, если совпала и она (это самая дорогая ошибка),
// иначе первым совпавшим именем. Одинаковые id — свой отказ (checkTenants).
func (c Config) checkTenantEnv(add reporter) {
	type clash struct {
		first, second int
		name          string
	}
	var clashes []clash
	owner := map[string]int{}
	found := map[[2]int]int{} // пара арендаторов → её место в clashes
	for i := range c.TenantList {
		key := tenantEnvName(c.TenantList[i].ID, "key")
		for _, name := range tenantEnvNames(&c.TenantList[i]) {
			j, taken := owner[name]
			if !taken {
				owner[name] = i
				continue
			}
			if c.TenantList[j].ID == c.TenantList[i].ID {
				continue
			}
			pair := [2]int{j, i}
			if at, seen := found[pair]; seen {
				if name == key {
					clashes[at].name = name
				}
				continue
			}
			found[pair] = len(clashes)
			clashes = append(clashes, clash{j, i, name})
		}
	}
	for _, cl := range clashes {
		add("%s и %s дают одно имя переменной окружения %s: переменная задала бы значение обоим — "+
			"выберите id, при которых имена переменных не совпадают (ADR-0066)",
			tenantRef(c.TenantList[cl.first]), tenantRef(c.TenantList[cl.second]), cl.name)
	}
}

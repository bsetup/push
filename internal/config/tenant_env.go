package config

import "strings"

// Индекс арендатора меняется при добавлении или удалении соседа (ADR-0066).

var envIDReplacer = strings.NewReplacer(".", "_", "-", "_")

func envID(id string) string { return envIDReplacer.Replace(id) }

func tenantEnvName(id string, path ...string) string {
	return envName(append([]string{"tenant", envID(id)}, path...)...)
}

func envAddressable(id string) bool { return CheckTenantID(id) == nil }

// Лимиты собираются после общих [limits] при наследовании.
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

func tenantLimitBindings(t *Tenant) []limitBinding {
	if !envAddressable(t.ID) {
		return nil
	}
	return limitBindings(&t.Limits, "tenant", envID(t.ID), "limits")
}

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

func (c Config) checkTenantEnv(add reporter) {
	type clash struct {
		first, second int
		name          string
	}
	var clashes []clash
	owner := map[string]int{}
	found := map[[2]int]int{}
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

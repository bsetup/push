package tenant

import (
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// hostRow — строка таблицы арендаторов с hosts и ключом полной длины.
func hostRow(id, hosts string) []driver.Value {
	return []driver.Value{id, "", regKey, "", hosts, "", true, network, ""}
}

// basicRow — включённый basic-арендатор таблицы с hosts и секретом.
func basicRow(id, hosts, secret string) []driver.Value {
	return []driver.Value{id, "", regKey, "", hosts, "", true, config.PublishAuthBasic, secret}
}

// Сообщения записей о достижимости (FR-64) — как их ищет эксплуатант.
var (
	msgPrefixOnly       = "арендатор " + config.ReachPrefixOnly.Summary()
	msgNoBrowser        = "арендатор " + config.ReachNoBrowser.Summary()
	msgOpenToNeighbours = "арендатор " + config.ReachOpenToNeighbours.Summary()
)

// Союз источников видит только реестр: default конфигурации без hosts в
// файле один, и валидатор молчит, а таблица добавляет второй портал — и
// каждая подписка браузера к default без префикса пути получает 4025.
// Реестр предупреждает об этом при загрузке: один раз, пока причина
// держится, а не на каждое перечитывание таблицы; ставший единственным
// забывается и, снова потеряв единственность, предупреждает заново.
func TestRegistryWarnsAboutTenantUnreachableInUnionOfSources(t *testing.T) {
	ctx := t.Context()
	table := &fakeTable{}
	table.set(hostRow("portal-b", "b.example"))
	var rec recorder
	r := NewRegistry(Default{Algo: "sha1", Logger: rec.logger()},
		NewConfigSource([]config.Tenant{{ID: "default", Key: regKey, Enabled: true, PublishAuth: network}}),
		NewSQLSource(table.open(t), config.Limits{}, rec.logger()))
	reload := func() int {
		t.Helper()
		require.NoErrorf(t, r.Reload(ctx), "союз корректен, недостижимый арендатор — не отказ")
		return len(rec.records(t))
	}

	require.Equalf(t, 1, reload(), "конфигурация и таблица вместе — одно предупреждение: %v", rec.records(t))
	record := rec.records(t)[0]
	assert.Equalf(t, "WARN", record["level"], "недостижимый арендатор — предупреждение: %v", record)
	assert.Equalf(t, msgPrefixOnly, record["msg"], "запись называет причину: %v", record)
	assert.Equalf(t, "default", record["tenant"], "запись называет арендатора: %v", record)
	assert.Containsf(t, record["msg"], "4025", "запись называет код, который получат запросы: %v", record)
	assert.Containsf(t, record["reason"], "/default/", "совет называет префикс арендатора: %v", record)
	assert.NotContainsf(t, rec.buf.String(), regKey, "ключа в записи нет (NFR-22)")
	_, err := r.Resolve(ctx, Selector{Host: "default.example"})
	require.ErrorIsf(t, err, ErrTenantRequired, "предупреждение не ложное: запрос к default получает 4025")
	found, err := r.Resolve(ctx, Selector{Prefix: "default"})
	require.NoErrorf(t, err, "префиксом пути default находится")
	assert.Equalf(t, "default", found.ID, "префикс называет default")

	for range 3 {
		require.Equalf(t, 1, reload(), "перечитывание таблицы предупреждение не повторяет")
	}
	table.set()
	assert.Equalf(t, 1, reload(), "default снова единственный — предупреждать не о чем")
	table.set(hostRow("portal-b", "b.example"))
	assert.Equalf(t, 2, reload(), "второй портал вернулся — default снова недостижим, и предупреждение тоже")
}

// Память предупреждений — по арендатору и причине: новая причина у того же
// арендатора — новая запись, а уже названная повторно не пишется. default без
// hosts предупреждён; таблица переводит соседа на basic — и default, network,
// становится открыт соседям: это другая причина, и о ней запись есть.
func TestRegistryRemembersWarningsByTenantAndReason(t *testing.T) {
	ctx := t.Context()
	table := &fakeTable{}
	table.set(hostRow("portal-b", "b.example"))
	var rec recorder
	r := NewRegistry(Default{Algo: "sha1", Logger: rec.logger()},
		NewConfigSource([]config.Tenant{{ID: "default", Key: regKey, Enabled: true, PublishAuth: network}}),
		NewSQLSource(table.open(t), config.Limits{}, rec.logger()))
	messages := func() []any {
		t.Helper()
		require.NoErrorf(t, r.Reload(ctx), "союз корректен")
		var got []any
		for _, record := range rec.records(t) {
			got = append(got, record["msg"])
		}
		return got
	}

	require.Equalf(t, []any{msgPrefixOnly}, messages(), "default без hosts")
	table.set(basicRow("portal-b", "b.example", secretA))
	assert.Equalf(t, []any{msgPrefixOnly, msgOpenToNeighbours}, messages(),
		"сосед стал basic: у default новая причина — новая запись, прежняя не повторяется")
	record := rec.records(t)[1]
	assert.Equalf(t, "default", record["tenant"], "запись называет network-арендатора: %v", record)
	assert.Containsf(t, record["reason"], "publish_auth = \"basic\"", "совет называет способ: %v", record)
	assert.NotContainsf(t, rec.buf.String(), secretA, "секрета публикации в записи нет (NFR-22)")
	assert.Equalf(t, []any{msgPrefixOnly, msgOpenToNeighbours}, messages(), "причины прежние — записей нет")
}

// id не из латинских букв префиксом пути не служит: такой арендатор таблицы
// без hosts недостижим для браузера вовсе, и совет о префиксе увёл бы не туда.
func TestRegistryWarnsAboutNonLatinTenantWithoutHosts(t *testing.T) {
	table := &fakeTable{}
	table.set(hostRow("portal-b", "b.example"), hostRow("портал", ""))
	var rec recorder
	r := NewRegistry(
		Default{Algo: "sha1", Logger: rec.logger()},
		NewSQLSource(table.open(t), config.Limits{}, rec.logger()),
	)

	require.NoErrorf(t, r.Reload(t.Context()), "не-латинский id в обычном режиме допустим")

	records := rec.records(t)
	require.Lenf(t, records, 1, "одна запись — о портале без hosts: %v", records)
	assert.Equalf(t, msgNoBrowser, records[0]["msg"], "запись о недостижимом для браузера: %v", records[0])
	assert.Equalf(t, "портал", records[0]["tenant"], "запись называет арендатора: %v", records[0])
}

// Единственному арендатору достаётся любой запрос, отключённый не
// обслуживается вовсе, у арендатора с hosts браузер находит его по Host, а
// облачного всегда находят clientId и префикс — ни о ком из них реестр не
// предупреждает.
func TestRegistryDoesNotWarnAboutReachableOrDisabledTenants(t *testing.T) {
	cases := map[string]struct {
		cloud   bool
		tenants []config.Tenant
	}{
		"единственный без hosts": {tenants: []config.Tenant{{ID: "default", Key: regKey, Enabled: true}}},
		"отключённый без hosts": {tenants: []config.Tenant{
			{ID: "on", Key: regKey, Hosts: []string{"on.example"}, Enabled: true, PublishAuth: network},
			{ID: "off", Key: regKey, Enabled: false, PublishAuth: network},
		}},
		"оба с hosts": {tenants: []config.Tenant{
			{ID: "a", Key: regKey, Hosts: []string{"a.example"}, ClientID: "a", Enabled: true, PublishAuth: network},
			{ID: "b", Key: regKey, Hosts: []string{"b.example"}, Enabled: true, PublishAuth: network},
		}},
		"облачные без hosts": {cloud: true, tenants: []config.Tenant{
			{ID: "a", Key: regKey + "-a", ClientID: "6f1ed002ab5595859014ebf0951522d9", Enabled: true},
			{ID: "b", Key: regKey + "-b", ClientID: "0b4e7a0e5fe84ad35fb5f95b9ceeac79", Enabled: true},
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var rec recorder
			r := NewRegistry(Default{CloudMode: c.cloud, Algo: "sha1", Logger: rec.logger()}, NewConfigSource(c.tenants))

			require.NoErrorf(t, r.Reload(t.Context()), "%s: союз корректен", name)

			assert.Emptyf(t, strings.TrimSpace(rec.buf.String()), "%s: предупреждать не о чем", name)
		})
	}
}

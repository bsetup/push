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

// Союз источников видит только реестр: default конфигурации без hosts в
// файле один, и валидатор молчит, а таблица добавляет второй портал — и
// каждый запрос к default получает 4025. Реестр предупреждает об этом при
// загрузке: один раз, пока арендатор недостижим, а не на каждое
// перечитывание таблицы; ставший единственным забывается и, снова потеряв
// единственность, предупреждает заново.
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
	assert.Equalf(t, "default", record["tenant"], "запись называет арендатора: %v", record)
	assert.Containsf(t, record["msg"], "4025", "запись называет код, который получат запросы: %v", record)
	assert.NotContainsf(t, rec.buf.String(), regKey, "ключа в записи нет (NFR-22)")
	_, err := r.Resolve(ctx, Selector{Host: "default.example"})
	require.ErrorIsf(t, err, ErrTenantRequired, "предупреждение не ложное: запрос к default получает 4025")

	for range 3 {
		require.Equalf(t, 1, reload(), "перечитывание таблицы предупреждение не повторяет")
	}
	table.set()
	assert.Equalf(t, 1, reload(), "default снова единственный — предупреждать не о чем")
	table.set(hostRow("portal-b", "b.example"))
	assert.Equalf(t, 2, reload(), "второй портал вернулся — default снова недостижим, и предупреждение тоже")
}

// Единственному арендатору достаётся любой запрос, отключённый не
// обслуживается вовсе, а clientId находит арендатора и без hosts — ни о ком
// из них реестр не предупреждает.
func TestRegistryDoesNotWarnAboutReachableOrDisabledTenants(t *testing.T) {
	cases := map[string][]config.Tenant{
		"единственный без hosts": {{ID: "default", Key: regKey, Enabled: true}},
		"отключённый без hosts": {
			{ID: "on", Key: regKey, Hosts: []string{"on.example"}, Enabled: true, PublishAuth: network},
			{ID: "off", Key: regKey, Enabled: false, PublishAuth: network},
		},
		"только client_id": {
			{ID: "a", Key: regKey, ClientID: "a", Enabled: true, PublishAuth: network},
			{ID: "b", Key: regKey, Hosts: []string{"b.example"}, Enabled: true, PublishAuth: network},
		},
	}
	for name, tenants := range cases {
		t.Run(name, func(t *testing.T) {
			var rec recorder
			r := NewRegistry(Default{Algo: "sha1", Logger: rec.logger()}, NewConfigSource(tenants))

			require.NoErrorf(t, r.Reload(t.Context()), "%s: союз корректен", name)

			assert.Emptyf(t, strings.TrimSpace(rec.buf.String()), "%s: предупреждать не о чем", name)
		})
	}
}

package config

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Итоговый набор (FR-49) — то, откуда процесс будет читать и куда писать.
// Драйвер, не пользующийся строкой подключения, отдаёт её пустой: адрес,
// оставшийся в файле без драйвера, которому он нужен, иначе читался бы как
// действующий.
func TestResolvedSourcesDropUnusedDSN(t *testing.T) {
	cfg := Config{
		Server:   Server{Mode: ModeStandalone},
		Store:    Driver{Name: DriverMemory, DSN: "/var/lib/старое.db"},
		Bus:      Bus{Driver: Driver{Name: DriverLocal}},
		Presence: Driver{Name: DriverMemory},
		Tenants:  Tenants{Source: TenantSourceConfig, DSN: "bs:s3cr3t@tcp(db:3306)/push"},
	}

	sources := cfg.ResolvedSources()

	require.Lenf(t, sources, 4, "итоговый набор — три порта и источник арендаторов: %+v", sources)
	assert.Emptyf(t, sources[0].DSN, "memory-хранилище строкой подключения не пользуется: %+v", sources[0])
	assert.Emptyf(t, sources[3].DSN, "source = config означает, что база арендаторов не открывается: %+v", sources[3])
}

// Адрес действующего драйвера печатается, но без пароля (NFR-22).
func TestResolvedSourcesRedactDSN(t *testing.T) {
	cfg := Config{
		Server:   Server{Mode: ModeCluster},
		Store:    Driver{Name: DriverRedis, DSN: "redis://bs:s3cr3t@10.0.0.1:6379/0"},
		Bus:      Bus{Driver: Driver{Name: DriverRedis, DSN: "redis://bs:s3cr3t@10.0.0.1:6379/0"}},
		Presence: Driver{Name: DriverSQL, DSN: "bs:s3cr3t@tcp(db:3306)/push"},
		Tenants:  Tenants{Source: TenantSourceBoth, DSN: "bs:s3cr3t@tcp(db:3306)/push"},
	}

	sources := cfg.ResolvedSources()

	for _, s := range sources {
		assert.NotEmptyf(t, s.DSN, "у источника %q адрес обязан печататься: %+v", s.Label, s)
		assert.NotContainsf(t, s.DSN, "s3cr3t", "пароль обязан быть скрыт у источника %q: %+v", s.Label, s)
	}
}

// Срок хранения потока печатается у шины redis, которая его держит: у шины
// local и у других портов его нет, и строка с ним читалась бы как действующая
// (ADR-0080).
func TestResolvedSourcesShowRetentionOfRedisBusOnly(t *testing.T) {
	const dsn = "redis://10.0.0.1:6379/0"
	cfg := Config{
		Store:    Driver{Name: DriverRedis, DSN: dsn},
		Bus:      Bus{Driver: Driver{Name: DriverRedis, DSN: dsn}, Retention: Duration(10 * time.Minute)},
		Presence: Driver{Name: DriverRedis, DSN: dsn},
		Tenants:  Tenants{Source: TenantSourceConfig},
	}
	local := cfg
	local.Bus.Name = DriverLocal

	redisBus, localBus := cfg.ResolvedSources(), local.ResolvedSources()

	assert.Equalf(t, Duration(10*time.Minute), redisBus[1].Retention,
		"у шины redis срок хранения печатается: %+v", redisBus[1])
	for _, s := range []ResolvedSource{redisBus[0], redisBus[2], redisBus[3], localBus[1]} {
		assert.Zerof(t, s.Retention, "у источника %s = %s срока хранения потока нет: %+v", s.Label, s.Name, s)
	}
}

// Порядок и подписи фиксированы: вывод config читают глазами, и переставленные
// строки означали бы, что его нельзя сравнить с выводом соседнего узла.
func TestResolvedSourcesKeepOrder(t *testing.T) {
	cfg := Config{
		Store:    Driver{Name: DriverSQLite, DSN: "/var/lib/push.db"},
		Bus:      Bus{Driver: Driver{Name: DriverLocal}},
		Presence: Driver{Name: DriverMemory},
		Tenants:  Tenants{Source: TenantSourceConfig},
	}

	sources := cfg.ResolvedSources()

	labels := make([]string, 0, len(sources))
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		labels = append(labels, s.Label)
		names = append(names, s.Name)
	}
	assert.Equalf(t, []string{"store", "bus", "presence", "арендаторы"}, labels, "подписи источников")
	assert.Equalf(t, []string{DriverSQLite, DriverLocal, DriverMemory, TenantSourceConfig}, names, "имена источников")
}

// Арендатор в выводе config (FR-49) называет итоговый способ защиты
// публикации (у единственного арендатора без поля это network) и путь файла
// секрета, но не сам секрет: в типе его нет (NFR-22). В облачном режиме
// способа у арендатора нет: публикацию проверяет подпись (ADR-0076).
func TestResolvedTenantsNamePublishAuthWithoutSecret(t *testing.T) {
	sole := Config{Tenants: Tenants{Source: TenantSourceConfig}, TenantList: []Tenant{{ID: "default", Enabled: true}}}
	assert.Equalf(t, PublishAuthNetwork, sole.ResolvedTenants()[0].PublishAuth,
		"единственный арендатор без поля — network")

	pair := Config{Tenants: Tenants{Source: TenantSourceConfig}, TenantList: []Tenant{
		{ID: "a", PublishAuth: PublishAuthNetwork, Enabled: true},
		{ID: "b", PublishAuth: PublishAuthBasic, PublishSecret: secretB, PublishSecretFile: "/run/secrets/b", Enabled: true},
	}}
	resolved := pair.ResolvedTenants()
	require.Lenf(t, resolved, 2, "оба арендатора: %+v", resolved)
	assert.Equalf(t, PublishAuthNetwork, resolved[0].PublishAuth, "способ арендатора a")
	assert.Equalf(t, PublishAuthBasic, resolved[1].PublishAuth, "способ арендатора b")
	assert.Equalf(t, "/run/secrets/b", resolved[1].PublishSecretFile, "путь файла секрета арендатора b")
	assert.NotContainsf(t, fmt.Sprintf("%+v", resolved), secretB, "секрета публикации в выводе нет: %+v", resolved)

	shared := Config{Server: Server{CloudMode: true}, Tenants: Tenants{Source: TenantSourceConfig},
		TenantList: []Tenant{{ID: "a", ClientID: cloudClientA, Enabled: true}}}
	assert.Emptyf(t, shared.ResolvedTenants()[0].PublishAuth, "в облачном режиме способа у арендатора нет")
}

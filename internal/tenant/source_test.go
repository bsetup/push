package tenant

import (
	"testing"
	"time"

	"bsetup-push/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Источник-конфиг переносит арендаторов из разобранного [[tenant]] дословно:
// ключ становится Secret, остальные поля — как есть. Наследование лимитов и
// умолчание enabled=true уже выполнены пакетом config при разборе файла —
// источник ничего не досочиняет.
func TestConfigSourceCarriesTenantsVerbatim(t *testing.T) {
	limits := config.Limits{MaxPayload: 42, ChannelTTL: config.Duration(time.Hour)}
	src := NewConfigSource([]config.Tenant{
		{
			ID:       "portal-a",
			Name:     "Портал А",
			Key:      "key-a",
			Algo:     "sha256",
			Hosts:    []string{"a.example.org", "a2.example.org"},
			ClientID: "client-a",
			Enabled:  true,
			Limits:   limits,
		},
		{ID: "portal-b", Key: "key-b", Enabled: false, PublishAuth: config.PublishAuthBasic, PublishSecret: secretA},
	})

	tenants, err := src.Load(t.Context())
	require.NoError(t, err)
	require.Len(t, tenants, 2)

	a := tenants[0]
	assert.Equalf(t, "portal-a", a.ID, "идентификатор переносится как есть")
	assert.Equalf(t, "Портал А", a.Name, "имя переносится как есть")
	assert.Equalf(t, []byte("key-a"), a.Key.Bytes(), "ключ доступен байтами строки конфига")
	assert.Equalf(t, "sha256", a.Algo, "алгоритм переносится как есть")
	assert.Equalf(t, []string{"a.example.org", "a2.example.org"}, a.Hosts, "хосты переносятся как есть")
	assert.Equalf(t, "client-a", a.ClientID, "clientId переносится как есть")
	assert.Truef(t, a.Enabled, "признак включённости переносится как есть")
	assert.Equalf(t, limits, a.Limits, "лимиты переносятся как есть — наследование уже сделал config")

	assert.Emptyf(t, a.PublishAuth, "необъявленный способ остаётся пустым — итоговый проставит реестр")

	b := tenants[1]
	assert.Falsef(t, b.Enabled, "выключенный арендатор остаётся выключенным")
	assert.Emptyf(t, b.Algo, "не заданный алгоритм остаётся пустым — его дорешит реестр")
	assert.Equalf(t, config.PublishAuthBasic, b.PublishAuth, "способ защиты публикации переносится как есть")
	assert.Equalf(t, []byte(secretA), b.PublishSecret.Bytes(), "секрет публикации становится Secret байтами строки")
}

// Источник из БД без подключения обязан отвечать явной ошибкой, а не пустым
// списком: пустота означала бы «арендаторов нет», и при source = "both"
// реестр молча остался бы без порталов таблицы (NFR-13). Рабочая загрузка
// проверяется на живой базе в internal/backend/sqlite — там же, где заводится
// схема таблицы.
func TestSQLSourceWithoutDatabaseFailsLoudly(t *testing.T) {
	tenants, err := NewSQLSource(nil, config.Limits{}, nil).Load(t.Context())
	require.Errorf(t, err, "источник без подключения обязан вернуть ошибку, а не молчаливую пустоту")
	assert.Nilf(t, tenants, "list при ошибке должен быть пустым")
	assert.ErrorContainsf(t, err, "tenants.dsn", "отказ обязан указывать на ключ конфигурации: %v", err)
}

// Перечитывание конфигурации по SIGHUP кладёт источнику свежий список, а
// применяет его следующий Reload реестра (FR-57): до него реестр обслуживает
// прежний снимок, после — новый, без пересборки реестра и его источников.
func TestConfigSourceReplaceIsSeenByNextReload(t *testing.T) {
	src := NewConfigSource([]config.Tenant{
		{ID: "a", Key: "key-a", ClientID: "client-a", Enabled: true, PublishAuth: network},
		{ID: "b", Key: "key-b", ClientID: "client-b", Enabled: true, PublishAuth: network},
	})
	registry := NewRegistry(Default{Algo: "sha1"}, src)
	require.NoErrorf(t, registry.Reload(t.Context()), "первая загрузка обязана проходить")
	src.Replace([]config.Tenant{
		{ID: "a", Key: "key-a", ClientID: "client-a", Enabled: true, PublishAuth: network},
		{ID: "c", Key: "key-c", ClientID: "client-c", Enabled: true, PublishAuth: network},
	})

	require.NoErrorf(t, registry.Reload(t.Context()), "загрузка подменённого списка обязана проходить")

	got, err := registry.Resolve(t.Context(), Selector{ClientID: "client-c"})
	require.NoErrorf(t, err, "арендатор подменённого списка обязан резолвиться после Reload: %v", err)
	assert.Equalf(t, "c", got.ID, "clientId подменённого списка ведёт к его арендатору")
	_, err = registry.Resolve(t.Context(), Selector{ClientID: "client-b"})
	assert.ErrorIsf(t, err, ErrUnknownTenant, "арендатор, которого нет в подменённом списке, обязан стать неизвестным")
}

// Replace копирует список: вызывающий волен менять свой срез и дальше, и
// правка его после подмены не доходит до арендаторов источника — иначе
// перечитывание, правящее свой список, меняло бы действующий набор мимо
// проверки.
func TestConfigSourceReplaceCopiesTheList(t *testing.T) {
	src := NewConfigSource(nil)
	list := []config.Tenant{{ID: "a", Key: "key-a", ClientID: "client-a", Enabled: true}}
	src.Replace(list)
	list[0].ClientID = "client-changed"

	tenants, err := src.Load(t.Context())

	require.NoErrorf(t, err, "загрузка подменённого списка обязана проходить")
	require.Lenf(t, tenants, 1, "в источнике один арендатор")
	assert.Equalf(t, "client-a", tenants[0].ClientID, "правка среза вызывающего после Replace источник не меняет")
}

// Нулевой источник — источник без арендаторов, а не паника: реестр с ним
// отвечает отказом «ни один источник не дал арендатора».
func TestZeroConfigSourceLoadsNoTenants(t *testing.T) {
	var src ConfigSource

	tenants, err := src.Load(t.Context())

	require.NoErrorf(t, err, "нулевой источник загружается без ошибки")
	assert.Emptyf(t, tenants, "у нулевого источника арендаторов нет")
}

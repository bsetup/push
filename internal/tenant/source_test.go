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
		{ID: "portal-b", Key: "key-b", Enabled: false},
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

	b := tenants[1]
	assert.Falsef(t, b.Enabled, "выключенный арендатор остаётся выключенным")
	assert.Emptyf(t, b.Algo, "не заданный алгоритм остаётся пустым — его дорешит реестр")
}

// Источник из БД без подключения обязан отвечать явной ошибкой, а не пустым
// списком: пустота означала бы «арендаторов нет», и реестр молча подставил бы
// неявного default вместо арендаторов портала (NFR-13). Рабочая загрузка
// проверяется на живой базе в internal/backend/sqlite — там же, где заводится
// схема таблицы.
func TestSQLSourceWithoutDatabaseFailsLoudly(t *testing.T) {
	tenants, err := NewSQLSource(nil, config.Limits{}, nil).Load(t.Context())
	require.Errorf(t, err, "источник без подключения обязан вернуть ошибку, а не молчаливую пустоту")
	assert.Nilf(t, tenants, "list при ошибке должен быть пустым")
	assert.ErrorContainsf(t, err, "tenants.dsn", "отказ обязан указывать на ключ конфигурации: %v", err)
}

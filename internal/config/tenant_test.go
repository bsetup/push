package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Поарендные лимиты наследуют общие: арендатор переопределяет только то, что
// назвал явно (FR-44). Отличить «задано нулём» от «не задано» по метаданным
// TOML для массива таблиц нельзя, поэтому наследование обязано работать через
// предзаполнение — и именно это здесь проверяется.
func TestTenantLimitsInheritGlobalOnes(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"

[limits]
max_payload = 2048
max_conn_per_channel = 55
channel_ttl = "12h"

[[tenant]]
id = "a"
key = "k1"
[tenant.limits]
max_conn_per_channel = 7

[[tenant]]
id = "b"
key = "k2"
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)
	require.Len(t, cfg.TenantList, 2)

	a := cfg.TenantList[0]
	assert.Equalf(t, 7, a.Limits.MaxConnPerChannel, "арендатор a переопределил лимит соединений")
	assert.Equalf(t, 2048, a.Limits.MaxPayload, "не названный арендатором лимит наследуется от общего")
	assert.Equalf(t, 12*time.Hour, a.Limits.ChannelTTL.Duration(), "длительность тоже наследуется")

	b := cfg.TenantList[1]
	assert.Equalf(t, 55, b.Limits.MaxConnPerChannel,
		"арендатор без секции limits обязан получить общие лимиты целиком")
	assert.Equalf(t, 2048, b.Limits.MaxPayload, "и остальные общие лимиты тоже")
}

// Ноль, заданный арендатором явно, обязан пережить наследование: иначе
// «выключить лимит для этого портала» стало бы невозможно.
func TestTenantCanOverrideLimitWithZero(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"
[limits]
max_conn_per_channel = 55
[[tenant]]
id = "a"
key = "k"
[tenant.limits]
max_conn_per_channel = 0
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)

	assert.Equalf(t, 0, cfg.TenantList[0].Limits.MaxConnPerChannel,
		"явный ноль арендатора не должен подменяться общим значением")
}

// Арендатор включён по умолчанию; выключить его можно только явно.
func TestTenantEnabledDefaultsToTrue(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"
[[tenant]]
id = "a"
key = "k1"
[[tenant]]
id = "b"
key = "k2"
enabled = false
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)

	assert.Truef(t, cfg.TenantList[0].Enabled, "арендатор без ключа enabled считается включённым")
	assert.Falsef(t, cfg.TenantList[1].Enabled, "явное enabled = false обязано сохраниться")
}

// Общие [limits] не должны утечь из предзаполнения арендаторов: значение
// секции [limits] в файле — это общий лимит, а не «лимит первого арендатора».
func TestGlobalLimitsSurviveTenantSeeding(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"
[limits]
max_payload = 4096
[[tenant]]
id = "a"
key = "k"
[tenant.limits]
max_payload = 1
`
	cfg, _, err := Parse([]byte(src), noEnv)
	require.NoError(t, err)

	assert.Equalf(t, 4096, cfg.Limits.MaxPayload, "общий лимит не должен перезаписываться поарендным")
	assert.Equalf(t, 1, cfg.TenantList[0].Limits.MaxPayload, "поарендный лимит применён")
}

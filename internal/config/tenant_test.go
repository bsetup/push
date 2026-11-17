package config

import (
	"strconv"
	"strings"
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
publish_auth = "network"
[tenant.limits]
max_conn_per_channel = 7

[[tenant]]
id = "b"
key = "k2"
publish_auth = "network"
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

// Ноль, заданный арендатором явно, — ошибка конфигурации, а не «выключить
// лимит для этого портала»: ядро понимает нулевой лимит арендатора как «не
// задан» и подставляет общий (FR-44), так что явный ноль молча не действовал
// бы. Раньше разбор такой ноль принимал.
func TestTenantZeroLimitIsRejected(t *testing.T) {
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
	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "явный ноль лимита арендатора обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "a": limits.max_conn_per_channel = 0`,
		"отказ обязан называть ключ арендатора: %v", err)
}

// Арендатор включён по умолчанию; выключить его можно только явно.
func TestTenantEnabledDefaultsToTrue(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"
[[tenant]]
id = "a"
key = "k1"
publish_auth = "network"
[[tenant]]
id = "b"
key = "k2"
enabled = false
publish_auth = "network"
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

// Хост арендатора сравнивается без учёта регистра — так его разрешает реестр
// (FR-41), — поэтому два арендатора с хостами, различающимися только
// регистром, — та же коллизия, что и с одинаковыми. Раньше её замечал
// только реестр при старте serve, а config называл конфигурацию корректной.
func TestTenantHostsDifferingOnlyByCaseAreRejected(t *testing.T) {
	src := `
[store]
dsn = "x.db"
[[tenant]]
id = "a"
key = "k"
hosts = ["A.example"]
[[tenant]]
id = "b"
key = "k"
hosts = ["a.example"]
`
	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "хосты A.example и a.example — один хост для реестра арендаторов")
}

// Пустая строка в hosts арендатора — не хост: раньше config её пропускал, а
// реестр отвергал при старте.
func TestEmptyTenantHostIsRejected(t *testing.T) {
	src := `
[store]
dsn = "x.db"
[[tenant]]
id = "a"
key = "k"
hosts = [""]
`
	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "пустая запись в hosts обязана отвергаться разбором")
}

// Идентификатор арендатора становится частью ключей Redis, первичных ключей
// таблиц и метки метрик: буквы, цифры, «.», «_» и «-», первым — буква или
// цифра, не длиннее 64 символов. Длиннее 190 каждая запись арендатора на
// MySQL отказывала бы.
func TestTenantIDGrammarAndLength(t *testing.T) {
	src := func(id string) []byte {
		return []byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"" + id + "\"\nkey = \"k\"\n")
	}
	for _, bad := range []string{" a", "a b", "a/b", "a:b", "-a", ".a", strings.Repeat("x", 65), strings.Repeat("я", 191)} {
		_, _, err := Parse(src(bad), noEnv)
		require.Errorf(t, err, "id %q обязан отвергаться", bad)
		assert.Containsf(t, err.Error(), "арендатор "+strconv.Quote(bad)+": ", "отказ обязан называть арендатора: %v", err)
	}
	for _, good := range []string{"a", "portal-a", "portal_b.2", "Портал", strings.Repeat("я", 64)} {
		_, _, err := Parse(src(good), noEnv)
		require.NoErrorf(t, err, "id %q обязан приниматься: %v", good, err)
	}
}

// Ключ подписи из одних пробелов — почти наверняка обрезанная подстановка, а
// CHANGE-ME… — плейсхолдер шаблона: сервер с таким ключом работал бы с
// общеизвестным секретом (ADR-0006). Пробелы по краям настоящего ключа
// не трогаются — подпись на стороне PHP их учитывает.
func TestSigningKeyPlaceholdersAreRejected(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"ключ из пробелов": {
			"[[tenant]]\nid = \"default\"\nkey = \" \\t \"\n",
			`арендатор "default": key: ключ подписи состоит из одних пробелов`,
		},
		"ключ — плейсхолдер": {
			"[[tenant]]\nid = \"default\"\nkey = \"CHANGE-ME\"\n",
			`арендатор "default": key: ключ подписи — плейсхолдер`,
		},
		"плейсхолдер в нижнем регистре": {
			"[[tenant]]\nid = \"default\"\nkey = \"change-me-please\"\n",
			`арендатор "default": key: ключ подписи — плейсхолдер`,
		},
		"ключ арендатора — плейсхолдер": {"[[tenant]]\nid = \"a\"\nkey = \"CHANGE-ME-portal-a\"\n",
			`арендатор "a": key: ключ подписи — плейсхолдер`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n"+c.src), noEnv)

			require.Errorf(t, err, "%s обязан отвергаться", name)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть ключ и причину: %v", err)
		})
	}

	cfg, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"default\"\nkey = \" k \"\n"), noEnv)
	require.NoErrorf(t, err, "ключ с пробелами по краям — всё ещё ключ")
	require.Lenf(t, cfg.TenantList, 1, "арендатор из файла")
	assert.Equalf(t, " k ", cfg.TenantList[0].Key, "байты ключа переносятся как есть")
}

// Хотя бы один арендатор обязан быть включён, когда других источников нет:
// иначе каждый запрос получал бы 4036. Таблица БД может добавить
// включённых, поэтому при source = "both" отказа нет.
func TestAllDisabledTenantsAreRejectedOnlyWithoutDatabase(t *testing.T) {
	tenants := "[[tenant]]\nid = \"a\"\nkey = \"k\"\nenabled = false\npublish_auth = \"network\"\n" +
		"[[tenant]]\nid = \"b\"\nkey = \"k2\"\nenabled = false\npublish_auth = \"network\"\n"

	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n"+tenants), noEnv)
	require.Errorf(t, err, "одни выключенные арендаторы при source = config обязаны отвергаться")
	assert.Containsf(t, err.Error(), "ни одного включённого арендатора", "отказ обязан называть причину: %v", err)

	_, _, err = Parse([]byte("[store]\ndsn = \"x.db\"\n[tenants]\nsource = \"both\"\ndsn = \"t.db\"\n"+tenants), noEnv)
	require.NoErrorf(t, err, "при source = both включённые арендаторы могут прийти из таблицы")
}

// Запись hosts из одних пробелов — тот же пустой хост: ни один заголовок Host
// под неё не подпадёт.
func TestBlankTenantHostIsRejected(t *testing.T) {
	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\nhosts = [\"  \"]\n"), noEnv)

	require.Errorf(t, err, "пробельная запись hosts обязана отвергаться")
	assert.Containsf(t, err.Error(), "пустая запись в hosts", "отказ обязан называть причину: %v", err)
}

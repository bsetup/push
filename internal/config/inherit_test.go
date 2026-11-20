package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const twoTenants = `
[store]
dsn = "x.db"
[limits]
max_payload = 4096
[[tenant]]
id = "a"
key = "k1"
publish_auth = "network"
[tenant.limits]
max_payload = 1024
[[tenant]]
id = "b"
key = "k2"
publish_auth = "network"
`

// Общий лимит из окружения доходит до арендатора, который этот ключ не задал,
// и не трогает того, кто задал его сам: наследование идёт от итоговых общих
// [limits], а не от значений файла.
func TestGlobalLimitFromEnvReachesTenantsWithoutOwnValue(t *testing.T) {
	cfg, _, err := Parse([]byte(twoTenants), env(
		"BSPUSH_LIMITS_MAX_PAYLOAD", "2048",
		"BSPUSH_LIMITS_MAX_CONN_PER_CHANNEL", "7",
	))
	require.NoError(t, err)

	a, b := cfg.TenantList[0].Limits, cfg.TenantList[1].Limits
	assert.Equalf(t, 1024, a.MaxPayload, "собственный лимит арендатора a сильнее общего из окружения")
	assert.Equalf(t, 2048, b.MaxPayload, "арендатор b без своего лимита получает общий из окружения")
	assert.Equalf(t, 7, a.MaxConnPerChannel, "ключ, не названный арендатором a, — из окружения")
	assert.Equalf(t, 7, b.MaxConnPerChannel, "ключ, не названный арендатором b, — из окружения")
}

// Переменная арендатора — слой выше его же значения в файле.
func TestTenantLimitFromEnvOverridesFile(t *testing.T) {
	cfg, _, err := Parse([]byte(twoTenants), env(
		"BSPUSH_TENANT_A_LIMITS_MAX_PAYLOAD", "512",
		"BSPUSH_TENANT_B_LIMITS_MESSAGE_TTL", "2h",
	))
	require.NoError(t, err)

	assert.Equalf(t, 512, cfg.TenantList[0].Limits.MaxPayload, "переменная арендатора сильнее его файла")
	assert.Equalf(t, 2*time.Hour, cfg.TenantList[1].Limits.MessageTTL.Duration(),
		"переменная арендатора задаёт его ключ, даже если файл его не называл")
	assert.Equalf(t, 4096, cfg.Limits.MaxPayload, "переменная арендатора не трогает общих лимитов")
}

// channel_ttl, online_ttl и online_delta читают драйверы хранилища и
// присутствия: срок один на процесс. Поарендное значение принималось бы и не
// действовало, поэтому отвергается из файла и из окружения (processWideLimits).
func TestTenantProcessWideTTLsAreRejected(t *testing.T) {
	for _, key := range []string{"channel_ttl", "online_ttl", "online_delta"} {
		t.Run("файл "+key, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\n" + key + " = \"1h\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "tenant.limits.%s обязан отвергаться", key)
			assert.Containsf(t, err.Error(), `арендатор "a": limits.`+key+": срок задаётся только общей секцией",
				"отказ обязан называть ключ: %v", err)
		})
	}

	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n"),
		env("BSPUSH_TENANT_A_LIMITS_ONLINE_TTL", "60s"))
	require.Errorf(t, err, "поарендный online_ttl из окружения обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "a": limits.online_ttl`, "отказ обязан называть ключ: %v", err)

	cfg, _, err := Parse(
		[]byte("[store]\ndsn = \"x.db\"\n[limits]\nchannel_ttl = \"2h\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n"),
		noEnv,
	)
	require.NoErrorf(t, err, "унаследованный срок — не поарендный")
	assert.Equalf(t, 2*time.Hour, cfg.TenantList[0].Limits.ChannelTTL.Duration(), "срок наследуется как есть")
}

// Выключатель ограничителя частоты у арендатора односторонний: ядро включает
// ограничитель арендатору при общем включённом, и явный false при общем true
// не действовал бы. Отказ называет, чем снять ограничение.
func TestTenantCannotSwitchOffGlobalRateLimiter(t *testing.T) {
	src := "[store]\ndsn = \"x.db\"\n[limits]\nrate_limit_enabled = true\n" +
		"[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\nrate_limit_enabled = false\n"

	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "выключение ограничителя одному арендатору обязано отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "a": limits.rate_limit_enabled = false`,
		"отказ обязан называть ключ: %v", err)

	cfg, _, err := Parse(
		[]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\nrate_limit_enabled = true\n"),
		noEnv,
	)
	require.NoErrorf(t, err, "включить ограничитель одному арендатору можно")
	assert.Truef(t, cfg.TenantList[0].Limits.RateLimitEnabled, "поарендный выключатель")
}

// Нарушение, унаследованное от общей секции, называется один раз, у [limits],
// где его и чинить; собственное нарушение арендатора называется у него.
func TestInheritedLimitProblemIsReportedOnce(t *testing.T) {
	src := "[store]\ndsn = \"x.db\"\n[limits]\nmax_payload = -5\n" +
		"[[tenant]]\nid = \"a\"\nkey = \"k\"\n[[tenant]]\nid = \"b\"\nkey = \"k2\"\n[tenant.limits]\nmax_conn_per_channel = -1\n"

	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "отрицательные лимиты обязаны отвергаться")
	assert.Containsf(t, err.Error(), "  - limits.max_payload = -5", "общее нарушение: %v", err)
	assert.NotContainsf(t, err.Error(), `арендатор "a": limits.max_payload`, "унаследованное не повторяется: %v", err)
	assert.Containsf(
		t,
		err.Error(),
		`арендатор "b": limits.max_conn_per_channel = -1`,
		"собственное нарушение арендатора: %v",
		err,
	)
}

// Собственное нарушение арендатора называется, даже если оно совпадает с
// нарушением [limits] слово в слово: исправив общую секцию, эксплуатант иначе
// узнал бы о втором нарушении только следующим запуском. Унаследованным
// считается только ключ, которого арендатор не задавал ни в файле, ни
// окружением.
func TestTenantOwnLimitProblemIsReportedEvenWhenGlobalMatches(t *testing.T) {
	src := "[store]\ndsn = \"x.db\"\n[limits]\nmax_payload = -5\n" +
		"[[tenant]]\nid = \"a\"\nkey = \"k\"\n[tenant.limits]\nmax_payload = -5\n[[tenant]]\nid = \"b\"\nkey = \"k2\"\n"

	_, _, err := Parse([]byte(src), env("BSPUSH_TENANT_B_LIMITS_MAX_PAYLOAD", "-5"))

	require.Errorf(t, err, "отрицательный предел тела обязан отвергаться")
	assert.Containsf(t, err.Error(), "  - limits.max_payload = -5", "общее нарушение: %v", err)
	assert.Containsf(
		t,
		err.Error(),
		`арендатор "a": limits.max_payload = -5`,
		"собственное нарушение арендатора из файла: %v",
		err,
	)
	assert.Containsf(
		t,
		err.Error(),
		`арендатор "b": limits.max_payload = -5`,
		"собственное нарушение арендатора из окружения: %v",
		err,
	)
}

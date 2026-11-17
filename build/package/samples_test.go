package packaging

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Фрагмент bitrix-env, скопированный в conf.d рядом с conffile пакета, даёт
// топологию портов оригинала (FR-46): шесть sub на 8010–8015 — upstream
// nodejs_sub nginx bitrix-env — и два pub+rest на 9010–9011 — nodejs_pub, все
// на WS_HOST оригинала, по умолчанию 127.0.0.1. Пара conffile — 8010 и 9010 —
// в их числе: слушатели фрагмента заменяют её целиком, и порты, на которые
// смотрит nginx §5, остаются. Всё прочее — то же, что у пакета без фрагмента.
func TestBitrixEnvFragmentGivesEightListenersIncludingThePackagedPair(t *testing.T) {
	tenant := map[string]string{"tenants.d/default.toml": defaultTenantFile(testKey)}
	packaged, _, err := load(layout(readSource(t, conffileSource), tenant), nil)
	require.NoErrorf(t, err, "конфигурация пакета с порталом default")
	tenant["conf.d/bitrix-env.toml"] = readSample(t, "conf.d/bitrix-env.toml")

	got, warnings, err := load(layout(readSource(t, conffileSource), tenant), nil)

	require.NoErrorf(t, err, "конфигурация пакета с фрагментом bitrix-env обязана проходить валидацию")
	assert.Emptyf(t, warnings, "фрагмент bitrix-env ни о чём не предупреждает:\n%s", joined(warnings))
	sub := []string{config.RouteSub}
	pub := []string{config.RoutePub, config.RouteRest}
	assert.Equalf(t, []config.Listener{
		{Address: "127.0.0.1:8010", Routes: sub}, {Address: "127.0.0.1:8011", Routes: sub},
		{Address: "127.0.0.1:8012", Routes: sub}, {Address: "127.0.0.1:8013", Routes: sub},
		{Address: "127.0.0.1:8014", Routes: sub}, {Address: "127.0.0.1:8015", Routes: sub},
		{Address: "127.0.0.1:9010", Routes: pub}, {Address: "127.0.0.1:9011", Routes: pub},
	}, got.Listeners, "топология портов push-server-multi с ID_SUB=5 и ID_PUB=1 на WS_HOST оригинала")
	for _, l := range packaged.Listeners {
		assert.Containsf(t, got.Listeners, l, "слушатель пакета %s остаётся и с фрагментом", l.Address)
	}
	assert.Equalf(
		t,
		[]string{etcDir + "/config.toml", etcDir + "/conf.d/bitrix-env.toml", etcDir + "/tenants.d/default.toml"},
		got.Files(),
		"фрагмент читается из conf.d",
	)
	got.Listeners = packaged.Listeners
	assert.Equalf(t, settingsOf(packaged), settingsOf(got), "кроме слушателей фрагмент ничего не меняет")
}

// Фрагмент говорит, что делать, если роль bitrix-env переписала WS_HOST:
// заменить адреса слушателей в копии и дописать WS_HOST в доверенные прокси.
// Копия с внутренним адресом проходит валидацию, и предупреждает она только о
// публикации вне loopback без ограничителя частоты (NFR-35) — по
// предупреждению на слушатель pub; адрес не wildcard, а nginx с этого адреса —
// доверенный прокси. О предупреждении фрагмент говорит сам.
func TestBitrixEnvFragmentWithWSHostWarnsOnlyAboutPublicationRate(t *testing.T) {
	fragment := readSample(t, "conf.d/bitrix-env.toml")
	for _, want := range []string{"WS_HOST", "trusted_proxies", "WS_HOST/32", "rate_limit_pub_rps"} {
		assert.Containsf(t, fragment, want, "комментарий фрагмента называет %q", want)
	}
	edited := strings.ReplaceAll(fragment, `address = "127.0.0.1:`, `address = "10.0.0.5:`)
	edited = strings.Replace(
		edited,
		`trusted_proxies = ["127.0.0.1/32"]`,
		`trusted_proxies = ["127.0.0.1/32", "10.0.0.5/32"]`,
		1,
	)
	require.NotEqualf(t, fragment, edited, "правка копии по комментарию фрагмента")

	cfg, warnings, err := load(layout(readSource(t, conffileSource), map[string]string{
		"conf.d/bitrix-env.toml": edited, "tenants.d/default.toml": defaultTenantFile(testKey),
	}), nil)

	require.NoErrorf(t, err, "копия фрагмента с WS_HOST обязана проходить валидацию")
	require.Lenf(t, warnings, 2, "по предупреждению на слушатель pub:\n%s", joined(warnings))
	for i, address := range []string{"10.0.0.5:9010", "10.0.0.5:9011"} {
		assert.Containsf(t, warnings[i], "pub на "+address+" не на loopback при выключенном ограничителе частоты",
			"внутренний адрес pub без частоты публикации:\n%s", joined(warnings))
	}
	for _, l := range cfg.Listeners {
		assert.Truef(t, strings.HasPrefix(l.Address, "10.0.0.5:"), "слушатель %s — на WS_HOST", l.Address)
	}
	assert.Equalf(t, []string{"127.0.0.1/32", "10.0.0.5/32"}, cfg.Security.TrustedProxies, "nginx с WS_HOST — доверенный")
}

// Образец файла порталов, скопированный в tenants.d как есть, сервер не
// поднимает: ключа в образце нет, и пустой ключ — отказ, называющий портал,
// его файл и переменную ключа (ADR-0006). Значение, переписанное из образца,
// было бы общеизвестным ключом. С ключом — переменной, как в отказе, —
// портал рядом с default тоже не проходит: второй портал требует способа
// защиты публикации у обоих, и у default, созданного установкой, тоже
// (FR-62). Со способом у обоих — переменными — проходит.
func TestExampleTenantFileIsRefusedUntilKeyAndPublishAuthAreSet(t *testing.T) {
	files := map[string]string{
		"tenants.d/default.toml":  defaultTenantFile(testKey),
		"tenants.d/portal-b.toml": readSample(t, "tenants.d/example.toml"),
	}

	_, _, err := load(layout(readSource(t, conffileSource), files), nil)

	require.Errorf(t, err, "образец портала без ключа обязан отказывать")
	assert.Containsf(t, err.Error(),
		`арендатор "portal-b" (`+etcDir+`/tenants.d/portal-b.toml): key: ключ подписи пуст`,
		"отказ называет портал образца и его файл: %v", err)
	assert.Containsf(t, err.Error(), "BSPUSH_TENANT_PORTAL_B_KEY", "отказ называет переменную ключа: %v", err)

	keyed := map[string]string{"BSPUSH_TENANT_PORTAL_B_KEY": testKey}
	_, _, err = load(layout(readSource(t, conffileSource), files), keyed)

	require.Errorf(t, err, "второй портал без способа защиты публикации обязан отказывать")
	for _, file := range []string{"default.toml", "portal-b.toml"} {
		id := strings.TrimSuffix(file, ".toml")
		assert.Containsf(t, err.Error(),
			`арендатор "`+id+`" (`+etcDir+`/tenants.d/`+file+`): publish_auth не объявлен`,
			"отказ называет каждый портал без способа и его файл: %v", err)
	}
	assert.NotContainsf(t, err.Error(), "ключ подписи пуст", "ключ задан переменной: %v", err)

	keyed["BSPUSH_TENANT_DEFAULT_PUBLISH_AUTH"] = "network"
	keyed["BSPUSH_TENANT_PORTAL_B_PUBLISH_AUTH"] = "network"
	cfg, _, err := load(layout(readSource(t, conffileSource), files), keyed)

	require.NoErrorf(t, err, "портал образца с ключом и способом у обоих проходит")
	assert.Equalf(t, map[string]string{
		"default": etcDir + "/tenants.d/default.toml", "portal-b": etcDir + "/tenants.d/portal-b.toml",
	}, tenantOrigins(cfg), "два портала из двух файлов tenants.d")
}

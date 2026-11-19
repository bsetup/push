package tenant

import (
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Явное объявление считает союз источников (FR-62, ADR-0075, п. 2–3): файл и
// таблица по отдельности держат по одному арендатору и порознь корректны, а
// вместе — два необъявленных. Строку таблицы валидатор не видит, отказ — у
// реестра, и называет он обоих.
func TestRegistryRefusesUndeclaredPublishAuthAcrossSources(t *testing.T) {
	table := &fakeTable{}
	table.set(publishRow("portal-b", regKey, true, "", ""))
	r := NewRegistry(Default{Algo: "sha1"},
		NewConfigSource([]config.Tenant{{ID: "portal-a", Key: regKey, Enabled: true}}),
		NewSQLSource(table.open(t), config.Limits{}, nil))

	err := r.Reload(t.Context())

	require.Errorf(t, err, "два необъявленных арендатора союза обязаны отвергаться")
	assert.Containsf(
		t,
		err.Error(),
		`арендатор "portal-a": publish_auth не объявлен`,
		"отказ называет арендатора файла: %v",
		err,
	)
	assert.Containsf(
		t,
		err.Error(),
		`арендатор "portal-b": publish_auth не объявлен`,
		"отказ называет строку таблицы: %v",
		err,
	)
	assert.Containsf(t, err.Error(), "FR-62", "отказ ссылается на требование: %v", err)
}

// Объявленный в файле network не делает союз объявленным: необъявленная
// строка таблицы — отказ.
func TestRegistryRefusesUndeclaredTableRowNextToDeclaredFile(t *testing.T) {
	table := &fakeTable{}
	table.set(publishRow("portal-b", regKey, true, "", ""))
	r := NewRegistry(Default{Algo: "sha1"},
		NewConfigSource([]config.Tenant{{ID: "portal-a", Key: regKey, Enabled: true, PublishAuth: network}}),
		NewSQLSource(table.open(t), config.Limits{}, nil))

	err := r.Reload(t.Context())

	require.Errorf(t, err, "необъявленная строка таблицы рядом с объявленным файлом обязана отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "portal-b"`, "отказ называет строку таблицы: %v", err)
	assert.NotContainsf(t, err.Error(), `арендатор "portal-a"`, "объявленный арендатор не назван: %v", err)
}

// Отключённый арендатор тоже считается: включение его не должно молча
// открыть публикацию между порталами (FR-62).
func TestRegistryCountsDisabledTenantsForPublishAuth(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "on", Key: regKey, Enabled: true, PublishAuth: network},
		{ID: "off", Key: regKey, Enabled: false},
	}))

	err := r.Reload(t.Context())

	require.Errorf(t, err, "необъявленный отключённый арендатор обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "off"`, "отказ называет отключённого: %v", err)
}

// Перезагрузка таблицы с нарушением правил режима отвергается, и действующий
// снимок остаётся (ADR-0075, п. 3): портал, обслуживавшийся до правки строки,
// обслуживается и после.
func TestTableReloadBreakingPublishRulesKeepsSnapshot(t *testing.T) {
	table := &fakeTable{}
	table.set(row("portal-a", regKey, true), row("portal-b", regKey, true))
	r := NewRegistry(Default{Algo: "sha1"}, NewSQLSource(table.open(t), config.Limits{}, nil))
	require.NoErrorf(t, r.Reload(t.Context()), "объявленные строки загружаются")

	table.set(row("portal-a", regKey, true), publishRow("portal-b", regKey, true, config.PublishAuthBasic, ""))
	err := r.Reload(t.Context())

	require.Errorf(t, err, "basic без секрета обязан отвергаться перезагрузкой")
	assert.Containsf(t, err.Error(), "без секрета публикации", "отказ называет причину: %v", err)
	got, err := r.Resolve(t.Context(), Selector{Prefix: "portal-b"})
	require.NoErrorf(t, err, "действует прежний снимок")
	assert.Equalf(t, config.PublishAuthNetwork, got.PublishAuth, "у арендатора прежнего снимка прежний способ")
}

// Правила значения секрета и его несовпадения — те же, что у валидатора, и
// отказ не цитирует ни секрета, ни ключа (NFR-22). Ключ подписи каждой
// строки — tableKey.
func TestRegistryChecksPublishSecretsOfTable(t *testing.T) {
	const tableKey = "table-key-0000000000000000000000000000000000000000000000000000000000"
	cases := map[string]struct {
		rows    [][]driver.Value
		testKey Secret
		want    string
	}{
		"секрет короче 32 байт": {
			rows: [][]driver.Value{publishRow("portal-a", tableKey, true, config.PublishAuthBasic, "short-secret")},
			want: "короче 32 байт",
		},
		"секрет равен ключу подписи": {
			rows: [][]driver.Value{publishRow("portal-a", tableKey, true, config.PublishAuthBasic, tableKey)},
			want: "совпадает с ключом подписи",
		},
		"секрет равен test_key": {
			rows:    [][]driver.Value{publishRow("portal-a", tableKey, true, config.PublishAuthBasic, secretA)},
			testKey: Secret(secretA),
			want:    "security.test_key",
		},
		"секреты соседей совпадают": {
			rows: [][]driver.Value{
				publishRow("portal-a", tableKey, true, config.PublishAuthBasic, secretA),
				publishRow("portal-b", tableKey, true, config.PublishAuthBasic, secretA),
			},
			want: "секреты публикации совпадают",
		},
		"секрет при network": {
			rows: [][]driver.Value{publishRow("portal-a", tableKey, true, config.PublishAuthNetwork, secretA)},
			want: `без publish_auth = "basic"`,
		},
		"неизвестный способ": {
			rows: [][]driver.Value{publishRow("portal-a", tableKey, true, "Basic", "")},
			want: `publish_auth = "Basic"`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			table := &fakeTable{}
			table.set(tc.rows...)
			r := NewRegistry(Default{Algo: "sha1", TestKey: tc.testKey}, NewSQLSource(table.open(t), config.Limits{}, nil))

			err := r.Reload(t.Context())

			require.Errorf(t, err, "%s: строка обязана отвергаться", name)
			assert.Containsf(t, err.Error(), tc.want, "отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretA, "секрет в отказе: %v", err)
			assert.NotContainsf(t, err.Error(), tableKey, "ключ в отказе: %v", err)
		})
	}
}

// Единственный арендатор без поля — network (ADR-0075, п. 2): реестр
// проставляет итоговый способ, и его видят inspect и проверка публикации. В
// облачном режиме способа нет (ADR-0076).
func TestRegistrySetsEffectivePublishAuth(t *testing.T) {
	single := NewRegistry(
		Default{Algo: "sha1"},
		NewConfigSource([]config.Tenant{{ID: "solo", Key: regKey, Enabled: true}}),
	)
	require.NoErrorf(t, single.Reload(t.Context()), "единственный арендатор без поля загружается")
	assert.Equalf(t, config.PublishAuthNetwork, single.All()[0].PublishAuth, "единственный без поля — network")

	cloud := NewRegistry(Default{CloudMode: true, Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: cloudKey("solo"), ClientID: strings.Repeat("1", 32), Enabled: true},
	}))
	require.NoErrorf(t, cloud.Reload(t.Context()), "облачный арендатор загружается")
	assert.Emptyf(t, cloud.All()[0].PublishAuth, "у облачного арендатора способа нет: публикацию проверяет подпись")
}

// Облачный режим проверяет союз своими правилами (ADR-0076): способа
// публикации у облачного арендатора нет, clientId — хеш лицензии, не DEMO,
// ключ не короче config.MinKeyBytes и свой у каждого, id — из латиницы.
func TestRegistryAppliesCloudRulesToUnion(t *testing.T) {
	good := config.Tenant{ID: "a", Key: cloudKey("a"), ClientID: strings.Repeat("a", 32), Enabled: true}
	cases := map[string]struct {
		tenant config.Tenant
		want   string
	}{
		"publish_auth": {
			tenant: config.Tenant{ID: "b", Key: cloudKey("b"), ClientID: strings.Repeat("b", 32), PublishAuth: network},
			want:   "publish_auth в облачном режиме",
		},
		"clientId DEMO": {
			tenant: config.Tenant{ID: "b", Key: cloudKey("b"), ClientID: "9300e3d70f5eb313b91e90b11fe0bdea"},
			want:   "DEMO",
		},
		"без clientId": {tenant: config.Tenant{ID: "b", Key: cloudKey("b")}, want: "client_id не задан"},
		"короткий ключ": {
			tenant: config.Tenant{ID: "b", Key: "short", ClientID: strings.Repeat("b", 32)},
			want:   "короче 32 байт",
		},
		"ключ соседа": {
			tenant: config.Tenant{ID: "b", Key: cloudKey("a"), ClientID: strings.Repeat("b", 32)},
			want:   "одинаковый ключ подписи",
		},
		"id не латиница": {
			tenant: config.Tenant{ID: "портал", Key: cloudKey("b"), ClientID: strings.Repeat("b", 32)},
			want:   "в облачном режиме id",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry(Default{CloudMode: true, Algo: "sha1"},
				NewConfigSource([]config.Tenant{good}), staticSource{fromConfig(tc.tenant)})

			err := r.Reload(t.Context())

			require.Errorf(t, err, "%s: союз обязан отвергаться", name)
			assert.Containsf(t, err.Error(), tc.want, "отказ называет причину: %v", err)
		})
	}
}

// fromConfig — арендатор, каким его отдал бы источник: второй источник
// союза, отличный от файла.
func fromConfig(t config.Tenant) Tenant {
	return Tenant{
		ID: t.ID, Key: Secret(t.Key), ClientID: t.ClientID, Enabled: true,
		PublishAuth: t.PublishAuth, PublishSecret: Secret(t.PublishSecret),
	}
}

// id строки таблицы — префикс пути /<id>/, и он не совпадает ни с маршрутом
// оригинала, ни с началом путей работающего процесса (ADR-0078): валидатор
// строк таблицы не видит, проверяет реестр.
func TestRegistryRefusesTableIDClashingWithPaths(t *testing.T) {
	paths := config.Paths{Sub: "/push/sub/", SubWS: "/push/subws/", Pub: "/push/pub/", Rest: "/push/rest/"}
	for _, id := range []string{"pub", "bitrix", "systemctl", "push"} {
		t.Run(id, func(t *testing.T) {
			table := &fakeTable{}
			table.set(row(id, regKey, true))
			r := NewRegistry(Default{Algo: "sha1", Paths: paths}, NewSQLSource(table.open(t), config.Limits{}, nil))

			err := r.Reload(t.Context())

			require.Errorf(t, err, "id %q не годится префиксом", id)
			assert.Containsf(t, err.Error(), "ADR-0078", "отказ ссылается на решение о префиксе: %v", err)
			assert.Containsf(t, err.Error(), `арендатор "`+id+`"`, "отказ называет арендатора: %v", err)
		})
	}

	table := &fakeTable{}
	table.set(row("Pub", regKey, true))
	r := NewRegistry(Default{Algo: "sha1", Paths: paths}, NewSQLSource(table.open(t), config.Limits{}, nil))
	assert.NoErrorf(t, r.Reload(t.Context()), "сравнение с резервом — с учётом регистра, как у маршрутизатора")
}

// Режим процесса и пути маршрутов реестр берёт из конфигурации вместе с
// [security] (DefaultFromConfig): облачный режим делает чужой clientId
// отказом и при единственном арендаторе, а пути работающего процесса
// отвергают id, чей префикс совпал бы с маршрутом.
func TestFromConfigCarriesModeAndPaths(t *testing.T) {
	cloud := FromConfig(config.Config{
		Server:   config.Server{CloudMode: true},
		Security: config.Security{Algo: "sha1"},
		TenantList: []config.Tenant{
			{ID: "solo", Key: cloudKey("solo"), ClientID: strings.Repeat("1", 32), Enabled: true},
		},
	})
	require.NoErrorf(t, cloud.Reload(t.Context()), "облачный арендатор загружается")
	_, err := cloud.Resolve(t.Context(), Selector{ClientID: strings.Repeat("2", 32)})
	require.ErrorIsf(t, err, ErrUnknownTenant, "облачный режим из конфигурации: чужой clientId — 4036")

	clash := FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1"},
		Paths:      config.Paths{Sub: "/push/sub/", SubWS: "/push/subws/", Pub: "/push/pub/", Rest: "/push/rest/"},
		TenantList: []config.Tenant{{ID: "push", Key: regKey, Enabled: true}},
	})
	err = clash.Reload(t.Context())
	require.Errorf(t, err, "пути из конфигурации доходят до реестра: id push совпадает с началом путей")
	assert.Containsf(t, err.Error(), "paths.", "отказ называет путь: %v", err)
}

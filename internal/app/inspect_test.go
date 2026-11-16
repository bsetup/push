package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// inspectConfig разбирает исходник тестового конфига теми же правилами, что и
// файл на диске: inspect читает состояние по конфигурации целиком, и собирать
// её структурой в обход умолчаний значило бы проверять не то, что запускают.
func inspectConfig(t *testing.T, src string) config.Config {
	t.Helper()
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoErrorf(t, err, "тестовый конфиг обязан быть валидным")
	return cfg
}

// Запуск без единого вопроса — это опечатка в командной строке, а не запрос
// пустого отчёта: молча напечатанная пустота выглядела бы как «состояния нет».
func TestInspectRejectsRequestWithoutTarget(t *testing.T) {
	var out bytes.Buffer
	cfg := inspectConfig(t, `
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
`)

	err := Inspect(t.Context(), cfg, InspectOptions{Out: &out})

	require.Errorf(t, err, "запуск без -channel, -processes и -tenants обязан отказывать")
	assert.Emptyf(t, out.String(), "отказ не должен печатать отчёт: %q", out.String())
}

// Флаги, не работающие сами по себе, отвергаются с называнием недостающего:
// курсор без истории и история без канала — это вопросы ни о чём.
func TestInspectRejectsIncompleteFlagCombinations(t *testing.T) {
	cfg := inspectConfig(t, `
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
`)
	cases := []struct {
		name string
		opts InspectOptions
		want string
	}{
		{"курсор без истории", InspectOptions{Tenant: "default", Channel: "x", Since: "1"}, "-history"},
		{"история без канала", InspectOptions{Tenant: "default", History: true}, "-channel"},
		{"присутствие без канала", InspectOptions{Tenant: "default", Presence: true}, "-channel"},
		// Ожидаемый фрагмент — с двоеточием: подсказка «список — inspect
		// -tenants» из отказа резолюции содержит «-tenant» подстрокой, и
		// проверка на неё прошла бы при снятом требовании флага.
		{"канал без арендатора", InspectOptions{Channel: "x"}, "требует -tenant:"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			c.opts.Out = &out

			err := Inspect(t.Context(), cfg, c.opts)

			require.Errorf(t, err, "сочетание %q обязано отвергаться", c.name)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть недостающий флаг: %v", err)
		})
	}
}

// Опечатка в идентификаторе арендатора обязана быть отказом, а не пустой
// историей: пустой ответ на живом канале прочитали бы как потерю данных.
func TestInspectRejectsUnknownTenant(t *testing.T) {
	var out bytes.Buffer
	cfg := inspectConfig(t, `
[store]
driver = "memory"
[[tenant]]
id = "portal-a"
key = "секрет-а"
enabled = true
`)

	err := Inspect(t.Context(), cfg, InspectOptions{
		Tenant: "portal-б", Channel: "53579c023fc34a1fe22cb57a74ef5ae7", Out: &out,
	})

	require.Errorf(t, err, "неизвестный арендатор обязан отвергаться")
	assert.Containsf(t, err.Error(), "portal-б", "отказ обязан называть арендатора: %v", err)
}

// FR-50: список арендаторов — из всех источников и без ключа подписи (NFR-22).
func TestInspectListsTenantsWithoutRevealingKey(t *testing.T) {
	var out bytes.Buffer
	cfg := inspectConfig(t, `
[store]
driver = "memory"
[[tenant]]
id = "portal-a"
name = "Портал А"
key = "секрет-а"
client_id = "клиент-а"
hosts = ["a.example.org"]
enabled = true
publish_auth = "network"
[[tenant]]
id = "portal-b"
key = "секрет-б"
enabled = false
publish_auth = "network"
`)

	err := Inspect(t.Context(), cfg, InspectOptions{Tenants: true, Out: &out})

	require.NoErrorf(t, err, "список арендаторов обязан отдаваться без хранилища")
	assert.Containsf(t, out.String(), "portal-a", "первый арендатор обязан быть в списке: %q", out.String())
	assert.Containsf(t, out.String(), "portal-b", "второй арендатор обязан быть в списке: %q", out.String())
	assert.Containsf(t, out.String(), config.Redacted, "ключ обязан печататься скрытым: %q", out.String())
	assert.NotContainsf(t, out.String(), "секрет-", "ключ подписи не должен появляться в выводе (NFR-22)")
}

// Арендатор, заведённый строкой прямо в таблице БД, виден
// наравне с записанным в [[tenant]] — источники у inspect те же, что у
// рантайма (FR-50).
func TestInspectShowsTenantFromDatabaseTable(t *testing.T) {
	tenantsPath := filepath.Join(t.TempDir(), "tenants.db")
	insertTenantRow(t, openTenantsFile(t, tenantsPath), "из-базы", "клиент-из-базы")
	var out bytes.Buffer
	cfg := inspectConfig(t, fmt.Sprintf(`
[store]
driver = "memory"
[tenants]
source = "both"
dsn = %q
[[tenant]]
id = "из-конфига"
key = "ключ-конфига"
enabled = true
publish_auth = "network"
`, tenantsPath))

	err := Inspect(t.Context(), cfg, InspectOptions{Tenants: true, Out: &out})

	require.NoErrorf(t, err, "список арендаторов обязан собираться из обоих источников")
	assert.Containsf(t, out.String(), "арендаторы: 2", "оба источника обязаны быть в списке: %q", out.String())
	assert.Containsf(t, out.String(), "id: из-базы", "арендатор из таблицы БД: %q", out.String())
	assert.Containsf(t, out.String(), "id: из-конфига", "арендатор из конфига: %q", out.String())
}

// Список арендаторов называет способ защиты публикации, но не секрет — ни
// значением, ни скрытым (NFR-22, ADR-0075): секрет строки таблицы, как и
// секрет файла, в вывод не попадает. Единственный без поля в файле был бы
// network; здесь арендаторов двое, и способ объявлен у каждого.
func TestInspectShowsPublishAuthWithoutSecret(t *testing.T) {
	const secret = "publish-secret-0123456789abcdef0123456789"
	tenantsPath := filepath.Join(t.TempDir(), "tenants.db")
	_, err := openTenantsFile(t, tenantsPath).ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth, publish_secret) VALUES ('portal-db', 'ключ', 'basic', ?)`, secret)
	require.NoErrorf(t, err, "строка basic-арендатора вставляется")
	var out bytes.Buffer
	cfg := inspectConfig(t, fmt.Sprintf(`
[store]
driver = "memory"
[tenants]
source = "both"
dsn = %q
[[tenant]]
id = "из-конфига"
key = "ключ-конфига"
publish_auth = "network"
`, tenantsPath))

	err = Inspect(t.Context(), cfg, InspectOptions{Tenants: true, Out: &out})

	require.NoErrorf(t, err, "список арендаторов обязан собираться: %q", out.String())
	assert.Containsf(t, out.String(), "    публикация: basic\n", "способ строки таблицы: %q", out.String())
	assert.Containsf(t, out.String(), "    публикация: network\n", "способ арендатора файла: %q", out.String())
	assert.NotContainsf(t, out.String(), secret, "секрет публикации в выводе (NFR-22): %q", out.String())
	assert.Equalf(t, 2, strings.Count(out.String(), config.Redacted),
		"скрытыми печатаются только два ключа подписи, секрет — никак: %q", out.String())
}

// Тот же арендатор из таблицы БД годится и как -tenant: показывать его в
// списке, но не давать прочитать его канал значило бы показывать половину.
func TestInspectReadsChannelOfDatabaseTenant(t *testing.T) {
	dir := t.TempDir()
	dbPath, tenantsPath := filepath.Join(dir, "push.db"), filepath.Join(dir, "tenants.db")
	insertTenantRow(t, openTenantsFile(t, tenantsPath), "из-базы", "клиент-из-базы")
	ids := seedStore(t, dbPath, "из-базы", privateRef(t, inspectPriv), "сообщение арендатора из базы")
	var out bytes.Buffer
	cfg := inspectConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = "k"
publish_auth = "network"
[store]
driver = "sqlite"
dsn = %q
[tenants]
source = "both"
dsn = %q
`, dbPath, tenantsPath))

	err := Inspect(t.Context(), cfg, InspectOptions{
		Tenant: "из-базы", Channel: inspectPriv, History: true, Out: &out,
	})

	require.NoErrorf(t, err, "канал арендатора из таблицы БД обязан читаться, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "  mid: "+ids[0].String(), "история арендатора из базы: %q", out.String())
}

// Список арендаторов читается и там, где хранилище недоступно: диагностика
// нужнее всего именно в этот момент, и требовать ради неё живого Store значило
// бы отнять её тогда, когда она нужна.
func TestInspectListsTenantsWithoutOpeningStore(t *testing.T) {
	var out bytes.Buffer
	// Адрес хранилища — каталог: открыть его как базу нельзя, и открытие
	// провалилось бы явно.
	cfg := inspectConfig(t, fmt.Sprintf(`
[server]
mode = "standalone"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "sqlite"
dsn = %q
`, t.TempDir()))

	err := Inspect(t.Context(), cfg, InspectOptions{Tenants: true, Out: &out})

	require.NoErrorf(t, err, "недоступное хранилище не должно мешать списку арендаторов, вывод: %q", out.String())
	assert.Containsf(t, out.String(), "арендаторы: 1", "список обязан собираться: %q", out.String())
}

// Однопортальная установка видит в списке своего единственного арендатора —
// default из пресета (FR-42, FR-50).
func TestInspectListsTheOnlyTenant(t *testing.T) {
	var out bytes.Buffer
	cfg := inspectConfig(t, `
[[tenant]]
id = "default"
key = "k"
[store]
driver = "memory"
`)

	err := Inspect(t.Context(), cfg, InspectOptions{Tenants: true, Out: &out})

	require.NoErrorf(t, err, "список арендаторов обязан отдаваться и на единственном арендаторе")
	assert.Containsf(t, out.String(), "default", "единственный арендатор обязан быть в списке: %q", out.String())
}

// inspect только читает (ADR-0041): базы SQLite, которой ещё нет, он не
// заводит — ни файла, ни каталога, ни схемы, — а отказывает с объяснением.
// Запуск от root до первого старта сервиса иначе оставлял бы
// принадлежащую root базу, которую сервис не открыл бы.
func TestInspectCreatesNothingWhereDatabaseIsMissing(t *testing.T) {
	cases := map[string]struct {
		section string
		opts    InspectOptions
	}{
		"хранилище sqlite": {
			section: "[store]\ndriver = \"sqlite\"\ndsn = %q\n",
			opts:    InspectOptions{Tenant: "default", Channel: inspectPriv, History: true},
		},
		"присутствие sql на файле": {
			section: "[store]\ndriver = \"memory\"\n[presence]\ndriver = \"sql\"\ndsn = %q\n",
			opts:    InspectOptions{Processes: true},
		},
		"арендаторы из файла": {
			section: "[store]\ndriver = \"memory\"\n[tenants]\nsource = \"both\"\ndsn = %q\n",
			opts:    InspectOptions{Tenants: true},
		},
	}
	for name, c := range cases {
		for _, nested := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, вложенный каталог %v", name, nested), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "base.db")
				if nested {
					path = filepath.Join(dir, "новый", "base.db")
				}
				cfg := inspectConfig(t, "[[tenant]]\nid = \"default\"\nkey = \"k\"\n"+fmt.Sprintf(c.section, path))
				var out bytes.Buffer
				opts := c.opts
				opts.Out = &out

				err := Inspect(t.Context(), cfg, opts)

				require.Errorf(t, err, "inspect без базы обязан отказывать, вывод: %q", out.String())
				assert.Containsf(t, err.Error(), "не создаёт", "отказ обязан объяснять, почему базы нет: %v", err)
				entries, readErr := os.ReadDir(dir)
				require.NoError(t, readErr)
				assert.Emptyf(t, entries, "inspect не создаёт ни файла, ни каталога: %v", entries)
			})
		}
	}
}

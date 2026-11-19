package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Арендатор, добавленный в таблицу SQL-запросом, резолвится так же, как
// арендатор из [[tenant]] конфига (FR-41). Схему таблицы держит драйвер,
// потому что DDL зависит от диалекта; запрос к таблице одинаков для sqlite,
// MySQL и PostgreSQL и живёт в internal/tenant.
func TestTenantSourceResolvesRowInsertedBySQL(t *testing.T) {
	db := openTenantDB(t)

	insertTenant(t, db, "portal-db", "Портал из БД", "ключ-из-бд", "sha256",
		"a.example.org, b.example.org", "client-db", 1)
	insertTenant(t, db, "portal-off", "", "ключ-выключенного", "", "", "client-off", 0)

	limits := config.Limits{MaxPayload: 4096}
	registry := tenant.NewRegistry(
		tenant.Default{Algo: "sha1"},
		tenant.NewSQLSource(db, limits, nil),
	)
	require.NoErrorf(t, registry.Reload(t.Context()), "загрузка арендаторов из таблицы обязана пройти")

	byClient, err := registry.Resolve(t.Context(), tenant.Selector{ClientID: "client-db"})
	require.NoErrorf(t, err, "арендатор обязан резолвиться по clientId из колонки таблицы")
	assert.Equalf(t, "portal-db", byClient.ID, "резолвится именно вставленная запись")
	assert.Equalf(t, "Портал из БД", byClient.Name, "имя переносится из таблицы как есть")
	assert.Equalf(t, []byte("ключ-из-бд"), byClient.Key.Bytes(), "ключ подписи берётся из таблицы байтами строки")
	assert.Equalf(t, "sha256", byClient.Algo, "алгоритм переносится из таблицы")
	assert.NotNilf(t, byClient.Verifier(), "реестр обязан собрать проверяющего подписи для арендатора из БД")
	assert.Equalf(t, limits, byClient.Limits,
		"собственных лимитов у записи в таблице нет: арендатор из БД наследует общую секцию [limits]")

	byHost, err := registry.Resolve(t.Context(), tenant.Selector{Host: "B.example.org"})
	require.NoErrorf(t, err, "арендатор обязан резолвиться по второму хосту списка")
	assert.Equalf(t, "portal-db", byHost.ID, "колонка hosts — список через запятую, регистр хоста не важен")

	_, err = registry.Resolve(t.Context(), tenant.Selector{ClientID: "client-off"})
	require.Errorf(t, err, "выключенная запись таблицы не обслуживается")
	assert.ErrorIsf(t, err, tenant.ErrUnknownTenant, "выключенный арендатор даёт 4036, а не другую ошибку: %v", err)
}

// Схема идемпотентна: повторное открытие существующей базы её не ломает и не
// теряет строки.
func TestEnsureTenantSchemaIsIdempotent(t *testing.T) {
	db := openTenantDB(t)
	insertTenant(t, db, "portal-db", "", "ключ", "", "", "", 1)

	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db, nil), "повторное применение схемы обязано пройти")

	var count int
	require.NoErrorf(
		t,
		db.QueryRowContext(t.Context(), `SELECT count(*) FROM tenants`).Scan(&count),
		"строки таблицы арендаторов считаются",
	)
	assert.Equalf(t, 1, count, "повторное применение схемы не должно трогать строки")
}

// Источник отвечает явной ошибкой, а не пустым списком: пустота означала бы
// «арендаторов нет», и при tenants.source = "both" реестр молча остался бы без
// порталов таблицы (NFR-13).
func TestTenantSourceFailsLoudlyWithoutTable(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "empty.db"), Pool{})
	require.NoErrorf(t, err, "пустая база открывается")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })

	loaded, err := tenant.NewSQLSource(db, config.Limits{}, nil).Load(t.Context())
	require.Errorf(t, err, "без таблицы арендаторов источник обязан отказать")
	assert.Nilf(t, loaded, "при ошибке список обязан быть пустым")
	assert.NotErrorIsf(t, err, sql.ErrNoRows, "отсутствие таблицы — не отсутствие строк: %v", err)
}

// Колонки защиты публикации заводит первый шаг схемы и читает источник:
// способ — строкой, секрет — байтами строки (ADR-0075).
func TestTenantSourceReadsPublishColumns(t *testing.T) {
	db := openTenantDB(t)
	const secret = "publish-secret-0123456789abcdef0123456789"
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth, publish_secret) VALUES ('portal', 'ключ', 'basic', ?)`, secret)
	require.NoErrorf(t, err, "строка с колонками защиты публикации вставляется")

	loaded, err := tenant.NewSQLSource(db, config.Limits{}, nil).Load(t.Context())

	require.NoErrorf(t, err, "таблица новой схемы читается")
	require.Lenf(t, loaded, 1, "строка одна: %+v", loaded)
	assert.Equalf(t, config.PublishAuthBasic, loaded[0].PublishAuth, "способ из колонки publish_auth")
	assert.Equalf(t, []byte(secret), loaded[0].PublishSecret.Bytes(), "секрет из колонки publish_secret")
}

// legacyTenantSchema — таблица арендаторов, какой её заводила сборка до
// колонок защиты публикации: та же версия 1 схемы, семь колонок.
var legacyTenantSchema = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id        TEXT    NOT NULL PRIMARY KEY,
		name      TEXT    NOT NULL DEFAULT '',
		sign_key  TEXT    NOT NULL,
		algo      TEXT    NOT NULL DEFAULT '',
		hosts     TEXT    NOT NULL DEFAULT '',
		client_id TEXT    NOT NULL DEFAULT '',
		enabled   INTEGER NOT NULL DEFAULT 1
	) STRICT`,
}

// Таблицу, заведённую сборкой до 1.0.0, схема не дополняет: версия та же, и
// миграции нет (ADR-0034). Чтение даёт явный отказ с причиной и выходом и на
// запуске, и в inspect вместо «no such column» драйвера.
func TestTenantTableOfOlderBuildIsRefusedExplicitly(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "tenants.db"), Pool{})
	require.NoErrorf(t, err, "база открывается")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })
	require.NoErrorf(t, Migrate(t.Context(), db, componentTenants, [][]string{legacyTenantSchema}, nil),
		"прежняя сборка заводит свою таблицу")
	_, err = db.ExecContext(t.Context(), `INSERT INTO tenants (id, sign_key) VALUES ('portal', 'ключ')`)
	require.NoErrorf(t, err, "строка прежней сборки вставляется")

	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db, nil), "версия схемы та же — миграции нет")
	require.NoErrorf(t, CheckTenantSchema(t.Context(), db), "inspect видит ту же версию")
	_, err = tenant.NewSQLSource(db, config.Limits{}, nil).Load(t.Context())

	require.Errorf(t, err, "таблица прежней сборки обязана отвергаться")
	assert.Containsf(t, err.Error(), "таблица арендаторов создана сборкой до 1.0.0", "причина: %v", err)
	assert.Containsf(t, err.Error(), "пересоздайте её", "выход: %v", err)
	assert.NotContainsf(t, err.Error(), "no such column", "текст драйвера заменён объяснением: %v", err)
}

func openTenantDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "tenants.db"), Pool{})
	require.NoErrorf(t, err, "база арендаторов открывается")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })
	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db, nil), "схема таблицы арендаторов обязана применяться")
	return db
}

// insertTenant — строка таблицы с явным publish_auth = network: при двух и
// более арендаторах союза способ объявлен у каждого (FR-62).
func insertTenant(t *testing.T, db *sql.DB, id, name, key, algo, hosts, clientID string, enabled int) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, name, sign_key, algo, hosts, client_id, enabled, publish_auth) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?, 'network')`,
		id, name, key, algo, hosts, clientID, enabled)
	require.NoErrorf(t, err, "вставка арендатора %q обязана пройти", id)
}

package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Критерий шага 4: арендатор, добавленный в таблицу напрямую SQL-запросом,
// резолвится наравне с арендатором из [[tenant]] конфига (FR-41). Схему
// таблицы держит драйвер — DDL диалектно-зависим; запрос к ней живёт в
// internal/tenant и одинаков для sqlite, MySQL и PostgreSQL.
func TestTenantSourceResolvesRowInsertedBySQL(t *testing.T) {
	db := openTenantDB(t)

	insertTenant(t, db, "portal-db", "Портал из БД", "ключ-из-бд", "sha256",
		"a.example.org, b.example.org", "client-db", 1)
	insertTenant(t, db, "portal-off", "", "ключ-выключенного", "", "", "client-off", 0)

	limits := config.Limits{MaxPayload: 4096}
	registry := tenant.NewRegistry(
		tenant.Default{Key: "ключ-конфига", Algo: "sha1", Limits: limits},
		tenant.NewSQLSource(db, limits, nil),
	)
	require.NoErrorf(t, registry.Reload(t.Context()), "загрузка арендаторов из таблицы обязана пройти")

	byClient, err := registry.Resolve(t.Context(), "client-db", "")
	require.NoErrorf(t, err, "арендатор обязан резолвиться по clientId из колонки таблицы")
	assert.Equalf(t, "portal-db", byClient.ID, "резолвится именно вставленная запись")
	assert.Equalf(t, "Портал из БД", byClient.Name, "имя переносится из таблицы как есть")
	assert.Equalf(t, []byte("ключ-из-бд"), byClient.Key.Bytes(), "ключ подписи берётся из таблицы байтами строки")
	assert.Equalf(t, "sha256", byClient.Algo, "алгоритм переносится из таблицы")
	assert.NotNilf(t, byClient.Verifier(), "реестр обязан собрать проверяющего подписи для арендатора из БД")
	assert.Equalf(t, limits, byClient.Limits,
		"собственных лимитов у записи в таблице нет: арендатор из БД наследует общую секцию [limits]")

	byHost, err := registry.Resolve(t.Context(), "", "B.example.org")
	require.NoErrorf(t, err, "арендатор обязан резолвиться по второму хосту списка")
	assert.Equalf(t, "portal-db", byHost.ID, "колонка hosts — список через запятую, регистр хоста не важен")

	_, err = registry.Resolve(t.Context(), "client-off", "")
	require.Errorf(t, err, "выключенная запись таблицы не обслуживается")
	assert.ErrorIsf(t, err, tenant.ErrUnknownTenant, "выключенный арендатор даёт 4036, а не другую ошибку: %v", err)
}

// Схема идемпотентна: повторное открытие существующей базы её не ломает и не
// теряет строки.
func TestEnsureTenantSchemaIsIdempotent(t *testing.T) {
	db := openTenantDB(t)
	insertTenant(t, db, "portal-db", "", "ключ", "", "", "", 1)

	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db), "повторное применение схемы обязано пройти")

	var count int
	require.NoErrorf(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM tenants`).Scan(&count), "строки таблицы арендаторов считаются")
	assert.Equalf(t, 1, count, "повторное применение схемы не должно трогать строки")
}

// Источник обязан отвечать явной ошибкой, а не пустым списком: пустота
// означала бы «арендаторов нет», и реестр молча подставил бы неявного default
// вместо арендаторов портала (NFR-13).
func TestTenantSourceFailsLoudlyWithoutTable(t *testing.T) {
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "empty.db"), Pool{})
	require.NoErrorf(t, err, "пустая база открывается")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })

	loaded, err := tenant.NewSQLSource(db, config.Limits{}, nil).Load(t.Context())
	require.Errorf(t, err, "без таблицы арендаторов источник обязан отказать")
	assert.Nilf(t, loaded, "при ошибке список обязан быть пустым")
	assert.Falsef(t, errors.Is(err, sql.ErrNoRows), "отсутствие таблицы — не отсутствие строк: %v", err)
}

func openTenantDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "tenants.db"), Pool{})
	require.NoErrorf(t, err, "база арендаторов открывается")
	t.Cleanup(func() { require.NoErrorf(t, db.Close(), "база закрывается") })
	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db), "схема таблицы арендаторов обязана применяться")
	return db
}

func insertTenant(t *testing.T, db *sql.DB, id, name, key, algo, hosts, clientID string, enabled int) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, name, sign_key, algo, hosts, client_id, enabled) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, name, key, algo, hosts, clientID, enabled)
	require.NoErrorf(t, err, "вставка арендатора %q обязана пройти", id)
}

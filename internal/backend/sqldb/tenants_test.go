//go:build backends

package sqldb

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/tenant"
)

// Критерий шага 11: арендатор, добавленный строкой в таблицу MySQL или
// PostgreSQL, резолвится идентично арендатору из [[tenant]] конфига (FR-41).
// Проверяется это одним и тем же тестом на обоих диалектах и на обоих
// источниках сразу: реестр собирается из конфига и таблицы вместе, а
// сравниваются поля разрешённых записей, а не сам факт разрешения.
//
// Схему таблицы держит драйвер — DDL диалектно-зависим; запрос к ней живёт в
// internal/tenant и одинаков для sqlite, MySQL и PostgreSQL.
func TestTenantSourceResolvesLikeConfigSource(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			db := openTenantDB(t, driver, fresh(t))
			insertTenant(t, db, "portal-db", "Портал", "ключ-портала", "sha256",
				"a.example.org, b.example.org", "client-db", 1)
			insertTenant(t, db, "portal-off", "", "ключ-выключенного", "", "", "client-off", 0)

			limits := config.Limits{MaxPayload: 4096}
			registry := tenant.NewRegistry(
				tenant.Default{Key: "ключ-конфига", Algo: "sha1", Limits: limits},
				tenant.NewConfigSource([]config.Tenant{{
					ID:       "portal-cfg",
					Name:     "Портал",
					Key:      "ключ-портала",
					Algo:     "sha256",
					Hosts:    []string{"c.example.org", "d.example.org"},
					ClientID: "client-cfg",
					Enabled:  true,
					Limits:   limits,
				}}),
				tenant.NewSQLSource(db.DB, limits),
			)
			require.NoErrorf(t, registry.Reload(t.Context()), "загрузка арендаторов из конфига и таблицы обязана пройти")

			fromDB, err := registry.Resolve(t.Context(), "client-db", "")
			require.NoErrorf(t, err, "арендатор обязан резолвиться по clientId из колонки таблицы")
			fromConfig, err := registry.Resolve(t.Context(), "client-cfg", "")
			require.NoErrorf(t, err, "арендатор из [[tenant]] обязан резолвиться по своему client_id")

			assert.Equalf(t, "portal-db", fromDB.ID, "резолвится именно вставленная запись")
			assert.Equalf(t, fromConfig.Name, fromDB.Name, "имя из таблицы читается так же, как из конфига")
			assert.Equalf(t, fromConfig.Key.Bytes(), fromDB.Key.Bytes(),
				"ключ подписи берётся байтами строки — одинаково у обоих источников")
			assert.Equalf(t, fromConfig.Algo, fromDB.Algo, "алгоритм из таблицы читается так же, как из конфига")
			assert.Equalf(t, fromConfig.Enabled, fromDB.Enabled, "признак включённости читается так же")
			assert.Equalf(t, fromConfig.Limits, fromDB.Limits,
				"собственных лимитов у записи в таблице нет: арендатор из БД наследует общую секцию [limits]")
			assert.NotNilf(t, fromDB.Verifier(), "реестр обязан собрать проверяющего подписи для арендатора из БД")

			byHost, err := registry.Resolve(t.Context(), "", "B.example.org")
			require.NoErrorf(t, err, "арендатор обязан резолвиться по второму хосту списка")
			assert.Equalf(t, "portal-db", byHost.ID, "колонка hosts — список через запятую, регистр хоста не важен")

			_, err = registry.Resolve(t.Context(), "client-off", "")
			require.Errorf(t, err, "выключенная запись таблицы не обслуживается")
			assert.ErrorIsf(t, err, tenant.ErrUnknownTenant,
				"выключенный арендатор даёт 4036, а не другую ошибку: %v", err)
		})
	}
}

// Схема идемпотентна: повторное применение её не ломает и не теряет строки.
func TestEnsureTenantSchemaIsIdempotent(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			db := openTenantDB(t, driver, fresh(t))
			insertTenant(t, db, "portal-db", "", "ключ", "", "", "", 1)

			require.NoErrorf(t, EnsureTenantSchema(t.Context(), db), "повторное применение схемы обязано пройти")

			var count int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM tenants`).Scan(&count))
			assert.Equalf(t, 1, count, "повторное применение схемы не должно трогать строки")
		})
	}
}

// Источник обязан отвечать явной ошибкой, а не пустым списком: пустота
// означала бы «арендаторов нет», и реестр молча подставил бы неявного default
// вместо арендаторов портала (NFR-13).
func TestTenantSourceFailsLoudlyWithoutTable(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			db, err := Open(t.Context(), driver, fresh(t), Pool{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			loaded, srcErr := tenant.NewSQLSource(db.DB, config.Limits{}).Load(t.Context())
			require.Errorf(t, srcErr, "без таблицы арендаторов источник обязан отказать")
			assert.Nilf(t, loaded, "при ошибке список обязан быть пустым")
			assert.Falsef(t, errors.Is(srcErr, sql.ErrNoRows),
				"отсутствие таблицы — не отсутствие строк: %v", srcErr)
		})
	}
}

func openTenantDB(t *testing.T, driver, dsn string) *DB {
	t.Helper()

	db, err := Open(t.Context(), driver, dsn, Pool{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoErrorf(t, EnsureTenantSchema(t.Context(), db), "схема таблицы арендаторов обязана применяться")
	return db
}

func insertTenant(t *testing.T, db *DB, id, name, key, algo, hosts, clientID string, enabled int) {
	t.Helper()

	_, err := db.ExecContext(t.Context(), db.d.bind(
		`INSERT INTO tenants (id, name, sign_key, algo, hosts, client_id, enabled) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		id, name, key, algo, hosts, clientID, enabled)
	require.NoErrorf(t, err, "вставка арендатора %q обязана пройти", id)
}

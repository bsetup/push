//go:build backends

package sqldb

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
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

// Идентификаторы арендаторов в таблице сравниваются по байтам: Portal и
// portal, café и cafe — разные арендаторы, и у каждого своя запись, свой ключ и
// своя история. На коде до шага 18 у MySQL колонка id сравнивалась по
// utf8mb4_0900_ai_ci, и вторая запись упиралась в первичный ключ первой (П5-04,
// критерий шага 18: изоляция через SQL-источник арендаторов).
func TestTenantsDifferingByCaseAreDistinctInTenantTable(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			dsn := fresh(t)
			db := openTenantDB(t, driver, dsn)
			pairs := [][2]string{{"Portal", "portal"}, {"café", "cafe"}}
			for _, pair := range pairs {
				for _, id := range pair {
					insertTenant(t, db, id, "", "ключ-"+id, "", "", "client-"+id, 1)
				}
			}

			registry := tenant.NewRegistry(tenant.Default{Algo: "sha1"}, tenant.NewSQLSource(db.DB, config.Limits{}))
			require.NoErrorf(t, registry.Reload(t.Context()), "загрузка арендаторов из таблицы обязана пройти")
			st := newTestStore(t, driver, dsn, storetest.Options{})
			ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}

			for _, pair := range pairs {
				owner, other := pair[0], pair[1]
				got, err := registry.Resolve(t.Context(), "client-"+owner, "")
				require.NoErrorf(t, err, "арендатор %q обязан резолвиться по своему clientId", owner)
				require.Equalf(t, owner, got.ID, "clientId арендатора %q обязан вести к нему же", owner)
				assert.Equalf(t, []byte("ключ-"+owner), got.Key.Bytes(), "у арендатора %q свой ключ", owner)

				id, err := st.NextID(t.Context(), got.ID)
				require.NoErrorf(t, err, "выдача mid арендатору %q обязана проходить", owner)
				require.NoErrorf(t, st.Append(t.Context(), got.ID, &pb.OutgoingMessage{
					Id: id.Bytes(), Body: "секрет " + owner, Expiry: 3600,
					Created: uint32(id.Created().Unix()), //nolint:gosec // G115: секунды mid вмещаются в uint32 до 2106 года
				}, []channel.Ref{ref}), "запись арендатора %q обязана проходить", owner)

				history, err := st.Since(t.Context(), other, []channel.Ref{ref}, protocol.MessageID{})
				require.NoErrorf(t, err, "история арендатора %q обязана читаться", other)
				assert.Emptyf(t, history, "арендатор %q не должен видеть историю арендатора %q", other, owner)
			}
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

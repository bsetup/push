//go:build backends

package app

import (
	"context"
	"database/sql"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Три записи таблицы фабрик Store требуют живого сервиса. Тест проверяет
// сборку и проводку настроек: горизонты из [limits] доезжают до драйвера, что
// видно по срезанному потолку expiry (FR-29).
func TestStoreFactoriesWithLiveServices(t *testing.T) {
	deps := driverDeps{
		Limits: config.Limits{
			MessageTTL: config.Duration(time.Hour),
			ChannelTTL: config.Duration(time.Hour),
		},
		Logger: slog.Default(),
	}

	for name, env := range map[string]string{
		config.DriverRedis:    "TEST_REDIS_DSN",
		config.DriverMySQL:    "TEST_MYSQL_DSN",
		config.DriverPostgres: "TEST_POSTGRES_DSN",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Driver{Name: name, DSN: requireDSNEnv(t, env)}
			factory, ok := storeFactories[name]
			require.Truef(t, ok, "драйвер %q обязан быть в таблице фабрик (NFR-09)", name)

			st, err := factory(t.Context(), cfg, deps)
			require.NoErrorf(t, err, "фабрика драйвера %q обязана собрать хранилище", name)
			t.Cleanup(func() { require.NoErrorf(t, st.Close(), "закрытие драйвера %q", name) })

			// Арендатор у каждого прогона свой: тестовая база живёт дольше
			// одного запуска, и чужая история сбивала бы выдачу.
			tenant := "portal-" + strconv.FormatInt(time.Now().UnixNano(), 36)
			ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
			ids, err := st.Commit(t.Context(), tenant, []push.Draft{{
				Message: &pb.OutgoingMessage{Body: "двое суток", Expiry: uint32(2 * 24 * 3600)},
				Rcpt:    []channel.Ref{ref},
			}})
			require.NoErrorf(t, err, "собранный драйвер %q обязан выдавать mid и принимать запись", name)
			assert.Falsef(t, ids[0].IsZero(), "драйвер %q выдал нулевой mid", name)

			got, err := st.Since(t.Context(), tenant, []channel.Ref{ref}, protocol.MessageID{})
			require.NoErrorf(t, err, "собранный драйвер %q обязан отдавать историю", name)
			require.Lenf(t, got, 1, "драйвер %q обязан вернуть записанное сообщение", name)
			assert.Equalf(t, uint32(3600), got[0].GetExpiry(),
				"limits.message_ttl из конфигурации обязан доехать до драйвера %q и срезать expiry", name)
		})
	}
}

// Драйвер присутствия sql — одна запись таблицы на все SQL-диалекты: диалект
// выбирает строка подключения. Срок метки берётся из [limits], что видно по
// протуханию метки, как у memory в TestBusAndPresenceFactoriesBuildWorkingDrivers.
func TestPresenceFactoryWithLiveSQL(t *testing.T) {
	deps := driverDeps{
		Limits: config.Limits{
			OnlineTTL:   config.Duration(50 * time.Millisecond),
			OnlineDelta: config.Duration(50 * time.Millisecond),
		},
		Logger: slog.Default(),
	}
	refs := []channel.Ref{{Private: mustChannelID(t, "aa000000000000000000000000000002")}}

	for _, env := range []string{"TEST_MYSQL_DSN", "TEST_POSTGRES_DSN"} {
		t.Run(env, func(t *testing.T) {
			cfg := config.Driver{Name: config.DriverSQL, DSN: requireDSNEnv(t, env)}
			factory, ok := presenceFactories[config.DriverSQL]
			require.Truef(t, ok, "драйвер присутствия %q обязан быть в таблице фабрик (NFR-09)", config.DriverSQL)

			p, err := factory(t.Context(), cfg, deps)
			require.NoErrorf(t, err, "фабрика обязана собрать реестр присутствия")
			t.Cleanup(func() { require.NoErrorf(t, p.Close(), "закрытие драйвера присутствия") })

			require.NoErrorf(t, p.Touch(t.Context(), "portal-a", refs), "собранный драйвер обязан принимать отметку")
			online, err := p.Online(t.Context(), "portal-a", refs)
			require.NoErrorf(t, err, "собранный драйвер обязан отвечать о присутствии")
			require.Equalf(t, []bool{true}, online, "только что отмеченный канал обязан быть онлайн")

			require.Eventuallyf(t, func() bool {
				got, onlineErr := p.Online(t.Context(), "portal-a", refs)
				return onlineErr == nil && !got[0]
			}, 2*time.Second, 5*time.Millisecond,
				"online_ttl и online_delta из [limits] обязаны доехать до драйвера: метка обязана протухнуть")
		})
	}
}

// Все три SQL-потребителя принимают PostgreSQL в форме ключ=значение: Store и
// Presence собираются фабриками, база арендаторов открывается openTenantDB в
// записи и на чтение. Строка передаётся как есть, а не переписывается обратно
// в URL, — иначе тест проверял бы другую форму.
func TestSQLConsumersAcceptPostgresKeyValue(t *testing.T) {
	base := requireDSNEnv(t, "TEST_POSTGRES_DSN")
	schema := "bspush_kv_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	admin, err := sql.Open("pgx", base)
	require.NoErrorf(t, err, "административное подключение к тестовой СУБД")
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(context.Background(), "CREATE SCHEMA "+schema)
	require.NoErrorf(t, err, "создание схемы %s", schema)
	t.Cleanup(func() {
		db, oerr := sql.Open("pgx", base)
		require.NoErrorf(t, oerr, "подключение для уборки схемы")
		defer func() { _ = db.Close() }()
		_, oerr = db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		require.NoErrorf(t, oerr, "уборка схемы %s", schema)
	})

	dsn := postgresKeyValueDSN(t, base, schema)
	deps := driverDeps{
		Limits: config.Limits{
			MessageTTL:  config.Duration(time.Hour),
			ChannelTTL:  config.Duration(time.Hour),
			OnlineTTL:   config.Duration(time.Minute),
			OnlineDelta: config.Duration(time.Second),
		},
		Logger: slog.New(slog.DiscardHandler),
	}
	logger := slog.New(slog.DiscardHandler)

	st, err := storeFactories[config.DriverPostgres](t.Context(),
		config.Driver{Name: config.DriverPostgres, DSN: dsn}, deps)
	require.NoErrorf(t, err, "фабрика хранилища обязана принять форму ключ=значение")
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "закрытие хранилища") })
	ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000003")}
	ids, err := st.Commit(t.Context(), "portal-kv", []push.Draft{{
		Message: &pb.OutgoingMessage{Body: "ключ=значение", Expiry: 3600},
		Rcpt:    []channel.Ref{ref},
	}})
	require.NoErrorf(t, err, "хранилище обязано записывать и выдавать mid")
	require.Lenf(t, ids, 1, "одно сообщение — один mid")
	assert.Falsef(t, ids[0].IsZero(), "mid не нулевой")
	got, err := st.Since(t.Context(), "portal-kv", []channel.Ref{ref}, protocol.MessageID{})
	require.NoErrorf(t, err, "хранилище обязано отдавать историю")
	require.Lenf(t, got, 1, "записанное сообщение читается")
	assert.Equalf(t, "ключ=значение", got[0].GetBody(), "тело читается тем же адресом")

	pr, err := presenceFactories[config.DriverSQL](t.Context(),
		config.Driver{Name: config.DriverSQL, DSN: dsn}, deps)
	require.NoErrorf(t, err, "фабрика присутствия обязана принять форму ключ=значение")
	t.Cleanup(func() { require.NoErrorf(t, pr.Close(), "закрытие присутствия") })
	require.NoErrorf(t, pr.Touch(t.Context(), "portal-kv", []channel.Ref{ref}), "отметка присутствия проходит")
	online, err := pr.Online(t.Context(), "portal-kv", []channel.Ref{ref})
	require.NoErrorf(t, err, "присутствие обязано отвечать")
	require.Equalf(t, []bool{true}, online, "только что отмеченный канал онлайн")

	db, err := openTenantDB(t.Context(), dsn, readWrite, logger)
	require.NoErrorf(t, err, "схема арендаторов обязана применяться по адресу ключ=значение")
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO tenants (id, sign_key, publish_auth) VALUES ($1, $2, 'network')`,
		"portal-kv", "ключ-kv")
	require.NoErrorf(t, err, "строка арендатора вставляется")
	loaded, err := tenant.NewSQLSource(db, config.Limits{}, nil).Load(t.Context())
	require.NoErrorf(t, err, "источник арендаторов читает таблицу")
	require.Lenf(t, loaded, 1, "в таблице одна строка")
	assert.Equalf(t, "portal-kv", loaded[0].ID, "строка арендатора читается тем же адресом")
	require.NoErrorf(t, db.Close(), "закрытие базы арендаторов")

	ro, err := openTenantDB(t.Context(), dsn, readOnly, logger)
	require.NoErrorf(t, err, "уже созданная схема читается на чтение без миграции")
	assert.NoErrorf(t, ro.PingContext(t.Context()), "соединение на чтение живо")
	roLoaded, err := tenant.NewSQLSource(ro, config.Limits{}, nil).Load(t.Context())
	require.NoErrorf(t, err, "источник арендаторов читает таблицу на чтение")
	require.Lenf(t, roLoaded, 1, "на чтение видна та же строка")
	assert.Equalf(t, "portal-kv", roLoaded[0].ID,
		"строка арендатора читается на чтение")
	require.NoErrorf(t, ro.Close(), "закрытие базы арендаторов на чтение")
}

// postgresKeyValueDSN собирает адрес libpq из URL тестовой СУБД и схемы
// прогона; значения экранируются по правилам ключ=значение (одинарные кавычки
// и обратная косая — с обратной косой).
func postgresKeyValueDSN(t *testing.T, base, schema string) string {
	t.Helper()
	u, err := url.Parse(base)
	require.NoErrorf(t, err, "адрес тестовой СУБД обязан разбираться как URL")
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	password, hasPassword := u.User.Password()
	auth := " user=" + kvEscape(u.User.Username())
	if hasPassword {
		auth += " password=" + kvEscape(password)
	}
	return "host=" + u.Hostname() + " port=" + port + auth +
		" dbname=" + kvEscape(strings.TrimPrefix(u.Path, "/")) +
		" search_path=" + kvEscape(schema) + " sslmode=disable"
}

func kvEscape(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func requireDSNEnv(t *testing.T, name string) string {
	t.Helper()
	dsn := os.Getenv(name)
	if dsn == "" {
		t.Skipf("%s не задан: тест требует живого сервиса", name)
	}
	return dsn
}

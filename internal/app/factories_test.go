package app

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// NFR-09: множества совпадают целиком. До шага 11 таблицы фабрик были
// подмножеством списков конфига — часть драйверов ещё не существовала; теперь
// список полон, и расхождение в любую сторону — дефект. Имя, допустимое в
// конфиге без фабрики, даёт отказ при старте вместо работающей конфигурации;
// фабрика без имени в конфиге недостижима вовсе.
func TestFactoryTablesMatchConfigDriverNames(t *testing.T) {
	ports := []struct {
		port    string
		names   []string
		allowed []string
	}{
		{"store", driverNames(storeFactories), config.StoreDrivers},
		{"bus", driverNames(busFactories), config.BusDrivers},
		{"presence", driverNames(presenceFactories), config.PresenceDrivers},
	}

	for _, p := range ports {
		assert.ElementsMatchf(t, p.allowed, p.names,
			"таблица фабрик %s и список допустимых значений конфига обязаны совпадать (NFR-09): в конфиге %v, в таблице %v",
			p.port, p.allowed, p.names)
	}
}

// Драйверы Store, которым не нужен внешний сервис. Обе записи обязаны
// собираться из того, что даёт конфигурация, и работать: таблица фабрик —
// единственный путь от имени драйвера в конфиге к его реализации. Остальные
// три (redis, mysql, postgres) проверяются тем же способом на живых сервисах —
// за тегом backends.
func TestStoreFactoriesBuildWorkingDrivers(t *testing.T) {
	deps := driverDeps{
		Limits: config.Limits{
			MessageTTL: config.Duration(time.Hour),
			ChannelTTL: config.Duration(time.Hour),
		},
		Logger: slog.Default(),
	}
	cases := map[string]config.Driver{
		config.DriverMemory: {Name: config.DriverMemory},
		config.DriverSQLite: {Name: config.DriverSQLite, DSN: filepath.Join(t.TempDir(), "store.db")},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			factory, ok := storeFactories[name]
			require.Truef(t, ok, "драйвер %q обязан быть в таблице фабрик (NFR-09)", name)

			st, err := factory(t.Context(), cfg, deps)
			require.NoErrorf(t, err, "фабрика драйвера %q обязана собрать хранилище", name)
			t.Cleanup(func() { require.NoErrorf(t, st.Close(), "закрытие драйвера %q", name) })

			id, err := st.NextID(t.Context(), "portal-a")
			require.NoErrorf(t, err, "собранный драйвер %q обязан выдавать mid", name)
			assert.Falsef(t, id.IsZero(), "драйвер %q выдал нулевой mid", name)

			// Горизонты из [limits] обязаны доезжать до драйвера: потолок
			// expiry — их видимое следствие (FR-29), и проверить проводку
			// можно только через поведение собранного хранилища.
			ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
			msg := &pb.OutgoingMessage{
				Id:      id.Bytes(),
				Body:    "двое суток",
				Expiry:  uint32(2 * 24 * 3600),
				Created: uint32(id.Created().Unix()), //nolint:gosec // старшие 10 цифр mid — секунды, в uint32 они помещаются
			}
			require.NoErrorf(t, st.Append(t.Context(), "portal-a", msg, []channel.Ref{ref}),
				"собранный драйвер %q обязан принимать запись", name)

			got, err := st.Since(t.Context(), "portal-a", []channel.Ref{ref}, protocol.MessageID{})
			require.NoErrorf(t, err, "собранный драйвер %q обязан отдавать историю", name)
			require.Lenf(t, got, 1, "драйвер %q обязан вернуть записанное сообщение", name)
			assert.Equalf(t, uint32(3600), got[0].GetExpiry(),
				"limits.message_ttl из конфигурации обязан доехать до драйвера %q и срезать expiry", name)

			removed, err := st.CollectGarbage(t.Context())
			require.NoErrorf(t, err, "сборщик мусора драйвера %q обязан отрабатывать", name)
			assert.Zerof(t, removed, "живое сообщение драйверу %q удалять рано", name)
		})
	}
}

// Шаг 5 заводит первые записи таблиц Bus и Presence. Проверяется не только
// сборка, но и проводка настроек: срок жизни метки берётся из [limits], и
// увидеть это можно лишь по тому, что метка действительно протухает.
func TestBusAndPresenceFactoriesBuildWorkingDrivers(t *testing.T) {
	deps := driverDeps{
		Limits: config.Limits{
			OnlineTTL:   config.Duration(50 * time.Millisecond),
			OnlineDelta: config.Duration(50 * time.Millisecond),
		},
		Logger: slog.Default(),
	}
	refs := []channel.Ref{{Private: mustChannelID(t, "aa000000000000000000000000000001")}}

	t.Run(config.DriverMemory+" — presence", func(t *testing.T) {
		factory, ok := presenceFactories[config.DriverMemory]
		require.Truef(t, ok, "драйвер присутствия %q обязан быть в таблице фабрик (NFR-09)", config.DriverMemory)

		p, err := factory(t.Context(), config.Driver{Name: config.DriverMemory}, deps)
		require.NoErrorf(t, err, "фабрика обязана собрать реестр присутствия")
		t.Cleanup(func() { require.NoError(t, p.Close(), "закрытие драйвера присутствия") })

		require.NoErrorf(t, p.Touch(t.Context(), "portal-a", refs), "собранный драйвер обязан принимать отметку")
		online, err := p.Online(t.Context(), "portal-a", refs)
		require.NoErrorf(t, err, "собранный драйвер обязан отвечать о присутствии")
		require.Equalf(t, []bool{true}, online, "только что отмеченный канал обязан быть онлайн")

		require.Eventuallyf(t, func() bool {
			got, err := p.Online(t.Context(), "portal-a", refs)
			return err == nil && !got[0]
		}, 2*time.Second, 5*time.Millisecond,
			"online_ttl и online_delta из [limits] обязаны доехать до драйвера: метка обязана протухнуть")
	})

	t.Run(config.DriverLocal+" — bus", func(t *testing.T) {
		factory, ok := busFactories[config.DriverLocal]
		require.Truef(t, ok, "драйвер шины %q обязан быть в таблице фабрик (NFR-09)", config.DriverLocal)

		b, err := factory(t.Context(), config.Driver{Name: config.DriverLocal}, deps)
		require.NoErrorf(t, err, "фабрика обязана собрать шину")
		t.Cleanup(func() { require.NoError(t, b.Close(), "закрытие драйвера шины") })

		stream, err := b.Subscribe(t.Context())
		require.NoErrorf(t, err, "собранная шина обязана открывать поток конвертов")
		require.NotNilf(t, stream, "поток конвертов обязан существовать даже у локальной шины")
		require.NoErrorf(t, b.Publish(t.Context(), push.Envelope{Origin: "host-1", Tenant: "portal-a"}),
			"собранная шина обязана принимать публикацию")
	})
}

// Шаг 10 добавляет драйвер redis в таблицы Bus и Presence. Сборка живого
// Redis не требует: соединение открывается лениво, потому что недоступная шина
// — это деградация, а не неработоспособная конфигурация
// (docs/architecture.md §9). Работоспособность собранных драйверов проверяется
// на живом инстансе — internal/backend/redis за тегом backends.
func TestRedisFactoriesBuildDriversWithoutConnection(t *testing.T) {
	deps := driverDeps{
		Limits: config.Limits{
			OnlineTTL:   config.Duration(120 * time.Second),
			OnlineDelta: config.Duration(10 * time.Second),
		},
		Origin: "host-1-84213-9f2c7a1b",
		Logger: slog.Default(),
	}
	cfg := config.Driver{Name: config.DriverRedis, DSN: "redis://127.0.0.1:6379/0"}

	t.Run("bus", func(t *testing.T) {
		factory, ok := busFactories[config.DriverRedis]
		require.Truef(t, ok, "драйвер шины %q обязан быть в таблице фабрик (NFR-09)", config.DriverRedis)

		b, err := factory(t.Context(), cfg, deps)
		require.NoErrorf(t, err, "фабрика обязана собрать шину, не открывая соединения")
		require.NoErrorf(t, b.Close(), "закрытие драйвера шины")
	})

	t.Run("presence", func(t *testing.T) {
		factory, ok := presenceFactories[config.DriverRedis]
		require.Truef(t, ok, "драйвер присутствия %q обязан быть в таблице фабрик (NFR-09)", config.DriverRedis)

		p, err := factory(t.Context(), cfg, deps)
		require.NoErrorf(t, err, "фабрика обязана собрать реестр присутствия, не открывая соединения")
		require.NoErrorf(t, p.Close(), "закрытие драйвера присутствия")
	})
}

// Неразбираемый адрес — отказ при старте процесса: опечатка в dsn обязана
// остановить запуск, а не проявиться отсутствием межинстансной доставки.
func TestRedisFactoriesFailOnMalformedDSN(t *testing.T) {
	deps := driverDeps{Logger: slog.Default()}
	cfg := config.Driver{Name: config.DriverRedis, DSN: "не адрес вовсе"}

	_, busErr := busFactories[config.DriverRedis](t.Context(), cfg, deps)
	_, presenceErr := presenceFactories[config.DriverRedis](t.Context(), cfg, deps)

	require.Errorf(t, busErr, "фабрика шины обязана отказать на неразбираемом dsn")
	require.Errorf(t, presenceErr, "фабрика присутствия обязана отказать на неразбираемом dsn")
}

func mustChannelID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoError(t, err)
	return id
}

// driverNames — ключи таблицы фабрик. Таблицы трёх портов имеют разные типы
// значений: у Store интерфейс уже объявлен (шаг 4), у Bus и Presence он
// появится в шаге 5.
func driverNames[V any](factories map[string]V) []string {
	names := make([]string, 0, len(factories))
	for name := range factories {
		names = append(names, name)
	}
	return names
}

// Срок операции из [store] доезжает до драйвера: без этого ключ был бы
// записан в конфигурации и не действовал. Видно это по отказу выдачи mid при
// чужой блокировке файла sqlite — он приходит за op_timeout, а не за пять
// секунд умолчания.
func TestStoreFactoryPassesOpTimeoutToDriver(t *testing.T) {
	const opTimeout = 300 * time.Millisecond
	path := filepath.Join(t.TempDir(), "store.db")
	cfg := config.Driver{
		Name: config.DriverSQLite, DSN: path,
		OpTimeout: config.Duration(opTimeout), MaxOpenConns: 2,
	}
	st, err := build(t.Context(), "store", storeFactories, cfg, driverDeps{Logger: discardLogger()})
	require.NoErrorf(t, err, "фабрика обязана собрать хранилище")
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	other, err := sqlite.Open(t.Context(), path, sqlite.Pool{})
	require.NoErrorf(t, err, "второе подключение к файлу обязано открываться")
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	tx, err := other.BeginTx(t.Context(), nil)
	require.NoErrorf(t, err, "чужая транзакция записи обязана начинаться")
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(t.Context(), `INSERT INTO counters (tenant, last_sec, counter) VALUES ('чужой', 1, 1)`)
	require.NoErrorf(t, err, "чужая запись обязана брать блокировку файла")

	start := time.Now()
	_, err = st.NextID(t.Context(), "portal-a")
	elapsed := time.Since(start)

	require.Errorf(t, err, "выдача при чужой блокировке обязана отказывать")
	assert.Lessf(t, elapsed, opTimeout+time.Second, "store.op_timeout = %s обязан доехать до драйвера: отказ пришёл за %s",
		opTimeout, elapsed)
}

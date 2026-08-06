package app

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// NFR-09: имя драйвера, известное таблице фабрик, обязано входить в список
// допустимых значений конфига — иначе фабрика недостижима из конфигурации.
// Совпадение множеств целиком проверяется с шага 11, когда список драйверов
// становится полным; до тех пор таблицы — подмножество списков.
func TestFactoryKeysAreValidDriverNames(t *testing.T) {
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
		for _, name := range p.names {
			assert.Containsf(t, p.allowed, name,
				"%s.driver = %q есть в таблице фабрик, но не входит в допустимые значения конфига (NFR-09)", p.port, name)
		}
	}
}

// Шаг 4 заводит первые две записи таблицы Store. Обе обязаны собираться из
// того, что даёт конфигурация, и работать: таблица фабрик — единственный путь
// от имени драйвера в конфиге к его реализации.
func TestStoreFactoriesBuildWorkingDrivers(t *testing.T) {
	deps := storeDeps{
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

	assert.Lenf(t, storeFactories, len(cases),
		"в шаге 4 таблица фабрик Store состоит ровно из memory и sqlite; остальные драйверы приходят в шаге 11")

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

//go:build backends

package app

import (
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Шаг 11 добавляет в таблицу фабрик Store три записи, которым нужен живой
// сервис. Проверяется не только сборка, но и проводка настроек: горизонты из
// [limits] обязаны доезжать до драйвера, а увидеть это можно лишь по тому, что
// потолок expiry действительно срезан (FR-29).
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
			id, err := st.NextID(t.Context(), tenant)
			require.NoErrorf(t, err, "собранный драйвер %q обязан выдавать mid", name)
			assert.Falsef(t, id.IsZero(), "драйвер %q выдал нулевой mid", name)

			ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
			msg := &pb.OutgoingMessage{
				Id:      id.Bytes(),
				Body:    "двое суток",
				Expiry:  uint32(2 * 24 * 3600),
				Created: uint32(id.Created().Unix()), //nolint:gosec // старшие 10 цифр mid — секунды, в uint32 они помещаются
			}
			require.NoErrorf(t, st.Append(t.Context(), tenant, msg, []channel.Ref{ref}),
				"собранный драйвер %q обязан принимать запись", name)

			got, err := st.Since(t.Context(), tenant, []channel.Ref{ref}, protocol.MessageID{})
			require.NoErrorf(t, err, "собранный драйвер %q обязан отдавать историю", name)
			require.Lenf(t, got, 1, "драйвер %q обязан вернуть записанное сообщение", name)
			assert.Equalf(t, uint32(3600), got[0].GetExpiry(),
				"limits.message_ttl из конфигурации обязан доехать до драйвера %q и срезать expiry", name)
		})
	}
}

// Драйвер присутствия sql — одна запись таблицы на все SQL-диалекты: какой
// именно, видно из строки подключения. Проводка проверяется тем же способом,
// что у memory и redis: срок метки берётся из [limits], и увидеть это можно
// лишь по тому, что метка действительно протухает.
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
			t.Cleanup(func() { require.NoError(t, p.Close(), "закрытие драйвера присутствия") })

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

func requireDSNEnv(t *testing.T, name string) string {
	t.Helper()
	dsn := os.Getenv(name)
	if dsn == "" {
		t.Skipf("%s не задан: тест требует живого сервиса", name)
	}
	return dsn
}

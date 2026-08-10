package memory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Контрактный набор порта Store, единый для всех драйверов (NFR-10): драйвер
// не переписывает проверки, а подставляет фабрику.
func TestStoreSatisfiesPortContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		st := NewStore(StoreOptions{Now: o.Now, MessageTTL: o.MessageTTL, ChannelTTL: o.ChannelTTL})
		t.Cleanup(func() { _ = st.Close() })
		return st
	})
}

// Умолчания драйвера проверяются снаружи, через видимое поведение: часы по
// умолчанию — часы процесса, горизонт сообщений — сутки (FR-33). Нулевые
// Options приходят из конфигурации, где ключ просто не задан.
func TestNewStoreDefaultsToProcessClockAndDayHorizon(t *testing.T) {
	st := NewStore(StoreOptions{})
	ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}

	id, err := st.NextID(t.Context(), "portal-a")
	require.NoError(t, err)
	assert.WithinDurationf(t, time.Now(), id.Created(), 2*time.Second,
		"без заданных часов хранилище обязано брать часы процесса: получено %s", id.Created())

	const twoDays = uint32(2 * 24 * 3600)
	msg := &pb.OutgoingMessage{Id: id.Bytes(), Body: "двое суток", Expiry: twoDays}
	require.NoError(t, st.Append(t.Context(), "portal-a", msg, []channel.Ref{ref}))

	got, err := st.Since(t.Context(), "portal-a", []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equalf(t, uint32(24*3600), got[0].GetExpiry(),
		"горизонт по умолчанию — сутки (FR-33), и expiry обязан быть срезан до него")
}

// Тот же отказ, что у sqlite: счётчик арендатора упёрся в 16 цифр, и NextID
// отвечает ошибкой, а не испорченным mid. Дойти до предела вызовами нельзя —
// до него 10¹⁶ публикаций, а внешнего пути выставить счётчик у драйвера в
// памяти нет вовсе, поэтому тест выставляет состояние арендатора напрямую.
// Это единственное место, где проверка обходится без публичного API.
func TestNextIDRefusesExhaustedTenantCounter(t *testing.T) {
	st := NewStore(StoreOptions{})
	st.tenantLocked("portal-a").counter = 9999999999999998

	last, err := st.NextID(t.Context(), "portal-a")
	require.NoErrorf(t, err, "последнее представимое значение счётчика обязано выдаваться")
	assert.Equalf(t, uint64(9999999999999999), last.Counter(), "предельное значение счётчика — шестнадцать девяток")

	_, err = st.NextID(t.Context(), "portal-a")
	require.Errorf(t, err, "за пределом шестнадцати цифр обязан быть явный отказ, а не испорченный mid")
	assert.ErrorContainsf(t, err, "10000000000000000",
		"отказ обязан называть вышедшее за разряд значение: %v", err)
	assert.ErrorContainsf(t, err, "portal-a", "отказ обязан называть арендатора: %v", err)
}

func mustChannelID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoError(t, err)
	return id
}

// Драйверы в памяти доступны всегда: недоступным такой порт не бывает вовсе,
// и /readyz обязан говорить именно это, а не «проверить нечем» (NFR-17).
func TestMemoryDriversReportThemselvesAvailable(t *testing.T) {
	require.NoErrorf(t, NewStore(StoreOptions{}).Ping(t.Context()), "хранилище в памяти доступно всегда")
	require.NoErrorf(t, NewBus().Ping(t.Context()), "шина в памяти доступна всегда")
	require.NoErrorf(t, NewPresence(PresenceOptions{}).Ping(t.Context()), "присутствие в памяти доступно всегда")
}

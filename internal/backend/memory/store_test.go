package memory

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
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

	const twoDays = uint32(2 * 24 * 3600)
	ids, err := st.Commit(t.Context(), "portal-a", []push.Draft{
		{Message: &pb.OutgoingMessage{Body: "двое суток", Expiry: twoDays}, Rcpt: []channel.Ref{ref}},
	})
	require.NoError(t, err)
	assert.WithinDurationf(t, time.Now(), ids[0].Created(), 2*time.Second,
		"без заданных часов хранилище обязано брать часы процесса: получено %s", ids[0].Created())

	got, err := st.Since(t.Context(), "portal-a", []channel.Ref{ref}, protocol.MessageID{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equalf(t, uint32(24*3600), got[0].GetExpiry(),
		"горизонт по умолчанию — сутки (FR-33), и expiry обязан быть срезан до него")
}

// Тот же отказ, что у sqlite: счётчик арендатора упёрся в 16 цифр, и Commit
// отвечает ошибкой, а не испорченным mid (ADR-0020); партия, не помещающаяся
// в остаток, не фиксируется вовсе, а меньшая проходит (ADR-0040). Дойти до
// предела вызовами нельзя — до него 10¹⁶ публикаций, а внешнего пути
// выставить счётчик у драйвера в памяти нет вовсе, поэтому тест выставляет
// состояние арендатора напрямую. Это единственное место, где проверка
// обходится без публичного API.
func TestCommitRefusesExhaustedTenantCounter(t *testing.T) {
	st := NewStore(StoreOptions{})
	td := st.tenantLocked("portal-a")
	td.counter, td.lastSec = 9999999999999998, time.Now().Unix()
	one := []push.Draft{{Message: &pb.OutgoingMessage{Body: "m"}}}

	_, err := st.Commit(t.Context(), "portal-a", append(one, one...))
	require.Errorf(t, err, "партия, не помещающаяся в остаток счётчика, обязана отказать")
	last, err := st.Commit(t.Context(), "portal-a", one)
	require.NoErrorf(t, err, "последнее представимое значение счётчика обязано выдаваться")
	assert.Equalf(t, uint64(9999999999999999), last[0].Counter(), "предельное значение счётчика — шестнадцать девяток")

	_, err = st.Commit(t.Context(), "portal-a", one)
	require.Errorf(t, err, "за пределом шестнадцати цифр обязан быть явный отказ, а не испорченный mid")
	require.ErrorContainsf(t, err, "10000000000000000",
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

// Запись о недекодируемом сообщении докачки идёт вне замка хранилища: тот же
// замок держит публикации, и обработчик журнала — чужой код — не должен
// задерживать их на время вывода, а декодирование тел — на время докачки
// волны переподключений (CON-08, СК-343). Порча тела выставляется напрямую:
// через публичный API испортить сохранённое сообщение нечем.
func TestSinceDecodesAndLogsOutsideStoreLock(t *testing.T) {
	h := &lockProbe{}
	st := NewStore(StoreOptions{Logger: slog.New(h)})
	h.probe = func() bool {
		if !st.mu.TryLock() {
			return false
		}
		st.mu.Unlock()
		return true
	}
	ref := channel.Ref{Private: mustChannelID(t, "aa000000000000000000000000000001")}
	ids, err := st.Commit(t.Context(), "portal-a", []push.Draft{
		{Message: &pb.OutgoingMessage{Body: "испорченное", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
		{Message: &pb.OutgoingMessage{Body: "целое", Expiry: 3600}, Rcpt: []channel.Ref{ref}},
	})
	require.NoError(t, err)
	st.mu.Lock()
	td := st.tenants["portal-a"]
	rec := td.msgs[ids[0]]
	rec.body = []byte{0xff, 0xff}
	td.msgs[ids[0]] = rec
	st.mu.Unlock()

	got, err := st.Since(t.Context(), "portal-a", []channel.Ref{ref}, protocol.MessageID{})

	require.NoError(t, err)
	require.Lenf(t, got, 1, "испорченное сообщение пропускается, целое отдаётся")
	assert.Equalf(t, "целое", got[0].GetBody(), "докачка отдаёт целое сообщение")
	require.Equalf(t, int64(1), h.seen.Load(), "порча данных не молчит — запись в журнал")
	assert.Zerof(t, h.held.Load(), "запись в журнал идёт после снятия замка хранилища")
}

//go:build backends

package redis

import (
	"context"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Отказ драйвера доходит до журнала: текст отказа чтения ядро кладёт в отказ
// подписки, а отказа партии — в запись «публикация потеряна». Знание
// приватного идентификатора канала равно праву читать канал (СК-29), поэтому
// отказ называет арендатора, а индекс канала — номером в партии. Отменённый
// контекст даёт отказ каждой операции чтения и отметки; испорченные индексы —
// тем двум, что называли канал: LastID разбирает ссылку индекса, а скрипт
// партии проверяет тип ключа индекса до первой записи.
func TestRefusalsDoNotNameChannel(t *testing.T) {
	private := parseID(t, "aa0000000000000000000000000000a1")
	public := parseID(t, "bb0000000000000000000000000000b2")
	rcpt := []channel.Ref{{Private: private, Public: public, HasPublic: true}}
	st := openStress(t, StoreOptions{})
	pr, _ := newTestPresence(t, PresenceOptions{})
	raw := rawClient(t)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, sinceErr := st.Since(canceled, "portal", rcpt, protocol.MessageID{})
	_, lastErr := st.LastID(canceled, "portal", rcpt)
	touchErr := pr.Touch(canceled, "portal", rcpt)
	_, onlineErr := pr.Online(canceled, "portal", rcpt)
	for op, err := range map[string]error{"Since": sinceErr, "LastID": lastErr, "Touch": touchErr, "Online": onlineErr} {
		require.ErrorIsf(t, err, context.Canceled, "%s: отменённый контекст обязан давать отказ с причиной: %v", op, err)
		assertRefusalNamesTenantOnly(t, op, err, "portal", private, public)
	}

	require.NoErrorf(t, raw.ZAdd(t.Context(), st.indexKey("portal-index", indexKey{id: private}),
		goredis.Z{Member: "не mid"}).Err(), "ссылка не вида mid обязана класться в индекс")
	_, err := st.LastID(t.Context(), "portal-index", rcpt)
	require.Errorf(t, err, "ссылка индекса не вида mid обязана давать отказ LastID")
	assertRefusalNamesTenantOnly(t, "LastID, испорченная ссылка", err, "portal-index", private, public)

	require.NoErrorf(
		t,
		raw.Set(t.Context(), st.indexKey("portal-type", indexKey{public: true, id: public}), "мусор", 0).Err(),
		"чужой ключ на месте индекса обязан класться",
	)
	_, err = st.Commit(t.Context(), "portal-type", []push.Draft{commitDraft("сообщение", rcpt...)})
	require.Errorf(t, err, "партия с индексом чужого типа обязана отказать")
	assert.Containsf(t, err.Error(), "BSPUSH-REFUSED", "отказ обязан прийти от проверки до первой записи: %v", err)
	assertRefusalNamesTenantOnly(t, "Commit, индекс чужого типа", err, "portal-type", private, public)
}

// assertRefusalNamesTenantOnly проверяет текст отказа: арендатор назван,
// идентификаторы канала — ни приватный, ни публичный — нет.
func assertRefusalNamesTenantOnly(t *testing.T, op string, err error, tenant string, ids ...channel.ID) {
	t.Helper()
	assert.Containsf(t, err.Error(), `"`+tenant+`"`, "%s: отказ называет арендатора: %v", op, err)
	for _, id := range ids {
		assert.NotContainsf(t, err.Error(), id.Hex(), "%s: отказ не называет идентификатор канала: %v", op, err)
	}
}

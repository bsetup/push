//go:build backends

package redis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
)

// Арендатор, которого убрали из конфигурации, больше не пишет, а его история
// и служебные ключи всё равно уходят: сборщик обходит арендаторов из реестра
// арендаторов сборщика ({gc}), куда их вносит запись, а не из конфигурации,
// и вычёркивает арендатора, когда срок всего записанного им заведомо истёк
// (ADR-0082). Живой арендатор остаётся в реестре, пока пишет.
func TestCollectGarbageCollectsRemovedTenant(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := openStress(t, StoreOptions{Now: clock.Now, MessageTTL: time.Hour, ChannelTTL: time.Hour})
	raw := rawClient(t)
	id := layoutID(t, "aa000000000000000000000000000001")
	ref := channel.Ref{Private: id}

	gone := appendMessage(t, st, "gone", "последнее", 3600, ref)
	appendMessage(t, st, "kept", "первое", 3600, ref)
	listed, err := raw.ZRange(t.Context(), st.tenantsKey(), 0, -1).Result()
	require.NoErrorf(t, err, "реестр арендаторов сборщика обязан читаться")
	assert.ElementsMatchf(t, []string{"gone", "kept"}, listed, "записавший арендатор — в реестре сборщика")

	// Срок истории «gone» вышел, а запись арендатора в реестре ещё свежа:
	// сборщик обходит его и убирает тело и индекс.
	clock.advance(2 * time.Hour)
	appendMessage(t, st, "kept", "второе", 3600, ref)
	removed, err := st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборщик мусора обязан отработать")
	assert.Equalf(t, 2, removed, "протухли первое тело «kept» и последнее тело «gone»")
	for _, key := range []string{
		st.bodyKey("gone", gone.String()), st.indexKey("gone", indexKey{id: id}),
		st.bodyRegistryKey("gone"), st.channelRegistryKey("gone"),
	} {
		n, existsErr := raw.Exists(t.Context(), key).Result()
		require.NoError(t, existsErr)
		assert.Zerof(t, n, "ключ %q убранного арендатора убран сборщиком", key)
	}

	// Запись «gone» в реестре старше срока реестров и интервала отметки:
	// сборщик её вычёркивает, а «kept», писавший позже, остаётся.
	clock.advance(registrySlack + enlistInterval)
	_, err = st.CollectGarbage(t.Context())
	require.NoErrorf(t, err, "сборщик мусора обязан отработать")
	listed, err = raw.ZRange(t.Context(), st.tenantsKey(), 0, -1).Result()
	require.NoError(t, err)
	assert.Equalf(t, []string{"kept"}, listed, "арендатор без записи дольше срока реестров вычеркнут")

	// Вычеркнутый арендатор, заговоривший снова, вносится заново.
	appendMessage(t, st, "gone", "снова", 3600, ref)
	listed, err = raw.ZRange(t.Context(), st.tenantsKey(), 0, -1).Result()
	require.NoError(t, err)
	assert.ElementsMatchf(t, []string{"gone", "kept"}, listed, "заговоривший арендатор снова в реестре")
}

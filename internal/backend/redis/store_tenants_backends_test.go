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
// и реестры сборщика всё равно уходят: сборщик обходит арендаторов, которым
// процесс писал, а не перечень из конфигурации, — пока записанное ими может
// быть живо (ADR-0082). Сроки здесь: message_ttl и channel_ttl по часу.
func TestCollectGarbageCollectsRemovedTenant(t *testing.T) {
	clock := &fixedClock{at: time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)}
	st := openStress(t, StoreOptions{Now: clock.Now, MessageTTL: time.Hour, ChannelTTL: time.Hour})
	raw := rawClient(t)
	id := parseID(t, "aa000000000000000000000000000001")
	ref := channel.Ref{Private: id}

	gone := appendMessage(t, st, "gone", "последнее", 3600, ref)
	appendMessage(t, st, "kept", "первое", 3600, ref)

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
	assert.Equalf(t, []string{"gone", "kept"}, st.writtenTenants(),
		"арендатор, писавший в пределах срока реестров (2 ч), ещё в списке сборщика")
}

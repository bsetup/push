package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
)

// Контрактный набор порта Store, единый для всех драйверов (NFR-10): тот же
// прогон, что у memory, на файле sqlite. Каждый вызов фабрики открывает свой
// файл — этого требует проверка FR-32, где хранилище пересоздают с нуля.
func TestStoreSatisfiesPortContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{
			Now:        o.Now,
			MessageTTL: o.MessageTTL,
			ChannelTTL: o.ChannelTTL,
		})
		require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")
		t.Cleanup(func() { require.NoError(t, st.Close()) })
		return st
	})
}

// Проверка доступности спрашивает саму базу, а не отвечает «всё хорошо» из
// драйвера: иначе /readyz оставался бы зелёным на отобранном файле (NFR-17).
func TestStorePingFollowsDatabaseAvailability(t *testing.T) {
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")

	require.NoErrorf(t, st.Ping(t.Context()), "открытая база обязана считаться доступной")

	require.NoError(t, st.Close())
	require.Errorf(t, st.Ping(t.Context()), "закрытая база доступной считаться не может")
}

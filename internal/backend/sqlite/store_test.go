package sqlite

import (
	"path/filepath"
	"testing"
	"time"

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
			// Контракт проверяет смысл, а не скорость: партия в 10 000 ссылок
			// под -race при параллельном прогоне всего модуля (make
			// test/backends, рядом нагрузка MySQL и PostgreSQL) однажды не
			// уложилась в умолчание 5 с при 0,9 с в одиночку (шаг 23).
			OpTimeout: 30 * time.Second,
		})
		require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")
		t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
		return st
	})
}

// Проверка доступности спрашивает саму базу, а не отвечает «всё хорошо» из
// драйвера: иначе /readyz оставался бы зелёным на отобранном файле (NFR-17).
func TestStorePingFollowsDatabaseAvailability(t *testing.T) {
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")

	require.NoErrorf(t, st.Ping(t.Context()), "открытая база обязана считаться доступной")

	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")
	require.Errorf(t, st.Ping(t.Context()), "закрытая база доступной считаться не может")
}

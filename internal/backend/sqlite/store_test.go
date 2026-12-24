package sqlite

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
)

func TestStoreSatisfiesPortContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
		st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{
			Now:        o.Now,
			MessageTTL: o.MessageTTL,
			ChannelTTL: o.ChannelTTL,
			// Большая партия под -race не укладывается в обычный op_timeout.
			OpTimeout: 30 * time.Second,
		})
		require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")
		t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
		return st
	})
}

func TestStorePingFollowsDatabaseAvailability(t *testing.T) {
	st, err := NewStore(t.Context(), filepath.Join(t.TempDir(), "store.db"), Options{})
	require.NoErrorf(t, err, "хранилище sqlite обязано открываться на временном файле")

	require.NoErrorf(t, st.Ping(t.Context()), "открытая база обязана считаться доступной")

	require.NoErrorf(t, st.Close(), "хранилище обязано закрываться")
	require.Errorf(t, st.Ping(t.Context()), "закрытая база доступной считаться не может")
}

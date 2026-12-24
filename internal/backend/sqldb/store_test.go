//go:build backends

package sqldb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storestress"
	"bsetup-push/internal/backend/storetest"
)

func TestStoreSatisfiesPortContract(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			storetest.Run(t, func(t *testing.T, o storetest.Options) storetest.Store {
				return newTestStore(t, driver, fresh(t), o)
			})
		})
	}
}

// Контрактный набор подменяет часы через Options.Now.
func TestCommitTakesSecondFromDatabaseClock(t *testing.T) {
	for driver, fresh := range liveDialects() {
		t.Run(driver, func(t *testing.T) {
			st := newTestStore(t, driver, fresh(t), storetest.Options{})

			before := time.Now()
			id, err := storestress.Publish(t.Context(), st, "portal-a", "m", 0)
			require.NoErrorf(t, err, "партия без подменённых часов обязана проходить")
			after := time.Now()

			assert.WithinRangef(t, id.Created(), before.Add(-2*time.Second), after.Add(2*time.Second),
				"старшие цифры %s обязаны показывать время сервера СУБД, а не эпоху (ADR-0002)", id)
			assert.Equalf(t, uint64(1), id.Counter(), "счётчик нового арендатора начинается с единицы: выдано %s", id)
		})
	}
}

func newTestStore(t *testing.T, driver, dsn string, o storetest.Options) *Store {
	t.Helper()

	st, err := NewStore(t.Context(), StoreOptions{
		Driver:     driver,
		DSN:        dsn,
		Now:        o.Now,
		MessageTTL: o.MessageTTL,
		ChannelTTL: o.ChannelTTL,
	})
	require.NoErrorf(t, err, "хранилище %s обязано открываться на тестовом пространстве", driver)
	t.Cleanup(func() { require.NoErrorf(t, st.Close(), "хранилище обязано закрываться") })
	return st
}

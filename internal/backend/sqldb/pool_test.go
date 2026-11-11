package sqldb

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Соединение пула пересоздаётся и тогда, когда ни разу не простаивает:
// предел простоя (connMaxIdleTime) занятое соединение не трогает, и после
// переключения СУБД по DNS — старый сервер жив, но только на чтение —
// процесс под нагрузкой держался бы за старый сервер до перезапуска. Время —
// фиктивное (testing/synctest): операция раз в минуту два часа подряд.
func TestPoolRecyclesConnectionThatNeverIdles(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "presence.db")
	synctest.Test(t, func(t *testing.T) {
		db, err := Open(t.Context(), DriverSQLite, dsn, Pool{})
		require.NoErrorf(t, err, "пул обязан открываться")
		for range 120 {
			require.NoErrorf(t, db.PingContext(t.Context()), "операция пула обязана проходить")
			time.Sleep(time.Minute)
		}
		stats := db.Stats()
		require.NoErrorf(t, db.Close(), "пул обязан закрываться")

		assert.Zerof(t, stats.MaxIdleTimeClosed, "соединение, занятое раз в минуту, не простаивает")
		assert.Positivef(t, stats.MaxLifetimeClosed,
			"за два часа без простоя соединение обязано пересоздаваться по сроку жизни: %+v", stats)
	})
}

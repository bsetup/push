package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Простаивающие соединения пула остаются открытыми до предела maxIdleConns:
// database/sql по умолчанию держит два, и волна докачки из десятков читателей
// каждый раз закрывала бы остальные и открывала заново — с прагмами и пустым
// кэшем страниц (СК-344). Пул из трёх соединений держит все три.
func TestPoolKeepsWarmConnectionsAfterBurst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	seed, err := NewStore(t.Context(), path, Options{})
	require.NoErrorf(t, err, "база обязана открываться на временном файле")
	require.NoError(t, seed.Close())

	tests := []struct {
		name string
		open func(t *testing.T, p Pool) *sql.DB
		pool Pool
		want int
	}{
		{"запись, умолчание пула", openWrite(path), Pool{}, maxIdleConns},
		{"запись, малый пул", openWrite(path), Pool{MaxOpenConns: 3}, 3},
		{"чтение, умолчание пула", openRead(path), Pool{}, maxIdleConns},
		{"чтение, малый пул", openRead(path), Pool{MaxOpenConns: 3}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := tt.open(t, tt.pool)

			conns := make([]*sql.Conn, 0, tt.want)
			for range tt.want {
				c, err := db.Conn(t.Context())
				require.NoErrorf(t, err, "соединение пула обязано выдаваться")
				conns = append(conns, c)
			}
			for _, c := range conns {
				require.NoError(t, c.Close())
			}

			stats := db.Stats()
			assert.Equalf(t, tt.want, stats.Idle, "после всплеска из %d соединений пул держит их открытыми", tt.want)
			assert.Zerof(t, stats.MaxIdleClosed, "всплеск в пределах пула не закрывает соединений")
		})
	}
}

func openWrite(path string) func(t *testing.T, p Pool) *sql.DB {
	return func(t *testing.T, p Pool) *sql.DB {
		t.Helper()
		db, err := Open(t.Context(), path, p)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
}

func openRead(path string) func(t *testing.T, p Pool) *sql.DB {
	return func(t *testing.T, p Pool) *sql.DB {
		t.Helper()
		db, err := OpenReadOnly(t.Context(), path, p)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
}

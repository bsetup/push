package sqldb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

func TestTransactionConflictRecognizesOnlyDefiniteRollbacks(t *testing.T) {
	pg := func(code string) error { return &pgconn.PgError{Code: code} }
	my := func(number uint16, state string) error {
		e := &mysql.MySQLError{Number: number}
		copy(e.SQLState[:], state)
		return e
	}
	for _, tc := range []struct {
		driver string
		err    error
		want   bool
	}{
		{DriverPostgres, pg("40001"), true},
		{DriverPostgres, pg("40P01"), true},
		{DriverMySQL, my(1213, "40001"), true},
		{DriverMySQL, my(3101, "40000"), true},
		{DriverMySQL, my(1205, "HY000"), false},
		{DriverMySQL, my(1062, "23000"), false},
		{DriverMySQL, my(3100, "40000"), false},
		{DriverMySQL, my(1290, "HY000"), false},
		{DriverPostgres, pg("23505"), false},
		{DriverPostgres, pg("57014"), false},
		{DriverPostgres, pg("25006"), false},
		{DriverPostgres, pg("40000"), false},
		{DriverMySQL, pg("40001"), false},
		{DriverPostgres, my(1213, "40001"), false},
		{DriverSQLite, pg("40001"), false},
		{DriverPostgres, nil, false},
		{DriverPostgres, io.EOF, false},
		{DriverPostgres, net.ErrClosed, false},
		{DriverPostgres, context.Canceled, false},
		{DriverMySQL, context.DeadlineExceeded, false},
		{DriverPostgres, errors.Join(push.ErrUncertain, pg("40001")), false},
		{DriverPostgres, errors.Join(context.DeadlineExceeded, pg("40001")), false},
		{DriverMySQL, errors.Join(context.Canceled, my(1213, "40001")), false},
		{DriverPostgres, errors.New("40001"), false},
	} {
		assert.Equalf(t, tc.want, transactionConflict(tc.driver, tc.err), "%s, прямой отказ %v", tc.driver, tc.err)
		if tc.err != nil {
			wrapped := fmt.Errorf("фиксация: %w", tc.err)
			assert.Equalf(t, tc.want, transactionConflict(tc.driver, wrapped), "%s, обёрнутый отказ %v", tc.driver, tc.err)
		}
	}
}

func TestCommitRetryWaitHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		start := time.Now()
		go func() { result <- waitCommitRetry(ctx, time.Hour) }()
		synctest.Wait()
		cancel()
		require.ErrorIsf(t, <-result, context.Canceled, "отмена прерывает паузу до новой транзакции")
		require.Equalf(t, start, time.Now(), "отмена не дожидается истечения таймера")
	})
}

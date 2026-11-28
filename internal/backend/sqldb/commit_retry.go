package sqldb

import (
	"context"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"bsetup-push/internal/push"
)

// Только эти ответы подтверждают откат всей транзакции. Например, MySQL
// 1205 по умолчанию откатывает лишь выражение, а SQLSTATE 40000 без номера
// ошибки не доказывает конфликт сертификации Group Replication (ADR-0084).
func transactionConflict(driver string, err error) bool {
	if err == nil || errors.Is(err, push.ErrUncertain) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch driver {
	case DriverPostgres:
		var pg *pgconn.PgError
		return errors.As(err, &pg) && (pg.Code == "40001" || pg.Code == "40P01")
	case DriverMySQL:
		var my *mysql.MySQLError
		return errors.As(err, &my) && (my.Number == 1213 || my.Number == 3101)
	default:
		return false
	}
}

func waitCommitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}

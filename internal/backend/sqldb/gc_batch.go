package sqldb

import (
	"context"
	"database/sql"
	"time"

	"bsetup-push/internal/protocol"
)

func (s *Store) candidates(ctx context.Context, width int, query string, args ...any) ([][]any, error) {
	ctx, cancel := context.WithTimeout(ctx, gcBatchTimeout)
	defer cancel()

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out [][]any
	for rows.Next() {
		row := make([]any, width)
		ptrs := make([]any, width)
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) boundary(ctx context.Context, dst any, query string, limit any) (full bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, gcBatchTimeout)
	defer cancel()

	var n int
	if err := s.db.QueryRowContext(ctx, query, limit, gcBatch).Scan(&n, dst); err != nil {
		return false, err
	}
	return n == gcBatch, nil
}

func (s *Store) deleteUpTo(ctx context.Context, stage, stmt string, bound any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, gcBatchTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.bind(stmt), bound)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	s.hold(stage, "")
	return int(n), tx.Commit()
}

func (s *Store) hold(stage, channel string) {
	if s.gcHold != nil {
		s.gcHold(stage, channel)
	}
}

// MySQL отдаёт текст байтами, PostgreSQL — строкой.
func text(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	s, _ := v.(string)
	return s
}

func horizon(at time.Time) (string, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

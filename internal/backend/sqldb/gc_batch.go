package sqldb

import (
	"context"
	"database/sql"
	"time"

	"bsetup-push/internal/protocol"
)

// Порции сборщика мусора (ADR-0036): выборка кандидатов и границы порции
// неблокирующим чтением, удаление короткой транзакцией READ COMMITTED. Правила
// сборщика — в gc.go.

// candidates читает порцию ключей обычным, неблокирующим чтением: строка —
// значения колонок ключа в порядке запроса.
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

// boundary находит границу порции — наибольшее значение среди gcBatch
// первых по индексу — обычным, неблокирующим чтением: чужая незафиксированная
// строка ему не видна и не помеха. Пустая выборка — граница NULL, удалять
// нечего, и холостой проход не исполняет ни одного DELETE. full — порция
// полная, и за ней может быть следующая.
func (s *Store) boundary(ctx context.Context, dst any, query string, limit any) (full bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, gcBatchTimeout)
	defer cancel()

	var n int
	if err := s.db.QueryRowContext(ctx, query, limit, gcBatch).Scan(&n, dst); err != nil {
		return false, err
	}
	return n == gcBatch, nil
}

// deleteUpTo удаляет порцию одной короткой транзакцией READ COMMITTED и
// отвечает, сколько удалено.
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

// hold — шов теста внутри открытой транзакции сборщика (gcHold); channel —
// канал, чью строку реестра транзакция удаляет, на стадии «каналы».
func (s *Store) hold(stage, channel string) {
	if s.gcHold != nil {
		s.gcHold(stage, channel)
	}
}

// text — строковое значение колонки, прочитанной в any: MySQL отдаёт текст
// байтами, PostgreSQL — строкой.
func text(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	s, _ := v.(string)
	return s
}

// horizon — mid начала указанной секунды в том виде, в каком он лежит в
// колонке: граница диапазонного запроса сборщика мусора (ADR-0008). До эпохи
// Unix границы не существует — тогда чистить нечего и правило пропускается.
func horizon(at time.Time) (string, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

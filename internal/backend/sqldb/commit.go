package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

var errNoCounter = errors.New("строки счётчика нет")

// reserveStatement удерживает секунду при переводе часов назад (ADR-0002);
// без переданного времени используются общие часы сервера СУБД.
func (s *Store) reserveStatement() string {
	return `UPDATE counters SET last_sec = ` + s.d.greatest + `(last_sec, COALESCE(?, ` + s.d.clock + `)),
		counter = counter + ? WHERE tenant = ?`
}

// Commit держит блокировку счётчика до фиксации: следующий mid выдаётся
// только после того, как предыдущая партия становится видна (ADR-0040).
func (s *Store) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	if len(drafts) == 0 {
		return nil, nil
	}
	keys, err := draftKeys(drafts)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()

	const maxAttempts = 3
	bootstrapped := false
	for attempt := 1; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ids, err := s.commit(ctx, tenant, drafts, keys)
		if !bootstrapped && errors.Is(err, errNoCounter) {
			// InnoDB блокирует промежуток отсутствующей строки; вставка после отката
			// предотвращает взаимную блокировку при первом счётчике.
			_, err = s.db.ExecContext(ctx, s.d.bind(s.freshCounterStatement()), tenant, s.midSecond())
			if err == nil {
				bootstrapped = true
				continue
			}
			err = fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		if bootstrapped && errors.Is(err, errNoCounter) {
			return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		if err == nil || attempt == maxAttempts || !transactionConflict(s.d.name, err) {
			return ids, err
		}
		if err := waitCommitRetry(ctx, time.Duration(attempt)*10*time.Millisecond); err != nil {
			return nil, err
		}
		attempt++
	}
}

func (s *Store) commit(
	ctx context.Context,
	tenant string,
	drafts []push.Draft,
	keys [][]indexKey,
) ([]protocol.MessageID, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = tx.Rollback() }()

	sec, last, err := s.reserve(ctx, tx, tenant, len(drafts))
	if err != nil {
		return nil, err
	}
	ids, err := protocol.IssueRange(sec, last-int64(len(drafts))+1, len(drafts))
	if err != nil {
		return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	rows, err := s.rows(ids, drafts, keys)
	if err != nil {
		return nil, err
	}
	if err := s.insert(ctx, tx, tenant, rows); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		if transactionConflict(s.d.name, err) {
			return nil, fmt.Errorf("фиксация партии арендатора %q: %w", tenant, err)
		}
		return nil, fmt.Errorf("%w: фиксация партии арендатора %q: %w", push.ErrUncertain, tenant, err)
	}
	return ids, nil
}

func (s *Store) reserve(ctx context.Context, tx *sql.Tx, tenant string, n int) (sec, last int64, err error) {
	if s.d.returning {
		err = tx.QueryRowContext(ctx, s.d.bind(s.reserveStatement()+` RETURNING last_sec, counter`),
			s.midSecond(), n, tenant).Scan(&sec, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, errNoCounter
		}
		if err != nil {
			return 0, 0, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		return sec, last, nil
	}

	res, err := tx.ExecContext(ctx, s.d.bind(s.reserveStatement()), s.midSecond(), n, tenant)
	if err != nil {
		return 0, 0, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	// Счётчик всегда растёт, поэтому ноль затронутых строк означает его отсутствие.
	switch affected, affErr := res.RowsAffected(); {
	case affErr != nil:
		return 0, 0, fmt.Errorf("выдача mid арендатору %q: %w", tenant, affErr)
	case affected == 0:
		return 0, 0, errNoCounter
	}
	if err := tx.QueryRowContext(ctx,
		s.d.bind(`SELECT last_sec, counter FROM counters WHERE tenant = ?`), tenant,
	).Scan(&sec, &last); err != nil {
		return 0, 0, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return sec, last, nil
}

// freshCounterStatement сдвигает секунду вперёд, чтобы после очистки базы
// mid не оказался меньше уже выданного курсора (FR-32).
func (s *Store) freshCounterStatement() string {
	return `INSERT INTO counters (tenant, last_sec, counter) VALUES (?, COALESCE(?, ` + s.d.clock + `) + 1, 0)` +
		s.d.ignore("tenant")
}

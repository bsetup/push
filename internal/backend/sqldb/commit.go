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

// Партия Commit (ADR-0040): выдача n mid и запись всех сообщений со сроком
// одной транзакцией. Строки партии — в commit_rows.go.

// errNoCounter — строки счётчика арендатора ещё нет. Ошибка внутренняя: её
// видит только Commit, и означает она «заведи строку и повтори».
var errNoCounter = errors.New("строки счётчика нет")

// reserveStatement — приращение счётчика арендатора на размер партии.
// Наибольшее из last_sec и часов защищает от перевода часов назад (FR-32, см.
// push.Store.Commit): секундная часть замирает на предыдущем максимуме,
// монотонность держит счётчик (ADR-0002). COALESCE выбирает часы: NULL в
// аргументе означает «возьми свои», и тогда время приходит от сервера СУБД,
// одного на весь кластер.
func (s *Store) reserveStatement() string {
	return `UPDATE counters SET last_sec = ` + s.d.greatest + `(last_sec, COALESCE(?, ` + s.d.clock + `)),
		counter = counter + ? WHERE tenant = ?`
}

// Commit выдаёт партии последовательные mid и записывает её сообщения одной
// транзакцией. Строка счётчика заблокирована до фиксации, поэтому партия
// соседнего процесса получает mid только после того, как эта стала видна
// целиком: читатель не видит mid k без всех меньших. Отказ любого выражения
// откатывает и записи, и счётчик. Подтверждённый конфликт допускает повтор
// всей транзакции в пределах срока операции (ADR-0084); иной отказ COMMIT —
// push.ErrUncertain: ответ мог потеряться уже после фиксации.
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
			// У InnoDB UPDATE отсутствующей строки блокирует промежуток.
			// Создаём строку после отката партии, иначе два процесса могут
			// встретиться крест-накрест на вставке первого счётчика.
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

// commit — одна транзакция партии.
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
	// Исчерпанный счётчик (ADR-0020) — отказ: транзакция откатывается, и
	// следующая попытка упрётся в тот же предел.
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

// reserve приращает счётчик на n внутри транзакции и отдаёт выданную секунду и
// последнее значение счётчика. Диалект с RETURNING делает это одним
// выражением; остальным чтение идёт вторым запросом той же транзакции — она
// видит своё приращение, а не чужое.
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
	// Счётчик растёт на каждой партии, поэтому «ни одной затронутой строки»
	// означает только одно: строки ещё нет.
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

// freshCounterStatement заводит строку счётчика на секунду вперёд: база,
// очищенная в ту же секунду, что и последняя выдача, иначе выдала бы mid
// меньше уже разосланных курсоров (FR-32, см. push.Store.Commit). Счётчик
// начинается с нуля: приращение партии выдаст ей значения с единицы.
func (s *Store) freshCounterStatement() string {
	return `INSERT INTO counters (tenant, last_sec, counter) VALUES (?, COALESCE(?, ` + s.d.clock + `) + 1, 0)` +
		s.d.ignore("tenant")
}

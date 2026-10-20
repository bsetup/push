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
// max(last_sec, часы) — защита от перевода часов назад: секундная часть
// замирает на предыдущем максимуме, монотонность держит счётчик (ADR-0002,
// FR-32). COALESCE выбирает часы: NULL в аргументе означает «возьми свои», и
// тогда время приходит от сервера СУБД, одного на весь кластер.
func (s *Store) reserveStatement() string {
	return `UPDATE counters SET last_sec = ` + s.d.greatest + `(last_sec, COALESCE(?, ` + s.d.clock + `)),
		counter = counter + ? WHERE tenant = ?`
}

// Commit выдаёт партии последовательные mid и записывает её сообщения одной
// транзакцией. Строка счётчика заблокирована до фиксации, поэтому партия
// соседнего процесса получает mid только после того, как эта стала видна
// целиком: читатель не видит mid k без всех меньших. Отказ любого выражения
// откатывает и записи, и счётчик; отказ самой фиксации — ErrUncertain: ответ
// на COMMIT мог потеряться после того, как он прошёл.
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

	ids, err := s.commit(ctx, tenant, drafts, keys)
	if errors.Is(err, errNoCounter) {
		// Первая партия арендатора. Строка счётчика заводится отдельным
		// выражением вне транзакции партии: у InnoDB UPDATE отсутствующей
		// строки внутри транзакции берёт блокировку промежутка, и две первые
		// партии двух процессов встретились бы крест-накрест на вставке.
		// Строку, заведённую соседом, вставка пропускает.
		if _, cerr := s.db.ExecContext(ctx, s.d.bind(s.freshCounterStatement()), tenant, s.midSecond()); cerr != nil {
			return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, cerr)
		}
		ids, err = s.commit(ctx, tenant, drafts, keys)
	}
	return ids, err
}

// commit — одна транзакция партии.
func (s *Store) commit(ctx context.Context, tenant string, drafts []push.Draft, keys [][]indexKey) ([]protocol.MessageID, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = tx.Rollback() }()

	sec, last, err := s.reserve(ctx, tx, tenant, len(drafts))
	if err != nil {
		return nil, err
	}
	ids, err := issue(tenant, sec, last, len(drafts))
	if err != nil {
		return nil, err
	}
	rows, err := s.rows(ids, drafts, keys)
	if err != nil {
		return nil, err
	}
	if err := s.insert(ctx, tx, tenant, rows); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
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
	// означает ровно одно: строки ещё нет.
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
// меньше уже разосланных курсоров (П5-06, FR-32). Счётчик — с нуля:
// приращение партии выдаст ей значения с единицы.
func (s *Store) freshCounterStatement() string {
	return `INSERT INTO counters (tenant, last_sec, counter) VALUES (?, COALESCE(?, ` + s.d.clock + `) + 1, 0)` +
		s.d.ignore("tenant")
}

// issue собирает mid партии из выданной секунды и последнего значения
// счётчика. Исчерпанный счётчик (ADR-0020) — отказ: транзакция откатывается,
// и следующая попытка упрётся в тот же предел, а не выдаст испорченный mid.
func issue(tenant string, sec, last int64, n int) ([]protocol.MessageID, error) {
	first := last - int64(n) + 1
	if first < 1 {
		return nil, fmt.Errorf("счётчик арендатора %q испорчен: %d", tenant, last)
	}
	ids := make([]protocol.MessageID, n)
	for i := range ids {
		id, err := protocol.NewMessageID(time.Unix(sec, 0), uint64(first)+uint64(i)) //nolint:gosec // first проверен выше: положителен
		if err != nil {
			return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		ids[i] = id
	}
	return ids, nil
}

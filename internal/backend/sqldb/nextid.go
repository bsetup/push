package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
)

// Выдача mid (ADR-0002): счётчик арендатора и секунда сервера одной атомарной
// операцией. Сборка драйвера — в store.go, запись сообщения — в append.go.

// errNoCounter — строки счётчика арендатора ещё нет. Ошибка внутренняя: её
// видит только NextID, и означает она «заведи строку и повтори».
var errNoCounter = errors.New("строки счётчика нет")

// bumpStatement — приращение счётчика арендатора. max(last_sec, часы) — защита
// от перевода часов назад: секундная часть замирает на предыдущем максимуме, а
// монотонность держит счётчик (ADR-0002, FR-32). COALESCE выбирает часы: NULL
// в аргументе означает «возьми свои», и тогда время приходит от сервера СУБД,
// одного на весь кластер.
func (s *Store) bumpStatement() string {
	return `UPDATE counters SET last_sec = ` + s.d.greatest + `(last_sec, COALESCE(?, ` + s.d.clock + `)),
		counter = counter + 1 WHERE tenant = ?`
}

// NextID выдаёт очередной идентификатор арендатора (ADR-0002).
func (s *Store) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return protocol.MessageID{}, err
	}
	defer cancel()

	sec, counter, err := s.bumpCounter(ctx, tenant)
	if errors.Is(err, errNoCounter) {
		// Первое сообщение арендатора: строка счётчика заводится нулями и тут
		// же приращается. Гонка двух процессов на этом месте безопасна —
		// вставка пропускается, если строку успел завести сосед, а секунду и
		// счётчик всё равно выдаёт приращение.
		if err = s.createCounter(ctx, tenant); err != nil {
			return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
		}
		sec, counter, err = s.bumpCounter(ctx, tenant)
	}
	if err != nil {
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	if counter < 0 {
		return protocol.MessageID{}, fmt.Errorf("счётчик арендатора %q испорчен: %d", tenant, counter)
	}

	id, err := protocol.NewMessageID(time.Unix(sec, 0), uint64(counter))
	if err != nil {
		// Счётчик арендатора исчерпан. Испорченный mid хуже отказа: он сломал
		// бы докачку у всех клиентов арендатора разом, поэтому отказываем
		// явно и счётчик не откатываем — следующая попытка обязана упереться
		// в тот же предел.
		return protocol.MessageID{}, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	return id, nil
}

// bumpCounter приращает счётчик и отдаёт выданную пару. Диалект с RETURNING
// делает это одним выражением, поэтому оно атомарно само по себе; остальным
// нужна транзакция: строку держит блокировка UPDATE до фиксации, и чтение
// внутри той же транзакции видит именно своё приращение, а не чужое.
func (s *Store) bumpCounter(ctx context.Context, tenant string) (sec, counter int64, err error) {
	if s.d.returning {
		err = s.db.QueryRowContext(ctx,
			s.d.bind(s.bumpStatement()+` RETURNING last_sec, counter`), s.midSecond(), tenant,
		).Scan(&sec, &counter)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, errNoCounter
		}
		if err != nil {
			return 0, 0, err
		}
		return sec, counter, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.bind(s.bumpStatement()), s.midSecond(), tenant)
	if err != nil {
		return 0, 0, err
	}
	// Счётчик растёт на каждой выдаче, поэтому «ни одной затронутой строки»
	// означает ровно одно: строки ещё нет.
	switch affected, affErr := res.RowsAffected(); {
	case affErr != nil:
		return 0, 0, affErr
	case affected == 0:
		return 0, 0, errNoCounter
	}

	if err = tx.QueryRowContext(ctx,
		s.d.bind(`SELECT last_sec, counter FROM counters WHERE tenant = ?`), tenant,
	).Scan(&sec, &counter); err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return sec, counter, nil
}

// createCounter заводит строку счётчика нулями.
func (s *Store) createCounter(ctx context.Context, tenant string) error {
	_, err := s.db.ExecContext(ctx,
		s.d.bind(`INSERT INTO counters (tenant, last_sec, counter) VALUES (?, 0, 0)`+s.d.ignore("tenant")), tenant)
	return err
}

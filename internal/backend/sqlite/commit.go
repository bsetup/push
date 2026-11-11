package sqlite

import (
	"context"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// reserveStatement — выдача партии mid одним выражением: счётчик растёт на
// размер партии, секунда — max(last_sec, часы), чтобы перевод часов назад не
// дал значения меньше уже выданного (ADR-0002, FR-32). Свежий счётчик
// заводится на секунду вперёд: база, очищенная в ту же секунду, что и
// последняя выдача, иначе выдала бы mid меньше уже разосланных курсоров
// (П5-06). Параметры: арендатор, часы + 1, размер партии, часы.
const reserveStatement = `
	INSERT INTO counters (tenant, last_sec, counter) VALUES (?, ?, ?)
	ON CONFLICT (tenant) DO UPDATE SET
		last_sec = max(counters.last_sec, ?),
		counter  = counters.counter + excluded.counter
	RETURNING last_sec, counter`

// Commit выдаёт партии последовательные mid и записывает её сообщения одной
// транзакцией: читатель видит партию целиком или не видит вовсе, а отказ на
// любом сообщении откатывает и записи, и счётчик (ADR-0040). Сообщения без
// срока (FR-28) и без получателей mid получают, а в историю не попадают.
//
// Тело вставляется без «пропустить, если есть»: mid только что выдан, и
// совпадение с уже лежащей строкой означает откатившийся счётчик — молча
// оставить чужое тело под новым mid хуже, чем отказать.
func (s *Store) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	if len(drafts) == 0 {
		return nil, nil
	}
	keys, err := draftKeys(drafts)
	if err != nil {
		return nil, err
	}

	release, err := s.write(ctx)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer release()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = tx.Rollback() }()

	now := s.now().Unix()
	var sec, last int64
	if err = tx.QueryRowContext(ctx, reserveStatement, tenant, now+1, len(drafts), now).Scan(&sec, &last); err != nil {
		return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}
	// Исчерпанный счётчик (ADR-0020) — отказ: транзакция откатывается, и
	// следующая попытка упрётся в тот же предел.
	ids, err := protocol.IssueRange(sec, last-int64(len(drafts))+1, len(drafts))
	if err != nil {
		return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}

	// Операторы подготовлены в tx и закрылись бы вместе с ней; явное закрытие
	// не оставляет этого на неявном правиле database/sql (СК-16).
	bodies, err := tx.PrepareContext(ctx, `INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = bodies.Close() }()
	// OR IGNORE — семантика множества, как у ZADD оригинала: канал, названный
	// получателем дважды, не получает второй ссылки.
	refs, err := tx.PrepareContext(
		ctx,
		`INSERT OR IGNORE INTO channel_index (tenant, public, channel, mid) VALUES (?, ?, ?, ?)`,
	)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = refs.Close() }()
	for i, d := range drafts {
		if d.Message.GetExpiry() == 0 || len(keys[i]) == 0 {
			continue
		}
		// Срок — под потолком message_ttl (FR-29), отсчёт — от секунд mid.
		expiry := min(d.Message.GetExpiry(), s.messageTTLSeconds)
		body, err := protocol.EncodeIssued(ids[i], d.Message, expiry)
		if err != nil {
			return nil, err
		}
		expiresAt := ids[i].Created().Add(time.Duration(expiry) * time.Second).Unix()
		mid := ids[i].String()
		if _, err := bodies.ExecContext(ctx, tenant, mid, body, expiresAt); err != nil {
			return nil, fmt.Errorf("запись тела сообщения %s: %w", mid, err)
		}
		for _, k := range keys[i] {
			if _, err := refs.ExecContext(ctx, tenant, k.public, k.channel, mid); err != nil {
				return nil, fmt.Errorf("запись ссылки на сообщение %s арендатора %q: %w", mid, tenant, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("фиксация партии арендатора %q: %w", tenant, err)
	}
	return ids, nil
}

// draftKeys раскладывает получателей каждого черновика по ключам индекса до
// начала транзакции: ошибка вызывающего кода не должна стоить ей очереди
// записи. Копия есть у каждого драйвера: ключ индекса у каждого свой, а
// общего пакета под backend/ раскладка не допускает (docs/development.md §3).
func draftKeys(drafts []push.Draft) ([][]indexKey, error) {
	keys := make([][]indexKey, len(drafts))
	for i, d := range drafts {
		if d.Message == nil {
			return nil, fmt.Errorf("черновик №%d партии без сообщения", i+1)
		}
		k, err := indexKeys(d.Rcpt)
		if err != nil {
			return nil, fmt.Errorf("черновик №%d партии: %w", i+1, err)
		}
		keys[i] = k
	}
	return keys, nil
}

package sqlite

import (
	"context"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Новый счётчик на секунду впереди защищает курсоры после очистки (FR-32).
const reserveStatement = `
	INSERT INTO counters (tenant, last_sec, counter) VALUES (?, ?, ?)
	ON CONFLICT (tenant) DO UPDATE SET
		last_sec = max(counters.last_sec, ?),
		counter  = counters.counter + excluded.counter
	RETURNING last_sec, counter`

// Совпадение mid означает откат счётчика: чужое тело нельзя оставлять.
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
	ids, err := protocol.IssueRange(sec, last-int64(len(drafts))+1, len(drafts))
	if err != nil {
		return nil, fmt.Errorf("выдача mid арендатору %q: %w", tenant, err)
	}

	bodies, err := tx.PrepareContext(ctx, `INSERT INTO messages (tenant, mid, body, expires_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return nil, fmt.Errorf("запись партии арендатора %q: %w", tenant, err)
	}
	defer func() { _ = bodies.Close() }()
	// OR IGNORE воспроизводит семантику множества ZADD.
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

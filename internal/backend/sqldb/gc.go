package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// gcBatchTimeout отдельно от op_timeout: медленная уборка иначе повторяется.
const gcBatchTimeout = 30 * time.Second

// Крупная порция задерживает вставки из-за сброса страниц InnoDB.
const gcBatch = 1000

func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	// До подготовки базы таблиц сборщика может не быть.
	_, cancel, err := s.begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	cancel()
	now := s.now()

	removed, err := s.collectBodies(ctx, now.Unix())
	if err != nil {
		return removed, fmt.Errorf("удаление протухших сообщений: %w", err)
	}
	if h, ok := horizon(now.Add(-s.messageTTL)); ok {
		if err := s.collectRefs(ctx, h); err != nil {
			return removed, fmt.Errorf("удаление протухших ссылок индекса: %w", err)
		}
	}
	if h, ok := horizon(now.Add(-s.channelTTL)); ok {
		if err := s.collectChannels(ctx, h); err != nil {
			return removed, fmt.Errorf("удаление индексов каналов без активности: %w", err)
		}
	}
	return removed, nil
}

// Одинаковый срок может расширить порцию за границу выборки.
func (s *Store) collectBodies(ctx context.Context, deadline int64) (int, error) {
	removed := 0
	for {
		var bound sql.NullInt64
		full, err := s.boundary(ctx, &bound, s.d.bind(
			`SELECT count(*), max(expires_at) FROM (
				SELECT expires_at FROM messages WHERE expires_at <= ? ORDER BY expires_at LIMIT ?) AS portion`), deadline)
		if err != nil || !bound.Valid {
			return removed, err
		}
		gone, err := s.deleteUpTo(ctx, "тела", `DELETE FROM messages WHERE expires_at <= ?`, bound.Int64)
		removed += gone
		if err != nil || !full {
			return removed, err
		}
	}
}

func (s *Store) collectRefs(ctx context.Context, horizon string) error {
	for {
		var bound sql.NullString
		full, err := s.boundary(ctx, &bound, s.d.bind(
			`SELECT count(*), max(mid) FROM (
				SELECT mid FROM channel_index WHERE mid < ? ORDER BY mid LIMIT ?) AS portion`), horizon)
		if err != nil || !bound.Valid {
			return err
		}
		_, err = s.deleteUpTo(ctx, "ссылки", `DELETE FROM channel_index WHERE mid <= ?`, bound.String)
		if err != nil || !full {
			return err
		}
	}
}

// Порядок блокировок совпадает с публикацией (commit_rows.go).
func (s *Store) collectChannels(ctx context.Context, horizon string) error {
	for {
		keys, err := s.candidates(ctx, 3, s.d.bind(
			`SELECT tenant, public, channel FROM channel_activity WHERE last_mid < ? ORDER BY last_mid LIMIT ?`),
			horizon, gcBatch)
		if err != nil || len(keys) == 0 {
			return err
		}
		if s.gcPause != nil {
			channels := make([]string, len(keys))
			for i, key := range keys {
				channels[i] = text(key[2])
			}
			s.gcPause(channels)
		}
		dropped := 0
		for _, key := range keys {
			gone, err := s.dropChannel(ctx, key, horizon)
			if err != nil {
				return err
			}
			dropped += gone
		}
		// Без удаления та же полная порция выбиралась бы бесконечно.
		if len(keys) < gcBatch || dropped == 0 {
			return nil
		}
	}
}

func (s *Store) dropChannel(ctx context.Context, key []any, horizon string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, gcBatchTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.bind(
		`DELETE FROM channel_activity WHERE tenant = ? AND public = ? AND channel = ? AND last_mid < ?`),
		append(key[:3:3], horizon)...)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		// Канал мог ожить после выборки; его ссылки трогать нельзя.
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, s.d.bind(
		`DELETE FROM channel_index WHERE tenant = ? AND public = ? AND channel = ? AND mid < ?`),
		append(key[:3:3], horizon)...); err != nil {
		return 0, err
	}
	s.hold("каналы", text(key[2]))
	return 1, tx.Commit()
}

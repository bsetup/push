package sqldb

import (
	"context"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
)

// CollectGarbage удаляет протухшее и возвращает число удалённых тел сообщений
// (ADR-0008). Три правила, каждое опирается на то, что старшие цифры mid —
// реальное время создания:
//
//   - тело живёт ровно свой expiry;
//   - ссылки старше message_ttl уходят диапазоном по mid — тела за ними уже
//     не существует, потому что expiry ограничен тем же потолком;
//   - индекс канала, в который дольше channel_ttl никто не писал, уходит
//     целиком. TTL индекса при этом продлевается активностью — в отличие от
//     оригинала, который его не продлевал и раз в сутки терял историю
//     активного канала разом.
//
// Всё тремя выражениями в одной транзакции: половинчатая уборка оставила бы
// ссылки на удалённые тела.
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	now := s.now()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("сборка мусора: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, s.d.bind(`DELETE FROM messages WHERE expires_at <= ?`), now.Unix())
	if err != nil {
		return 0, fmt.Errorf("удаление протухших сообщений: %w", err)
	}
	removed, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("удаление протухших сообщений: %w", err)
	}

	if horizon, ok := horizon(now.Add(-s.messageTTL)); ok {
		if _, err := tx.ExecContext(ctx,
			s.d.bind(`DELETE FROM channel_index WHERE mid < ?`), horizon); err != nil {
			return 0, fmt.Errorf("удаление протухших ссылок индекса: %w", err)
		}
	}
	if horizon, ok := horizon(now.Add(-s.channelTTL)); ok {
		// Производная таблица вокруг подзапроса нужна MySQL: удалять из
		// таблицы, которая читается в подзапросе того же выражения, он не даёт
		// (ошибка 1093), а материализованная выборка это ограничение снимает.
		// Остальным диалектам обёртка безразлична.
		if _, err := tx.ExecContext(ctx, s.d.bind(
			`DELETE FROM channel_index WHERE (tenant, public, channel) IN (
				SELECT tenant, public, channel FROM (
					SELECT tenant, public, channel FROM channel_index
					 GROUP BY tenant, public, channel HAVING max(mid) < ?) AS stale)`),
			horizon); err != nil {
			return 0, fmt.Errorf("удаление индексов каналов без активности: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("фиксация сборки мусора: %w", err)
	}
	return int(removed), nil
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

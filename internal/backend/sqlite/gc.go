package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"bsetup-push/internal/protocol"
)

// defaultGCPortion — сколько строк удаляет одна порция сборщика мусора. Порция
// идёт одним выражением под очередью записи, и публикация, пришедшая посреди
// большой уборки, ждёт одну порцию, а не весь проход.
const defaultGCPortion = 1000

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
// Сборщик пишет в тот же файл, что и публикации, и встаёт в ту же очередь
// записи — но порциями, каждая в срок операции хранилища (шаг 23): до него
// проход шёл одной транзакцией под очередью без срока, и большая уборка
// держала публикации. Порции независимы: ссылка, пережившая тело между
// порциями, безвредна — Since пропускает ссылку без тела, как и ссылку на
// протухшее (ADR-0008); тела поэтому удаляются раньше ссылок.
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	now := s.now()

	removed, err := s.collectPortions(ctx,
		`DELETE FROM messages WHERE rowid IN (SELECT rowid FROM messages WHERE expires_at <= ? LIMIT ?)`, now.Unix())
	if err != nil {
		return int(removed), fmt.Errorf("удаление протухших сообщений: %w", err)
	}
	if horizon, ok := horizon(now.Add(-s.messageTTL)); ok {
		if err := s.dropStaleRefs(ctx, horizon); err != nil {
			return int(removed), fmt.Errorf("удаление протухших ссылок индекса: %w", err)
		}
	}
	if horizon, ok := horizon(now.Add(-s.channelTTL)); ok {
		if err := s.dropIdleChannels(ctx, horizon); err != nil {
			return int(removed), fmt.Errorf("удаление индексов каналов без активности: %w", err)
		}
	}
	return int(removed), nil
}

// collectPortions исполняет выражение удаления порциями по gcPortion строк,
// пока порция не выйдет неполной, и возвращает число удалённых строк. Годится
// там, где протухшее находится по индексу (тела — по expires_at): неполная
// последняя порция тогда тоже дешёвая.
func (s *Store) collectPortions(ctx context.Context, stmt string, arg any) (int64, error) {
	var total int64
	for {
		n, err := s.portion(ctx, func(ctx context.Context) (int64, error) {
			res, err := s.db.ExecContext(ctx, stmt, arg, s.gcPortion)
			if err != nil {
				return 0, err
			}
			return res.RowsAffected()
		})
		total += n
		if err != nil || n < int64(s.gcPortion) {
			return total, err
		}
		s.paused()
	}
}

// dropStaleRefs удаляет ссылки индекса старше горизонта message_ttl окнами
// rowid по gcPortion строк: каждая порция под очередью записи смотрит не
// больше окна, а таблицу проходит весь проход целиком, но по частям.
//
// Отдельного индекса по mid у channel_index нет сознательно: он стоил бы
// вставки на каждую ссылку каждой публикации (замер шага 23 — около 6 %
// доставки на sqlite). Без него поиск протухшего выражением «mid < горизонта
// LIMIT n» на последней, неполной порции просматривал всю таблицу под
// очередью: на миллионе ссылок публикация ждала около 70 мс, на пяти
// миллионах — 350 мс, и отказ такой порции по сроку операции обрывал проход
// раньше уборки каналов без активности (круг исправлений 1 шага 23). Ссылки,
// записанные после начала прохода, лежат за последним окном — они свежие.
func (s *Store) dropStaleRefs(ctx context.Context, horizon string) error {
	first, last, err := s.refSpan(ctx)
	if err != nil || last < first {
		return err
	}
	window := int64(s.gcPortion)
	for from := first; from <= last; from += window {
		if _, err = s.portion(ctx, func(ctx context.Context) (int64, error) {
			res, execErr := s.db.ExecContext(ctx,
				`DELETE FROM channel_index WHERE rowid >= ? AND rowid < ? AND mid < ?`, from, from+window, horizon)
			if execErr != nil {
				return 0, execErr
			}
			return res.RowsAffected()
		}); err != nil {
			return err
		}
		s.paused()
	}
	return nil
}

// refSpan — наименьший и наибольший rowid индекса; у пустой таблицы — пустой
// диапазон.
func (s *Store) refSpan(ctx context.Context) (first, last int64, err error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	var lo, hi sql.NullInt64
	if err = s.db.QueryRowContext(ctx, `SELECT min(rowid), max(rowid) FROM channel_index`).Scan(&lo, &hi); err != nil {
		return 0, 0, err
	}
	if !lo.Valid {
		return 0, -1, nil
	}
	return lo.Int64, hi.Int64, nil
}

// dropIdleChannels удаляет индексы каналов без активности дольше channel_ttl.
// Кандидаты выбираются вне очереди записи — чтение файлу WAL писателей не
// держит, — а удаляются порцией под очередью, с перепроверкой: канал, в
// который успели написать между выборкой и удалением, остаётся.
func (s *Store) dropIdleChannels(ctx context.Context, horizon string) error {
	for {
		idle, err := s.idleChannels(ctx, horizon)
		if err != nil || len(idle) == 0 {
			return err
		}
		s.paused()
		n, err := s.portion(ctx, func(ctx context.Context) (int64, error) {
			tx, txErr := s.db.BeginTx(ctx, nil)
			if txErr != nil {
				return 0, txErr
			}
			defer func() { _ = tx.Rollback() }()
			var dropped int64
			for _, c := range idle {
				res, execErr := tx.ExecContext(ctx,
					`DELETE FROM channel_index WHERE tenant = ? AND public = ? AND channel = ?
					   AND (SELECT max(mid) FROM channel_index WHERE tenant = ? AND public = ? AND channel = ?) < ?`,
					c.tenant, c.public, c.channel, c.tenant, c.public, c.channel, horizon)
				if execErr != nil {
					return 0, execErr
				}
				n, affErr := res.RowsAffected()
				if affErr != nil {
					return 0, affErr
				}
				dropped += n
			}
			return dropped, tx.Commit()
		})
		if err != nil || n == 0 || len(idle) < s.gcPortion {
			return err
		}
		s.paused()
	}
}

// idleKey — индекс одного канала.
type idleKey struct {
	tenant  string
	public  int
	channel string
}

// idleChannels — до gcPortion каналов, чей последний mid старше горизонта.
func (s *Store) idleChannels(ctx context.Context, horizon string) ([]idleKey, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	rows, err := s.db.QueryContext(ctx,
		`SELECT tenant, public, channel FROM channel_index
		  GROUP BY tenant, public, channel HAVING max(mid) < ? LIMIT ?`, horizon, s.gcPortion)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []idleKey
	for rows.Next() {
		var k idleKey
		if err := rows.Scan(&k.tenant, &k.public, &k.channel); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// portion исполняет одну порцию удаления под очередью записи в срок операции
// хранилища.
func (s *Store) portion(ctx context.Context, do func(context.Context) (int64, error)) (int64, error) {
	ctx, cancel := s.op(ctx)
	defer cancel()
	release, err := s.write(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	return do(ctx)
}

// paused зовёт шов теста между порциями и между выборкой каналов без
// активности и их удалением — очередь записи в этот момент свободна.
func (s *Store) paused() {
	if s.gcPause != nil {
		s.gcPause()
	}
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

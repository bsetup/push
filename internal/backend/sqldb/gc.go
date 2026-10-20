package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// gcBatchTimeout — срок одной порции сборщика. Не store.op_timeout: тот
// ограничивает операции на пути публикации, а порция сборщика публикаций не
// держит (блокирует только удаляемые записи), зато на медленном диске и под
// сбросом грязных страниц InnoDB идёт дольше пяти секунд — отказ по сроку
// только переделывал бы ту же работу на следующем проходе.
const gcBatchTimeout = 30 * time.Second

// gcBatch — сколько строк сборщик удаляет одной транзакцией. Транзакция на
// весь проход держала бы блокировки удаляемых строк до конца прохода, а у
// большой истории он идёт секундами; транзакция на строку платила бы
// фиксацией журнала за каждую. Тысяча — десятки миллисекунд на порцию; у
// порций крупнее InnoDB с буфером по умолчанию чаще упирался в сброс грязных
// страниц, и вставки стенда стояли до секунды.
const gcBatch = 1000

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
// Ни одно правило не блокирует публикации (П5-01, блокер Б4; ADR-0036). Граница
// порции находится обычным чтением по индексу — по сроку тела, по mid
// ссылки, по mid последней записи в канал из реестра channel_activity, — без
// блокировок и без полного прохода: холостой проход не берёт ни одной.
// Удаляется порция диапазоном по тому же индексу короткой транзакцией READ
// COMMITTED: у InnoDB при этом блокируются только удаляемые записи, а не
// промежутки между ними, а вставка нового сообщения — с новым mid и сроком в
// будущем — ложится в другой конец индекса. Каждая порция — отдельная
// операция со своим сроком gcBatchTimeout.
//
// Порции независимы: оборванный проход оставляет часть протухшего до
// следующего, но не оставляет ссылки на удалённое тело — тело живёт ровно
// свой срок, а ссылку на протухшее выдача и так пропускает.
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	// Схема — раньше сборки: на базе, которая была недоступна при старте,
	// таблиц сборщика может ещё не быть.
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

// collectBodies удаляет тела, чей срок вышел, порциями по индексу срока:
// граница порции — наибольший срок среди gcBatch первых протухших тел, и
// удаляется всё не новее неё. Тела с тем же сроком за пределом выборки уходят
// той же порцией — они протухли так же.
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

// collectRefs удаляет ссылки старше горизонта message_ttl порциями по индексу
// channel_index_mid — тем же способом, что и тела.
func (s *Store) collectRefs(ctx context.Context, horizon string) error {
	for {
		var bound sql.NullString
		full, err := s.boundary(ctx, &bound, s.d.bind(
			`SELECT count(*), max(mid) FROM (
				SELECT mid FROM channel_index WHERE mid < ? ORDER BY mid LIMIT ?) AS portion`), horizon)
		if err != nil || !bound.Valid {
			return err
		}
		if _, err := s.deleteUpTo(ctx, "ссылки", `DELETE FROM channel_index WHERE mid <= ?`, bound.String); err != nil || !full {
			return err
		}
	}
}

// collectChannels убирает индексы каналов, молчащих дольше channel_ttl.
// Каналы находятся по реестру активности, а убираются по одному — строка
// реестра, затем ссылки её канала, тем же порядком, что берёт блокировки
// партия публикаций (commit_rows.go), — поэтому сборщик и публикация не
// встречаются крест-накрест.
// Ссылки удаляются только старше горизонта: публикация, успевшая в канал
// между выборкой и удалением, свою ссылку сохраняет. Публикация в канал, чью
// строку реестра сборщик удаляет прямо сейчас, ждёт эту одну строку — до
// фиксации транзакции из двух выражений; публикации в остальные каналы её не
// ждут вовсе.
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
		// Порция, из которой не ушло ни одного канала, означала бы, что
		// выборка будет возвращать её снова и снова: каждый её канал успел
		// ожить, — выходить из цикла здесь безопасно, следующий проход
		// посмотрит на них заново.
		if len(keys) < gcBatch || dropped == 0 {
			return nil
		}
	}
}

// dropChannel убирает строку реестра канала, если тот всё ещё молчит, и его
// ссылки старше горизонта — одной транзакцией.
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
		// Канал ожил между выборкой и удалением — или строку уже убрал
		// сосед по кластеру: трогать его ссылки нечего.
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

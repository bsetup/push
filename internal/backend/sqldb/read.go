package sqldb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Since отдаёт накопленное строго после курсора: до maxPerKey ссылок с
// каждого ключа индекса, затем общий срез в maxTotal самых свежих (FR-30).
// Порядок отбора повторяет оригинал вплоть до последствий: срез считается по
// ссылкам, а не по найденным телам, поэтому протухшие записи занимают места в
// пределе; одно и то же сообщение, адресованное двум каналам подписки, придёт
// дважды — дедупликации в оригинале нет, и заводить её здесь значило бы менять
// видимое клиенту поведение.
//
// Запрос на ключ, а не один запрос на всю подписку: предел в сто записей
// действует на каждый ключ отдельно, и это ровно та же форма, что MULTI из
// ста ZREVRANGEBYLEX у оригинала.
func (s *Store) Since(
	ctx context.Context, tenant string, rcpt []channel.Ref, cursor protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	keys, err := indexKeys(rcpt)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()

	var ids []string
	for _, k := range keys {
		part, refErr := s.refs(ctx, tenant, k, cursor.String())
		if refErr != nil {
			return nil, refErr
		}
		ids = append(ids, part...)
	}
	sort.Strings(ids)
	if len(ids) > maxTotal {
		ids = ids[len(ids)-maxTotal:]
	}
	if len(ids) == 0 {
		return nil, nil
	}

	bodies, err := s.bodies(ctx, tenant, ids)
	if err != nil {
		return nil, err
	}

	out := make([]*pb.OutgoingMessage, 0, len(ids))
	for _, mid := range ids {
		// Ссылка в индексе переживает тело: сообщение могло протухнуть по
		// собственному expiry раньше, чем до индекса дошёл сборщик мусора.
		// Оригинал в этом месте получает от MGET null и молча пропускает
		// запись — воспроизводим.
		if msg, alive := bodies[mid]; alive {
			out = append(out, msg)
		}
	}
	return out, nil
}

// refs — ссылки одного ключа индекса, новее курсора: сотня самых свежих.
// Отказ называет арендатора, а не канал: ядро пишет его в журнал, а знание
// идентификатора приватного канала равно праву читать канал (СК-29).
func (s *Store) refs(ctx context.Context, tenant string, k indexKey, cursor string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.d.bind(
		`SELECT mid FROM channel_index
		  WHERE tenant = ? AND public = ? AND channel = ? AND mid > ?
		  ORDER BY mid DESC LIMIT ?`),
		tenant, k.publicFlag(), k.channel, cursor, maxPerKey)
	if err != nil {
		return nil, fmt.Errorf("чтение индексов арендатора %q: %w", tenant, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return nil, fmt.Errorf("чтение индексов арендатора %q: %w", tenant, err)
		}
		out = append(out, mid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение индексов арендатора %q: %w", tenant, err)
	}
	return out, nil
}

// bodies достаёт живые тела одним запросом по уникальным идентификаторам:
// повторы в списке — это одно и то же сообщение, адресованное нескольким
// каналам подписки, и второй раз читать его из базы незачем.
//
// Живость судят часы драйвера, а не СУБД: правило одно на все драйверы порта,
// а сравнивать со временем сервера означало бы двое часов на одно решение.
// Тело декодируется прямо из буфера драйвера (sql.RawBytes), без копии на
// сообщение: докачку волны переподключений Since читает на каждого клиента
// разом (Linux-замеры шага 27). Порча данных не молчит — запись в журнал.
func (s *Store) bodies(ctx context.Context, tenant string, ids []string) (map[string]*pb.OutgoingMessage, error) {
	args := make([]any, 0, len(ids)+2)
	args = append(args, tenant, s.now().Unix())
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}

	// В конкатенацию идут только знаки вопроса по числу идентификаторов;
	// сами значения уходят аргументами запроса и в текст не попадают.
	query := `SELECT mid, body FROM messages WHERE tenant = ? AND expires_at > ? AND mid IN (?` + //nolint:gosec // G202: склеиваются только placeholders
		strings.Repeat(", ?", len(seen)-1) + `)`
	rows, err := s.db.QueryContext(ctx, s.d.bind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("чтение сообщений арендатора %q: %w", tenant, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]*pb.OutgoingMessage, len(seen))
	for rows.Next() {
		var (
			mid  string
			body sql.RawBytes
		)
		if err := rows.Scan(&mid, &body); err != nil {
			return nil, fmt.Errorf("чтение сообщений арендатора %q: %w", tenant, err)
		}
		var msg pb.OutgoingMessage
		if err := proto.Unmarshal(body, &msg); err != nil {
			s.log.Error("сообщение не декодируется и пропущено в докачке",
				slog.String("tenant", tenant), slog.String("mid", mid), slog.Any("error", err))
			continue
		}
		out[mid] = &msg
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("чтение сообщений арендатора %q: %w", tenant, err)
	}
	return out, nil
}

// LastID отдаёт наибольший mid по всем ключам подписки — значение заголовка
// Last-Message-Id. Считается по индексу, а не по живым телам: курсор,
// указывающий на уже протухшее сообщение, работает и дальше, потому что
// докачка идёт по mid, а не по позиции.
func (s *Store) LastID(ctx context.Context, tenant string, rcpt []channel.Ref) (protocol.MessageID, error) {
	keys, err := indexKeys(rcpt)
	if err != nil {
		return protocol.MessageID{}, err
	}
	if len(keys) == 0 {
		return protocol.MessageID{}, nil
	}
	ctx, cancel, err := s.begin(ctx)
	if err != nil {
		return protocol.MessageID{}, err
	}
	defer cancel()

	var last protocol.MessageID
	for _, k := range keys {
		var newest sql.NullString
		err := s.db.QueryRowContext(ctx, s.d.bind(
			`SELECT max(mid) FROM channel_index WHERE tenant = ? AND public = ? AND channel = ?`),
			tenant, k.publicFlag(), k.channel).Scan(&newest)
		if err != nil {
			return protocol.MessageID{}, fmt.Errorf("последний mid арендатора %q: %w", tenant, err)
		}
		if !newest.Valid {
			continue
		}
		id, err := protocol.ParseMessageID(newest.String)
		if err != nil {
			return protocol.MessageID{}, fmt.Errorf("последний mid арендатора %q: %w", tenant, err)
		}
		if id.Compare(last) > 0 {
			last = id
		}
	}
	return last, nil
}

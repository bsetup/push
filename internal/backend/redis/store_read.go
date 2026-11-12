package redis

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	goredis "github.com/redis/go-redis/v9"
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
// Запрос на ключ, а не один на всю подписку: предел в сто записей действует на
// каждый ключ отдельно, и это ровно та же форма, что MULTI из ста
// ZREVRANGEBYLEX у оригинала — здесь она собрана в один конвейер.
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

	// Курсор — исключающая нижняя граница: сам он клиенту второй раз не
	// приходит (FR-14). Нулевой курсор означает «с начала истории», и в
	// лексикографическом порядке 26 нулей меньше любого выданного mid.
	after := "(" + cursor.String()
	pipe := s.client.Pipeline()
	cmds := make([]*goredis.StringSliceCmd, len(keys))
	for i, k := range keys {
		cmds[i] = pipe.ZRevRangeByLex(ctx, s.indexKey(tenant, k), &goredis.ZRangeBy{
			Min: after, Max: "+", Offset: 0, Count: maxPerKey,
		})
	}
	if _, execErr := pipe.Exec(ctx); execErr != nil {
		return nil, fmt.Errorf("чтение индексов арендатора %q: %w", tenant, execErr)
	}

	// Отказ называет арендатора, но не канал: текст уходит в журнал с отказом
	// подписки, а знание приватного id равно праву читать канал (СК-29).
	var ids []string
	for _, cmd := range cmds {
		part, refErr := cmd.Result()
		if refErr != nil {
			return nil, fmt.Errorf("чтение индексов арендатора %q: %w", tenant, refErr)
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

	now := s.now()
	out := make([]*pb.OutgoingMessage, 0, len(ids))
	for _, mid := range ids {
		// Ссылка в индексе переживает тело: сообщение могло протухнуть по
		// собственному expiry раньше, чем до индекса дошёл сборщик мусора.
		// Оригинал в этом месте получает от MGET null и молча пропускает
		// запись — воспроизводим, но без молчания в случае порчи данных.
		body, alive := bodies[mid]
		if !alive {
			continue
		}
		var msg pb.OutgoingMessage
		if err := proto.Unmarshal(body, &msg); err != nil {
			s.log.Error("сообщение не декодируется и пропущено в докачке",
				slog.String("tenant", tenant), slog.String("mid", mid), slog.Any("error", err))
			continue
		}
		id, err := protocol.ParseMessageID(mid)
		if err != nil {
			s.log.Error("ссылка индекса не разбирается как mid", slog.String("mid", mid), slog.Any("error", err))
			continue
		}
		if !id.Created().Add(time.Duration(msg.GetExpiry()) * time.Second).After(now) {
			// Срок вышел по часам драйвера: судит драйвер, а не TTL ключа —
			// у Redis TTL здесь уборщик. Начало отсчёта — время mid, а не
			// поле created тела: часы у хранения одни.
			continue
		}
		// Тело хранится без mid и created: их выдал скрипт партии, и других
		// значений у сообщения быть не может (store_commit.go).
		msg.Id = id.Bytes()
		msg.Created = uint32(id.Created().Unix()) //nolint:gosec // секунды mid помещаются в uint32 до 2106 года
		out = append(out, &msg)
	}
	return out, nil
}

// bodies достаёт тела одним MGET по уникальным идентификаторам: повторы в
// списке — это одно и то же сообщение, адресованное нескольким каналам
// подписки, и второй раз читать его незачем.
func (s *Store) bodies(ctx context.Context, tenant string, ids []string) (map[string][]byte, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}

	keys := make([]string, len(unique))
	for i, mid := range unique {
		keys[i] = s.bodyKey(tenant, mid)
	}
	values, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("чтение сообщений арендатора %q: %w", tenant, err)
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("чтение сообщений арендатора %q: ответ на %d ключей из %d", tenant, len(values), len(keys))
	}

	out := make(map[string][]byte, len(unique))
	for i, v := range values {
		raw, ok := v.(string)
		if !ok {
			// Ключа нет — тело уже убрано уборщиком или сборщиком мусора.
			continue
		}
		out[unique[i]] = []byte(raw)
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

	pipe := s.client.Pipeline()
	cmds := make([]*goredis.StringSliceCmd, len(keys))
	for i, k := range keys {
		cmds[i] = pipe.ZRevRangeByLex(ctx, s.indexKey(tenant, k), &goredis.ZRangeBy{
			Min: "-", Max: "+", Offset: 0, Count: 1,
		})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return protocol.MessageID{}, fmt.Errorf("последний mid арендатора %q: %w", tenant, err)
	}

	var last protocol.MessageID
	for _, cmd := range cmds {
		newest, err := cmd.Result()
		if err != nil {
			return protocol.MessageID{}, fmt.Errorf("последний mid арендатора %q: %w", tenant, err)
		}
		if len(newest) == 0 {
			continue
		}
		id, err := protocol.ParseMessageID(newest[0])
		if err != nil {
			// Канал не назван — по той же причине, что и в Since.
			return protocol.MessageID{}, fmt.Errorf("последний mid арендатора %q: %w", tenant, err)
		}
		if id.Compare(last) > 0 {
			last = id
		}
	}
	return last, nil
}

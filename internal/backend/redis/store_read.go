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

// Since запрашивает каждый ключ отдельно: maxPerKey ограничивает каждый ключ,
// а общий предел считается по ссылкам без дедупликации (FR-30).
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

	// Приватный id канала не попадает в журнал: он даёт право читать канал.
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
		// Тело может истечь раньше уборки ссылки сборщиком мусора.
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
			// TTL Redis лишь убирает ключ, срок проверяют часы драйвера (ADR-0025).
			continue
		}
		msg.Id = id.Bytes()
		msg.Created = uint32(id.Created().Unix()) //nolint:gosec // секунды mid помещаются в uint32 до 2106 года
		out = append(out, &msg)
	}
	return out, nil
}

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
			continue
		}
		out[unique[i]] = []byte(raw)
	}
	return out, nil
}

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

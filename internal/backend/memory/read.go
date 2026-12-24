package memory

import (
	"context"
	"log/slog"
	"sort"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

func (s *Store) Since(
	ctx context.Context, tenant string, rcpt []channel.Ref, cursor protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keys, err := indexKeys(rcpt)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}

	// Декодирование и журналирование вне замка не задерживают публикации.
	found := s.liveBodies(tenant, keys, cursor)
	if len(found) == 0 {
		return nil, nil
	}
	out := make([]*pb.OutgoingMessage, 0, len(found))
	for _, f := range found {
		var msg pb.OutgoingMessage
		if err := proto.Unmarshal(f.body, &msg); err != nil {
			s.log.Error("сообщение не декодируется и пропущено в докачке",
				slog.String("tenant", tenant), slog.String("mid", f.id.String()), slog.Any("error", err))
			continue
		}
		out = append(out, &msg)
	}
	return out, nil
}

type liveBody struct {
	id   protocol.MessageID
	body []byte
}

// liveBodies возвращает неизменяемые после Commit тела:
// сборщик только удаляет их из карты.
func (s *Store) liveBodies(tenant string, keys []indexKey, cursor protocol.MessageID) []liveBody {
	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.tenants[tenant]
	if td == nil {
		return nil
	}

	var ids []protocol.MessageID
	for _, k := range keys {
		idx := td.index[k]
		at := sort.Search(len(idx), func(i int) bool { return idx[i].Compare(cursor) > 0 })
		tail := idx[at:]
		if len(tail) > maxPerKey {
			tail = tail[len(tail)-maxPerKey:]
		}
		ids = append(ids, tail...)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].Compare(ids[j]) < 0 })
	if len(ids) > maxTotal {
		ids = ids[len(ids)-maxTotal:]
	}

	now := s.now()
	out := make([]liveBody, 0, len(ids))
	for _, id := range ids {
		rec, ok := td.msgs[id]
		if !ok || !rec.expiresAt.After(now) {
			continue
		}
		out = append(out, liveBody{id: id, body: rec.body})
	}
	return out
}

// LastID использует индекс: курсор работает и после протухания тела.
func (s *Store) LastID(ctx context.Context, tenant string, rcpt []channel.Ref) (protocol.MessageID, error) {
	if err := ctx.Err(); err != nil {
		return protocol.MessageID{}, err
	}
	keys, err := indexKeys(rcpt)
	if err != nil {
		return protocol.MessageID{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	td := s.tenants[tenant]
	if td == nil {
		return protocol.MessageID{}, nil
	}

	var last protocol.MessageID
	for _, k := range keys {
		idx := td.index[k]
		if len(idx) == 0 {
			continue
		}
		if newest := idx[len(idx)-1]; newest.Compare(last) > 0 {
			last = newest
		}
	}
	return last, nil
}

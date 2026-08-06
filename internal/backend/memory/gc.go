package memory

import (
	"context"
	"sort"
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
func (s *Store) CollectGarbage(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	now := s.now()
	messageHorizon, hasMessageHorizon := horizon(now.Add(-s.messageTTL))
	channelHorizon, hasChannelHorizon := horizon(now.Add(-s.channelTTL))

	s.mu.Lock()
	defer s.mu.Unlock()

	removed := 0
	for _, td := range s.tenants {
		for id, rec := range td.msgs {
			if !rec.expiresAt.After(now) {
				delete(td.msgs, id)
				removed++
			}
		}
		for key, idx := range td.index {
			if hasChannelHorizon && (len(idx) == 0 || idx[len(idx)-1].Compare(channelHorizon) < 0) {
				delete(td.index, key)
				continue
			}
			if !hasMessageHorizon {
				continue
			}
			at := sort.Search(len(idx), func(i int) bool { return idx[i].Compare(messageHorizon) >= 0 })
			switch {
			case at == len(idx):
				delete(td.index, key)
			case at > 0:
				// Копия, а не подсрез: подсрез удержал бы в памяти весь
				// прежний массив вместе с отрезанной головой.
				td.index[key] = append([]protocol.MessageID(nil), idx[at:]...)
			}
		}
	}
	return removed, nil
}

// horizon — mid начала указанной секунды: граница диапазонного запроса
// сборщика мусора (ADR-0008). До эпохи Unix границы не существует — тогда
// чистить нечего и правило пропускается.
func horizon(at time.Time) (protocol.MessageID, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return protocol.MessageID{}, false
	}
	return id, true
}

package memory

import (
	"context"
	"sort"
	"time"

	"bsetup-push/internal/protocol"
)

// Ссылки старше message_ttl безопасно удалить: срок тела ограничен им же.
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
				// Копия освобождает отрезанную голову исходного массива.
				td.index[key] = append([]protocol.MessageID(nil), idx[at:]...)
			}
		}
	}
	return removed, nil
}

func horizon(at time.Time) (protocol.MessageID, bool) {
	id, err := protocol.NewMessageID(at, 0)
	if err != nil {
		return protocol.MessageID{}, false
	}
	return id, true
}

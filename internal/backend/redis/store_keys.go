package redis

import (
	"fmt"
	"math"
	"time"

	"bsetup-push/internal/channel"
)

// Все ключи хранилища арендатора находятся в одном слоте (ADR-0082).

// indexKey различает приватный и публичный идентификаторы с одинаковыми байтами.
type indexKey struct {
	public bool
	id     channel.ID
}

func indexKeys(rcpt []channel.Ref) ([]indexKey, error) {
	keys := make([]indexKey, 0, len(rcpt))
	for i, r := range rcpt {
		if r.Private.IsZero() && !r.HasPublic {
			return nil, fmt.Errorf("получатель №%d не адресует ни одного канала", i+1)
		}
		if !r.Private.IsZero() {
			keys = append(keys, indexKey{id: r.Private})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, id: r.Public})
		}
	}
	return keys, nil
}

func (s *Store) counterKey(tenant string) string { return tenantSlot(s.prefix, tenant) + "mid" }

// bodyKey с пустым mid задаёт префикс ключа тела для скрипта партии.
func (s *Store) bodyKey(tenant, mid string) string {
	return tenantSlot(s.prefix, tenant) + "msg:" + mid
}

func (s *Store) indexKey(tenant string, k indexKey) string {
	kind := privateMark
	if k.public {
		kind = publicMark
	}
	return tenantSlot(s.prefix, tenant) + "idx:" + string(kind) + ":" + k.id.String()
}

func (s *Store) bodyRegistryKey(tenant string) string { return tenantSlot(s.prefix, tenant) + "gc:msg" }

func (s *Store) channelRegistryKey(tenant string) string {
	return tenantSlot(s.prefix, tenant) + "gc:idx"
}

func (s *Store) callKey(tenant, token string) string {
	return tenantSlot(s.prefix, tenant) + "commit:" + token
}

// registrySlack учитывает расхождение часов Redis для mid
// и часов драйвера для горизонтов.
const registrySlack = time.Hour

// registryTTL позволяет реестру пережить его записи и затем истечь (ADR-0082).
func (s *Store) registryTTL() time.Duration { return max(s.messageTTL, s.channelTTL) + registrySlack }

// ttlSeconds ограничивает значение, чтобы uint32 не переполнился.
func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}

package redis

import (
	"fmt"
	"math"
	"time"

	"bsetup-push/internal/channel"
)

// Раскладка ключей хранилища: счётчик, тела, индексы каналов, служебные
// реестры сборщика мусора (ADR-0025) и метка вызова партии — все в слоте
// арендатора (keys.go, ADR-0082). Запись — скриптом партии
// (store_commit_script.go).

// indexKey — ключ индекса канала в том виде, в каком он ложится в имя ключа
// Redis. Пространства приватных и публичных идентификаторов независимы (см.
// push.Store): одни и те же 16 байт дают разные ключи.
type indexKey struct {
	public bool
	id     channel.ID
}

// indexKeys раскладывает получателей по ключам индекса: приватный ключ — если
// приватная часть есть, публичный — если объявлен публичный псевдоним. Ref без
// единого идентификатора — ошибка вызывающего кода, а не пустая работа.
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

// counterKey — счётчик и последняя выданная секунда арендатора.
func (s *Store) counterKey(tenant string) string { return tenantSlot(s.prefix, tenant) + "mid" }

// bodyKey — тело одного сообщения. Имя складывает и скрипт партии: mid тела
// он выдаёт сам, а начало имени — bodyKey с пустым mid (store_commit.go).
func (s *Store) bodyKey(tenant, mid string) string {
	return tenantSlot(s.prefix, tenant) + "msg:" + mid
}

// indexKey — индекс канала: ссылки на сообщения, адресованные ему.
func (s *Store) indexKey(tenant string, k indexKey) string {
	kind := privateMark
	if k.public {
		kind = publicMark
	}
	return tenantSlot(s.prefix, tenant) + "idx:" + string(kind) + ":" + k.id.String()
}

// bodyRegistryKey — реестр тел арендатора для сборщика мусора: ключ тела со
// сроком в ранге.
func (s *Store) bodyRegistryKey(tenant string) string { return tenantSlot(s.prefix, tenant) + "gc:msg" }

// channelRegistryKey — реестр индексов каналов арендатора: ключ индекса со
// временем последней записи в ранге.
func (s *Store) channelRegistryKey(tenant string) string {
	return tenantSlot(s.prefix, tenant) + "gc:idx"
}

// callKey — метка одного вызова Commit (callToken).
func (s *Store) callKey(tenant, token string) string {
	return tenantSlot(s.prefix, tenant) + "commit:" + token
}

// registrySlack — запас срока реестров сборщика мусора сверх наибольшего
// горизонта: срок тела скрипт отсчитывает от секунды mid по часам Redis, а
// горизонты — по часам драйвера, и часы расходятся.
const registrySlack = time.Hour

// registryTTL — срок реестров сборщика мусора арендатора, продлеваемый каждой
// записью в них: реестр переживает всё, что в нём записано, и уходит сам,
// если сборщик до него больше не дойдёт (ADR-0082).
func (s *Store) registryTTL() time.Duration { return max(s.messageTTL, s.channelTTL) + registrySlack }

// ttlSeconds переводит горизонт в единицы поля expiry — uint32 секунд.
// Обе границы отобраны явно: длительность шире uint32 по обе стороны, а
// молчаливое переполнение дало бы потолок в несколько секунд вместо суток.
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

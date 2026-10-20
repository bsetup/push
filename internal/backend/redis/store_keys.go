package redis

import (
	"fmt"
	"math"
	"time"

	"bsetup-push/internal/channel"
)

// Раскладка ключей хранилища: счётчик, тела, индексы каналов и служебные
// реестры сборщика мусора (ADR-0025). Запись — скриптом партии
// (store_commit_script.go).

// indexKey — ключ индекса канала в том виде, в каком он ложится в имя ключа
// Redis. Пространства приватных и публичных идентификаторов независимы: это
// channel:messages: и pubchannel:messages: оригинала, где одни и те же 16 байт
// дают разные ключи.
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
func (s *Store) counterKey(tenant string) string { return s.prefix + ":mid:" + tenant }

// bodyKey — тело одного сообщения. Арендатор стоит последним по той же
// причине, что и в ключе метки присутствия: всё перед ним фиксированной длины,
// поэтому идентификаторы арендаторов не могут склеиться в один ключ (FR-43).
func (s *Store) bodyKey(tenant, mid string) string {
	return s.prefix + ":msg:" + mid + ":" + tenant
}

// indexKey — индекс канала: ссылки на сообщения, адресованные ему.
func (s *Store) indexKey(tenant string, k indexKey) string {
	kind := privateMark
	if k.public {
		kind = publicMark
	}
	return s.prefix + ":idx:" + string(kind) + ":" + k.id.String() + ":" + tenant
}

// bodyRegistryKey — реестр тел для сборщика мусора: ключ тела со сроком в
// ранге.
func (s *Store) bodyRegistryKey() string { return s.prefix + ":gc:msg" }

// channelRegistryKey — реестр индексов каналов: ключ индекса со временем
// последней записи в ранге.
func (s *Store) channelRegistryKey() string { return s.prefix + ":gc:idx" }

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

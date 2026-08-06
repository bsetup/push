package memory

import (
	"fmt"
	"sort"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
)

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

// insert кладёт идентификатор в индекс, сохраняя возрастающий порядок. NextID
// выдаёт mid монотонно, поэтому обычная вставка приходится в конец; поиск
// места нужен ради самого инварианта порядка, на котором держатся и докачка, и
// диапазонный запрос сборщика мусора.
func insert(idx []protocol.MessageID, id protocol.MessageID) []protocol.MessageID {
	at := sort.Search(len(idx), func(i int) bool { return idx[i].Compare(id) >= 0 })
	if at < len(idx) && idx[at] == id {
		return idx
	}
	idx = append(idx, protocol.MessageID{})
	copy(idx[at+1:], idx[at:])
	idx[at] = id
	return idx
}

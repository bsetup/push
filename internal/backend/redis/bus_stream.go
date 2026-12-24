package redis

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"bsetup-push/internal/push"
)

// Поток шины глазами читателя (ADR-0080): чистые решения без сети. Чтение и
// запись — в bus_read.go, bus_resume.go и bus_tail.go.
//
// Запись потока несёт одно поле: конверт ADR-0024 (fieldEnvelope) или якорь
// процесса (fieldAnchor, значение — uid процесса). Якорь — служебная запись:
// процесс ставит его при подписке и после тихого ожидания, чтобы его позиция
// в потоке всегда была настоящей и свежей записью, а не сроком; читатели
// якоря пропускают.
const (
	fieldEnvelope = "envelope"
	fieldAnchor   = "anchor"
)

// position — позиция читателя: ID прочитанной записи потока и отпечаток её
// полей. Одного ID мало: поток, заведённый заново после потери данных, по
// часам Redis, отстающим от прежних, выдаёт те же ID, и под нагрузкой запись
// с ID позиции в новом потоке вероятна — непрерывность была бы доказана
// ложно. Пустой id — позиции нет.
type position struct {
	id  string
	sum uint64
}

// positionOf — позиция на записи потока.
func positionOf(m goredis.XMessage) position {
	return position{id: m.ID, sum: digest(m.Values)}
}

// digest — отпечаток полей записи: FNV-1a над парами «поле, значение» в
// порядке имён полей — map не помнит порядка, и отпечаток одной записи
// иначе менялся бы от вызова к вызову. Стойкость к подбору не нужна: писать
// в поток может только тот, кому верят (site/content/docs/deployment/redis.md).
func digest(values map[string]any) uint64 {
	const (
		offset = 14695981039346656037
		prime  = 1099511628211
	)
	sum := uint64(offset)
	add := func(s string) {
		for i := range len(s) {
			sum ^= uint64(s[i])
			sum *= prime
		}
		sum *= prime // разделитель — нулевой байт: xor с нулём ничего не меняет
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		add(k)
		v, ok := values[k].(string)
		if !ok {
			v = fmt.Sprint(values[k])
		}
		add(v)
	}
	return sum
}

// continues — продолжение потока за позицией pos по странице XRANGE pos +.
// Обрезка снимает только голову потока, а XDEL драйвер не зовёт: пока сама
// позиция в потоке, всё, что за ней, тоже на месте. Поэтому непрерывность
// доказана тогда и только тогда, когда страница начинается с той же записи —
// по ID и по полям; иначе позиция пропала — стёрт ключ, Redis поднялся без
// данных, ключ вытеснен, поток обрезан за позицию, мастер откатился, — и
// записи за ней могли пропасть вместе с ней.
func continues(pos position, page []goredis.XMessage) ([]goredis.XMessage, bool) {
	if len(page) == 0 || page[0].ID != pos.id || digest(page[0].Values) != pos.sum {
		return nil, false
	}
	return page[1:], true
}

// entryOf разбирает запись потока: конверт с его размером на проводе или
// якорь (anchor = true, конверта нет). Запись без того и другого — отказ:
// поток общий, и написать в него может кто угодно.
func entryOf(m goredis.XMessage) (env push.Envelope, size int, anchor bool, err error) {
	if raw, ok := m.Values[fieldEnvelope].(string); ok {
		env, err = decodeEnvelope([]byte(raw))
		return env, len(raw), false, err
	}
	if _, ok := m.Values[fieldAnchor]; ok {
		return push.Envelope{}, 0, true, nil
	}
	return push.Envelope{}, 0, false, errors.New("в записи потока нет ни конверта, ни якоря")
}

// replayLimit — потолок пачки Resumed: сколько конвертов и байт пропущенного
// за разрыв драйвер готов отдать одной отметкой (ADR-0080, решение (е)).
type replayLimit struct {
	envelopes int
	bytes     int
}

// backlog — пропущенное за разрыв: чужие конверты в порядке потока.
type backlog struct {
	origin string
	limit  replayLimit
	envs   []push.Envelope
	bytes  int
}

// add берёт конверт в пачку и отвечает false, когда пачка вышла за потолок.
// Собственный конверт процесса в пачку не идёт: локальным соединениям он
// доставлен при публикации (FR-38).
func (bl *backlog) add(env push.Envelope, size int) bool {
	if env.Origin == bl.origin {
		return true
	}
	bl.envs = append(bl.envs, env)
	bl.bytes += size
	return len(bl.envs) <= bl.limit.envelopes && bl.bytes <= bl.limit.bytes
}

// pageVerdict — решение по странице потока при дочитывании (backlog.take).
type pageVerdict int

const (
	pageMore pageVerdict = iota // страница разобрана, за ней может быть ещё
	pageEnd                     // страница разобрана, поток дочитан
	pageLost                    // позиции в потоке нет: непрерывность не доказана
	pageOver                    // пачка вышла за потолок
)

// take разбирает страницу XRANGE pos + COUNT readCount+1 при дочитывании
// пропущенного за разрыв: доказывает непрерывность (continues), берёт чужие
// конверты в пачку, пропуская якоря и свои, и следит за потолком. Отвечает
// позицией последней разобранной записи, решением и отказами разбора
// неразборчивых записей — их пачка пропускает, а пишет в журнал
// вызывающий. Страница короче полной — поток дочитан.
func (bl *backlog) take(pos position, page []goredis.XMessage) (position, pageVerdict, []error) {
	after, ok := continues(pos, page)
	if !ok {
		return pos, pageLost, nil
	}
	var bad []error
	for _, m := range after {
		env, size, anchor, err := entryOf(m)
		switch {
		case err != nil:
			bad = append(bad, fmt.Errorf("запись %s: %w", m.ID, err))
		case anchor:
		case !bl.add(env, size):
			return pos, pageOver, bad
		}
	}
	if len(after) > 0 {
		pos = positionOf(after[len(after)-1])
	}
	if len(after) < readCount {
		return pos, pageEnd, bad
	}
	return pos, pageMore, bad
}

// trimBelow — порог обрезки потока: записи старше срока хранения retention
// по часам Redis. Часы — миллисекунды ID последней записи, которую процесс
// добавил сам (last, Bus.advance): часы процесса, ушедшие вперёд, обрезали бы
// поток всем процессам. Пустая строка — порога нет: процесс ещё ничего не
// добавил.
func trimBelow(last int64, retention time.Duration) string {
	threshold := last - retention.Milliseconds()
	if last <= 0 || threshold <= 0 {
		return ""
	}
	return strconv.FormatInt(threshold, 10)
}

// idMillis — миллисекунды ID записи потока («<мс>-<номер>»).
func idMillis(id string) (int64, bool) {
	ms, _, ok := strings.Cut(id, "-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	return n, err == nil
}

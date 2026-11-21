package push

import (
	"context"
	"log/slog"
	"time"
)

// Номера конвертов шины (ADR-0080). Издатель нумерует конверты каждого
// арендатора от 1 на запуск процесса (nextSeq): номер выдаётся при рассылке,
// до локальной доставки и до очереди шины, поэтому конверт, не ушедший на
// шину по любой причине, — паника рассылки, очередь полна, паника публикации
// пачки, отказ кодирования, сброс остановкой, — расходует свой номер. Отказ
// публикации пачки номеров не теряет: отправитель её повторяет
// (courier_retry.go), а дошедшее повтором приёмник отбросит. Порядок номеров
// пары (издатель, арендатор) — порядок отправки: нумерует и ставит в очередь
// отправителя FIFO одна горутина конвейера арендатора, в порядке фиксации
// (ADR-0039, I1). Новый запуск — новый uid (ADR-0019), то есть новая пара.
//
// Приёмник сверяет номер каждого чужого конверта с последним у пары:
//
//   - ноль — номера нет (издатель старой сборки): конверт не проверяется;
//   - первая встреча пары — точка отсчёта: процесс встретил издателя посреди
//     его потока;
//   - номер не больше последнего — повтор: конверт отбрасывается;
//   - номер больше следующего — разрыв: конверты пары между ними потеряны, и
//     соединения этого арендатора снимаются, чтобы клиенты докачали
//     пропущенное по своему курсору. Номер принимается.

// sequenceIdle — простой пары, после которого учёт её забывает. Вытеснение
// экономит только память: пары процессов, остановленных или перезапущенных,
// иначе копились бы с каждым перезапуском соседа, а пар немного — процессы,
// умноженные на арендаторов. Цена — проверка одной дырки: молчащего
// издателя приёмник не отличит от теряющего всё подряд, и при сбое шины у
// издателя дольше срока его первый дошедший конверт станет новой точкой
// отсчёта, а потеря — молчаливой. Поэтому срок долгий — сутки. Повтор забытой
// пары станет точкой отсчёта и дойдёт до клиентов вторично. Повторяет
// конверты только отправитель издателя — пачку целиком, вслед за остатком
// которой идут следующие номера, — поэтому ложного разрыва повтор не даёт.
const sequenceIdle = 24 * time.Hour

// seqPair — пара (издатель, арендатор): номера у неё свои.
type seqPair struct {
	origin, tenant string
}

// seqMark — последний принятый номер пары и время последнего её конверта.
type seqMark struct {
	last uint64
	seen time.Time
}

// seqVerdict — решение по номеру конверта.
type seqVerdict int

const (
	seqAccept    seqVerdict = iota // рассылать: номера нет, первая встреча или следующий
	seqDuplicate                   // повтор: отбросить
	seqGap                         // разрыв: снять соединения арендатора
)

// sequences — учёт номеров. Принадлежит горутине Consume: его трогают только
// приём конверта и разбор отметок Resync и Resumed — все в ней, и блокировка
// не нужна.
type sequences struct {
	now   func() time.Time
	pairs map[seqPair]seqMark

	// swept — время последней уборки. Она идёт на сверке конверта и не чаще
	// раза в sequenceIdle, поэтому пара забывается не раньше одного срока
	// простоя и, пока конверты идут, не позже двух.
	swept time.Time
}

func newSequences(now func() time.Time) *sequences {
	return &sequences{now: now, pairs: map[seqPair]seqMark{}}
}

// check сверяет номер конверта с учётом и запоминает его. У разрыва второе
// значение — номер, которого ждали.
func (s *sequences) check(env Envelope) (seqVerdict, uint64) {
	if env.Seq == 0 {
		return seqAccept, 0
	}
	now := s.now()
	s.sweep(now)
	p := seqPair{origin: env.Origin, tenant: env.Tenant}
	m, known := s.pairs[p]
	switch {
	case !known || env.Seq == m.last+1:
		s.pairs[p] = seqMark{last: env.Seq, seen: now}
		return seqAccept, 0
	case env.Seq <= m.last:
		s.pairs[p] = seqMark{last: m.last, seen: now}
		return seqDuplicate, 0
	}
	s.pairs[p] = seqMark{last: env.Seq, seen: now}
	return seqGap, m.last + 1
}

// reset забывает все пары: непрерывность потока не доказана (Resync), и
// следующий конверт каждой пары — новая точка отсчёта.
func (s *sequences) reset() { clear(s.pairs) }

// sweep забывает пары, простоявшие sequenceIdle.
func (s *sequences) sweep(now time.Time) {
	if now.Sub(s.swept) < sequenceIdle {
		return
	}
	s.swept = now
	for p, m := range s.pairs {
		if now.Sub(m.seen) >= sequenceIdle {
			delete(s.pairs, p)
		}
	}
}

// admit сверяет номер чужого конверта, решает, рассылать ли его, и отдаёт
// число соединений, снятых на разрыве. Повтор отбрасывается. На разрыве
// соединения арендатора снимаются, как при Resync
// (ADR-0044): WebSocket — 1012, long-polling — 304 со своим курсором, лежащее
// в очереди не отдаётся. Сам конверт разрыва не рассылается: его получатели
// только что сняты, а соединение, вставшее в реестр после снятия, читает
// историю уже после записи этого сообщения и получит его докачкой — живая
// копия была бы ему повтором (ADR-0080).
func (c *Core) admit(ctx context.Context, seqs *sequences, env Envelope) (relay bool, dropped int) {
	verdict, expected := seqs.check(env)
	switch verdict {
	case seqAccept:
		// Рассылается: номера нет, пара встречена впервые или номер следующий.
	case seqDuplicate:
		c.metrics.BusDuplicate()
		return false, 0
	case seqGap:
		dropped = c.hub.ResyncTenant(env.Tenant)
		c.metrics.BusSequenceGap()
		// Пока у издателя переполнена очередь шины, разрыв идёт на каждом его
		// конверте после потерянных (logrepeat).
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "bus-gap/"+env.Tenant,
			"разрыв номеров конвертов шины: издатель потерял конверты арендатора, "+
				"соединения арендатора закрыты, клиенты докачают пропущенное",
			slog.String("origin", env.Origin), slog.String("tenant", env.Tenant),
			slog.Uint64("expected", expected), slog.Uint64("got", env.Seq), slog.Int("connections", dropped))
		return false, dropped
	}
	return true, 0
}

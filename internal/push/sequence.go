package push

import (
	"context"
	"log/slog"
	"time"
)

// После sequenceIdle первая доставка пары не обнаружит прежнюю потерю,
// а повтор может дойти до клиентов ещё раз (ADR-0080).
const sequenceIdle = 24 * time.Hour

type seqPair struct {
	origin, tenant string
}

type seqMark struct {
	last uint64
	seen time.Time
}

type seqVerdict int

const (
	seqAccept seqVerdict = iota
	seqDuplicate
	seqGap
)

// sequences принадлежит горутине Consume; блокировка не нужна.
type sequences struct {
	now   func() time.Time
	pairs map[seqPair]seqMark

	swept time.Time
}

func newSequences(now func() time.Time) *sequences {
	return &sequences{now: now, pairs: map[seqPair]seqMark{}}
}

// check возвращает ожидаемый номер при разрыве.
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

func (s *sequences) reset() { clear(s.pairs) }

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

// Конверт разрыва не рассылается: новые подписчики прочитают сохранённое
// сообщение из истории, а эфемерное теряется (ADR-0080).
func (c *Core) admit(ctx context.Context, seqs *sequences, env Envelope) (relay bool, dropped int) {
	verdict, expected := seqs.check(env)
	switch verdict {
	case seqAccept:
	case seqDuplicate:
		c.metrics.BusDuplicate()
		return false, 0
	case seqGap:
		dropped = c.hub.ResyncTenant(env.Tenant)
		c.metrics.BusSequenceGap()
		c.repeats.Log(ctx, c.log, slog.LevelWarn, "bus-gap/"+env.Tenant,
			"разрыв номеров конвертов шины: издатель потерял конверты арендатора, "+
				"соединения арендатора закрыты, клиенты докачают пропущенное",
			slog.String("origin", env.Origin), slog.String("tenant", env.Tenant),
			slog.Uint64("expected", expected), slog.Uint64("got", env.Seq), slog.Int("connections", dropped))
		return false, dropped
	}
	return true, 0
}

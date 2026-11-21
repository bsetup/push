package push

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Отправитель в шину (ADR-0039, ADR-0053): конверты остальным инстансам уходят
// своей горутиной на активного арендатора, из своей ограниченной очереди, в
// порядке mid — его задаёт конвейер, ставящий конверт в очередь после записи и
// рассылки. Конвейер шину не ждёт: зависший Redis за полуоткрытым TCP иначе
// держал бы bus.op_timeout на каждом сообщении и запись, и локальную доставку
// всего арендатора, а отказ шины не должен выводить узел из строя (ADR-0027).
// У оригинала публикация в Redis так же асинхронна.
//
// Отправитель забирает из очереди все готовые конверты и отправляет их одной
// операцией (Bus.Publish пачкой, ADR-0053): с ожиданием ответа на каждый
// конверт доставка между инстансами упирается в потолок около 1/RTT на
// арендатора, и выше него очередь переполняется при исправном Redis. У
// оригинала потолка нет: node_redis сам ставит команды конвейером. Отказавшую
// пачку отправитель повторяет, пока шина её не примет (courier_retry.go,
// ADR-0080).

const (
	// defaultBusQueueMessages и defaultBusQueueBytes — предел очереди
	// отправителя, считая отправляемую пачку. Значения — те же, что у
	// очереди конвейера, и тоже без ключей конфигурации (ADR-0039).
	defaultBusQueueMessages = 10_000
	defaultBusQueueBytes    = 64 << 20

	// busBatchMessages и busBatchBytes — предел пачки: сколько готовых
	// конвертов отправитель отдаёт шине одной операцией. Те же, что у партии
	// конвейера (partMessages, partBytes): пачка — одна операция в сроке
	// bus.op_timeout, и её размер держит задержку её конвертов.
	busBatchMessages = partMessages
	busBatchBytes    = partBytes
)

// courier — очередь конвертов одного арендатора и признак живой горутины.
type courier struct {
	tenant string

	mu    sync.Mutex
	queue []Envelope
	msgs  int
	bytes int
	busy  bool
	idle  chan struct{}

	// seq — номер последнего конверта арендатора, выданного этим процессом:
	// от 1 на запуск (nextSeq, Envelope.Seq, sequence.go).
	seq uint64

	// gen — поколение очереди: растёт, когда очередь сбрасывают целиком
	// (dropQueue). Пачку взятого раньше поколения carry второй раз не
	// считает: её уже посчитал сбросивший.
	gen uint64
}

func (c *Core) courierOf(tenantID string) *courier {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	k := c.couriers[tenantID]
	if k == nil {
		k = &courier{tenant: tenantID}
		c.couriers[tenantID] = k
	}
	return k
}

// nextSeq выдаёт номер следующего конверта арендатора. Зовёт его рассылка
// (deliver) до локальной доставки и до очереди шины: конверт, отброшенный
// полной очередью или не дошедший до неё из-за паники, расходует свой номер,
// и приёмник увидит дырку (sequence.go, ADR-0080). Конвейер арендатора один,
// поэтому номера идут в порядке рассылки, а очередь FIFO отправляет их так же.
func (c *Core) nextSeq(tenantID string) uint64 {
	k := c.courierOf(tenantID)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.seq++
	return k.seq
}

// ship ставит пронумерованный конверт в очередь отправителя в шину
// арендатора. Полная очередь — пачка в повторе её тоже занимает — конверт не
// уходит никому: межинстансная доставка потеряна, локальная и запись уже
// состоялись, и молчать об этом нельзя (NFR-13).
func (c *Core) ship(env Envelope) {
	size := len(env.Message.GetBody())
	k := c.courierOf(env.Tenant)
	k.mu.Lock()
	if k.msgs > 0 && (k.msgs+1 > c.busQueueMessages || k.bytes+size > c.busQueueBytes) {
		queued := k.msgs
		k.mu.Unlock()
		// При долгом отказе шины так отбрасывается конверт за конвертом
		// (logrepeat).
		c.metrics.BusUnsent(BusUnsentOverflow, 1)
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-queue/"+env.Tenant,
			"конверт не отправлен на шину: очередь шины полна",
			slog.String("tenant", env.Tenant), slog.String("mid", midString(env.Message)),
			slog.Int("queued", queued))
		return
	}
	k.queue = append(k.queue, env)
	k.msgs++
	k.bytes += size
	c.metrics.BusQueue(env.Tenant, k.msgs)
	if !k.busy {
		k.busy = true
		k.idle = make(chan struct{})
		go c.carry(k)
	}
	k.mu.Unlock()
}

// carry — горутина отправителя: отправляет готовые конверты пачками, пока
// очередь не опустеет. Пачка остаётся в счёте очереди, пока send её не
// отпустит, — и в повторе тоже: память отправителя ограничена вместе с ней.
func (c *Core) carry(k *courier) {
	for {
		k.mu.Lock()
		if len(k.queue) == 0 {
			// Как у конвейера (drive): массив всплеска отпускается вместе с
			// горутиной.
			k.queue = nil
			k.busy = false
			close(k.idle)
			k.mu.Unlock()
			return
		}
		batch, size := k.take()
		gen := k.gen
		k.mu.Unlock()

		outcome, cause := c.send(k.tenant, batch)

		k.mu.Lock()
		// Пачку другого поколения вместе с очередью уже сбросила и посчитала
		// остановка (abandonCouriers): исход попытки ей больше не принадлежит —
		// ни счёт, ни запись.
		own := k.gen == gen
		dropped := len(batch)
		switch {
		case !own:
		case outcome == sendAbandoned:
			// Срок остановки вышел, а шина не принимает: остаток очереди ждал
			// бы того же и сбрасывается вместе с пачкой.
			dropped = k.dropQueue()
		default:
			k.msgs -= len(batch)
			k.bytes -= size
		}
		c.metrics.BusQueue(k.tenant, k.msgs)
		k.mu.Unlock()
		if own && outcome != sendOK {
			c.unsent(k.tenant, outcome, dropped, cause)
		}
		if !own {
			c.lateOutcome(k.tenant, outcome, len(batch), cause)
		}
	}
}

// take снимает с головы очереди пачку — подряд идущие конверты в пределах
// busBatchMessages и busBatchBytes, не меньше одного — и байты их тел.
// Вызывается только под k.mu.
func (k *courier) take() ([]Envelope, int) {
	n, size := 0, 0
	for ; n < len(k.queue) && n < busBatchMessages; n++ {
		body := len(k.queue[n].Message.GetBody())
		if n > 0 && size+body > busBatchBytes {
			break
		}
		size += body
	}
	batch := make([]Envelope, n)
	copy(batch, k.queue[:n])
	clear(k.queue[:n])
	k.queue = k.queue[n:]
	return batch, size
}

// dropQueue сбрасывает всё, что в счёте очереди, — пачку в отправке или в
// повторе и очередь за ней — и отдаёт число сброшенных конвертов. Поколение
// растёт: отправитель, чья попытка вернётся позже, свою пачку второй раз не
// посчитает и счёт не уменьшит (carry). Вызывается только под k.mu.
func (k *courier) dropQueue() int {
	lost := k.msgs
	clear(k.queue)
	k.queue = k.queue[:0]
	k.msgs, k.bytes = 0, 0
	k.gen++
	return lost
}

// busyCourier — какой-нибудь занятый отправитель: его имя для отказа и сигнал
// простоя, или nil.
func (c *Core) busyCourier() (string, <-chan struct{}) {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	for tenantID, k := range c.couriers {
		k.mu.Lock()
		busy, idle, queued := k.busy, k.idle, k.msgs
		k.mu.Unlock()
		if busy {
			return fmt.Sprintf("очередь шины арендатора %q (конвертов: %d; висит или лежит шина)", tenantID, queued), idle
		}
	}
	return "", nil
}

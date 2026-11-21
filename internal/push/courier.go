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
// оригинала потолка нет: node_redis сам ставит команды конвейером.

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
// арендатора. Полная очередь — конверт не уходит никому: межинстансная
// доставка потеряна, локальная и запись уже состоялись, и молчать об этом
// нельзя (NFR-13).
func (c *Core) ship(env Envelope) {
	size := len(env.Message.GetBody())
	k := c.courierOf(env.Tenant)
	k.mu.Lock()
	if k.msgs > 0 && (k.msgs+1 > c.busQueueMessages || k.bytes+size > c.busQueueBytes) {
		queued := k.msgs
		k.mu.Unlock()
		// При долгом отказе шины так отбрасывается конверт за конвертом
		// (logrepeat).
		c.metrics.DriverFailed(DriverBus, busOpPublish)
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
// очередь не опустеет.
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
		k.mu.Unlock()

		c.forwardGuarded(k.tenant, batch)

		k.mu.Lock()
		k.msgs -= len(batch)
		k.bytes -= size
		c.metrics.BusQueue(k.tenant, k.msgs)
		k.mu.Unlock()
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

// forwardGuarded отправляет пачку, переживая панику драйвера: горутина
// отправителя одна на арендатора, и упавшая без перехвата роняла бы процесс.
// Паника — отказ каждого конверта пачки, как и отказ Publish.
func (c *Core) forwardGuarded(tenantID string, batch []Envelope) {
	defer func() {
		if p := recover(); p != nil {
			for range batch {
				c.metrics.DriverFailed(DriverBus, busOpPublish)
			}
			c.log.Error("публикация на шину упала с паникой",
				slog.String("tenant", tenantID), slog.Int("envelopes", len(batch)),
				slog.String("panic", fmt.Sprint(p)), slog.String("stack", stack()))
		}
	}()
	c.forward(tenantID, batch)
}

// forward отправляет пачку конвертов остальным инстансам одной операцией в
// сроке bus.op_timeout. Отказ теряет межинстансную доставку, локальная уже
// состоялась (docs/architecture.md §9); какие конверты пачки дошли,
// неизвестно, и отказом считается каждый.
func (c *Core) forward(tenantID string, batch []Envelope) {
	ctx, cancel := opContext(c.busTimeout)
	defer cancel()
	if err := c.bus.Publish(ctx, batch...); err != nil {
		// Недоступная шина отказывает на каждую пачку (logrepeat).
		for range batch {
			c.metrics.DriverFailed(DriverBus, busOpPublish)
		}
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-publish/"+tenantID,
			"публикация на шину не удалась", slog.String("tenant", tenantID),
			slog.Int("envelopes", len(batch)), slog.Any("error", err))
	}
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
			return fmt.Sprintf("очередь шины арендатора %q (конвертов: %d; висит шина)", tenantID, queued), idle
		}
	}
	return "", nil
}

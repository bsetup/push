package push

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Отправитель в шину (ADR-0039): конверты остальным инстансам уходят своей
// горутиной на активного арендатора, из своей ограниченной очереди, в порядке
// mid — его задаёт конвейер, ставящий конверт в очередь после записи и
// рассылки. Конвейер шину не ждёт: зависший Redis за полуоткрытым TCP иначе
// держал бы op_timeout на каждом сообщении и запись, и локальную доставку
// всего арендатора, а отказ шины не должен выводить узел из строя (ADR-0027).
// У оригинала публикация в Redis так же асинхронна.

const (
	// defaultBusQueueMessages и defaultBusQueueBytes — предел очереди
	// отправителя, считая висящий в шине конверт. Значения — те же, что у
	// очереди конвейера, и по той же причине без ключей конфигурации
	// (ADR-0005): это компромисс памяти и терпимости к всплеску.
	defaultBusQueueMessages = 10_000
	defaultBusQueueBytes    = 64 << 20
)

// courier — очередь конвертов одного арендатора и признак живой горутины.
type courier struct {
	mu    sync.Mutex
	queue []Envelope
	msgs  int
	bytes int
	busy  bool
	idle  chan struct{}
}

func (c *Core) courierOf(tenantID string) *courier {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	k := c.couriers[tenantID]
	if k == nil {
		k = &courier{}
		c.couriers[tenantID] = k
	}
	return k
}

// ship ставит конверт в очередь отправителя арендатора. Полная очередь —
// конверт не уходит никому: межинстансная доставка потеряна, локальная и
// запись уже состоялись, и молчать об этом нельзя (NFR-13).
func (c *Core) ship(env Envelope) {
	size := len(env.Message.GetBody())
	k := c.courierOf(env.Tenant)
	k.mu.Lock()
	if k.msgs > 0 && (k.msgs+1 > c.busQueueMessages || k.bytes+size > c.busQueueBytes) {
		queued := k.msgs
		k.mu.Unlock()
		// При долгом отказе шины так отбрасывается конверт за конвертом:
		// журнал получает одну запись на окно, метрика — каждый (П6-12).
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
	if !k.busy {
		k.busy = true
		k.idle = make(chan struct{})
		go c.carry(k)
	}
	k.mu.Unlock()
}

// carry — горутина отправителя: публикует конверты по одному, пока очередь не
// опустеет.
func (c *Core) carry(k *courier) {
	for {
		k.mu.Lock()
		if len(k.queue) == 0 {
			k.busy = false
			close(k.idle)
			k.mu.Unlock()
			return
		}
		env := k.queue[0]
		k.queue[0] = Envelope{}
		k.queue = k.queue[1:]
		k.mu.Unlock()

		c.forwardGuarded(env)

		k.mu.Lock()
		k.msgs--
		k.bytes -= len(env.Message.GetBody())
		k.mu.Unlock()
	}
}

// forwardGuarded отправляет конверт, переживая панику драйвера: горутина
// отправителя одна на арендатора, и упавшая без перехвата роняла бы процесс.
func (c *Core) forwardGuarded(env Envelope) {
	defer func() {
		if p := recover(); p != nil {
			c.metrics.DriverFailed(DriverBus, busOpPublish)
			c.log.Error("публикация на шину упала с паникой",
				slog.String("tenant", env.Tenant), slog.String("panic", fmt.Sprint(p)),
				slog.String("stack", stack()))
		}
	}()
	c.forward(env)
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

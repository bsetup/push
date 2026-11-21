package push

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// Drain дожидается, пока опустеют конвейеры и очереди шины всех арендаторов
// (ADR-0039). Остановке это нужно ради групп, чей ожидающий ушёл раньше
// исполнения (Core.execute), и ради конвертов, ещё не ушедших на шину:
// закрыть драйверы под ними значило бы потерять уже принятые публикации.
// Срок вышел — отказ называет, чья очередь не опустела: у конвейера это
// сообщения (висит хранилище), у очереди шины — конверты остальным инстансам
// (висит или лежит шина), и разбирать их надо по-разному. С этого момента
// отправители в шину отказавших пачек не повторяют: пачка в отправке или в
// повторе и очередь за ней сбрасываются с записью и счётчиком до возврата
// Drain (abandonCouriers), и висящая или лежащая шина не держит остановку
// дольше её срока. Решение необратимо: Drain зовёт только остановка процесса.
func (c *Core) Drain(ctx context.Context) error {
	for {
		what, idle := c.busyLine()
		if idle == nil {
			what, idle = c.busyCourier()
		}
		if idle == nil {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			c.abandonCouriers()
			return fmt.Errorf("%s не опустела к сроку: %w", what, ctx.Err())
		}
	}
}

// abandonCouriers — срок остановки вышел. Каждый отправитель в шину теряет
// всё, что держит, — пачку в отправке или в повторе и очередь за ней, — и
// повторов больше нет: giveUp прерывает и паузу повтора, и идущую попытку.
// Сброшенное считается и записывается здесь, до возврата Drain, одной
// записью на всех арендаторов: следом процесс закрывает драйверы и выходит,
// а попытка, отмены не слышащая, — go-redis дочитывает сокет до срока
// чтения, — вернулась бы после последней записи остановки или не вернулась
// вовсе. Очереди снимаются раньше отмены: отправитель, отпущенный ею, видит
// новое поколение очереди и своей пачки второй раз не считает. Попытка,
// успевшая всё же после срока или закончившаяся у самого срока, отправит
// пачку, посчитанную сброшенной.
func (c *Core) abandonCouriers() {
	c.linesMu.Lock()
	couriers := make([]*courier, 0, len(c.couriers))
	for _, k := range c.couriers {
		couriers = append(couriers, k)
	}
	c.linesMu.Unlock()

	total := 0
	var tenants []string
	for _, k := range couriers {
		k.mu.Lock()
		n := k.dropQueue()
		if n > 0 {
			c.metrics.BusQueue(k.tenant, 0)
		}
		k.mu.Unlock()
		if n > 0 {
			total += n
			tenants = append(tenants, k.tenant)
		}
	}
	c.giveUp()
	if total == 0 {
		return
	}
	c.metrics.BusUnsent(BusUnsentShutdown, total)
	slices.Sort(tenants)
	named := tenants[:min(len(tenants), abandonedNamed)]
	c.log.Error(abandonedRecord, slog.Int("envelopes", total), slog.Int("tenants", len(tenants)),
		slog.String("tenant", strings.Join(named, ",")))
}

// abandonedNamed — сколько арендаторов называет запись о сбросе на остановке:
// при тысячах арендаторов полный список сделал бы запись неподъёмной, а число
// их и так в атрибуте tenants.
const abandonedNamed = 5

// busyLine — какой-нибудь занятый конвейер: его имя для отказа и сигнал
// простоя, или nil.
func (c *Core) busyLine() (string, <-chan struct{}) {
	c.linesMu.Lock()
	defer c.linesMu.Unlock()
	for tenantID, l := range c.lines {
		l.mu.Lock()
		busy, idle, queued := l.busy, l.idle, l.msgs
		l.mu.Unlock()
		if busy {
			return fmt.Sprintf(
				"очередь конвейера публикаций арендатора %q (сообщений: %d; висит хранилище)",
				tenantID,
				queued,
			), idle
		}
	}
	return "", nil
}

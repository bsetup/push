package push

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Повтор отказавшей пачки (ADR-0080). Отказ Bus.Publish не теряет конверты:
// отправитель держит пачку и повторяет её целиком, по порядку, с растущей
// паузой, пока шина её не примет, а новые конверты тем временем копятся в той
// же очереди в её пределах — пачка в повторе их занимает. Повтор после
// неизвестного исхода (срок операции) может дать на шине дубль; приёмник
// отбросит его по номеру (sequence.go). Без повтора короткий сбой Redis
// оставлял бы разрыв номеров у каждого соседа, а с ним — волну
// переподключений клиентов арендатора по всему кластеру.
//
// Не повторяются пачка, упавшая с паникой, и пачка, которую драйвер отверг
// как неотправляемую (ErrUnsendable): обе отказали бы снова на каждой попытке.
// Они сбрасываются, их номера израсходованы. Остановка (Drain) повтор
// прекращает, когда выходит её срок: пачка в отправке или в повторе и вся
// очередь за ней сбрасываются (abandonCouriers в drain.go).

const (
	// defaultBusRetryDelay — пауза перед первым повтором отказавшей пачки,
	// defaultBusRetryMaxDelay — её потолок. Пауза удваивается на каждом отказе
	// подряд: короткий сбой (переключение мастера, обрыв соединения пула)
	// повторяется за доли секунды, а долгий не превращает отправителей всех
	// арендаторов в поток попыток. Потолок ниже, чем у переподключения
	// подписки (redis/bus.go): очередь шины тем временем копится, и каждая
	// секунда после подъёма шины — конверты, которые могут не поместиться.
	defaultBusRetryDelay    = 100 * time.Millisecond
	defaultBusRetryMaxDelay = 5 * time.Second
)

// publishPanicError — публикация пачки упала с паникой (attempt): значение и
// стек для записи, которую пишет carry, если пачка ещё его (unsent).
type publishPanicError struct {
	value any
	stack string
}

func (p *publishPanicError) Error() string {
	return fmt.Sprintf("паника при публикации на шину: %v", p.value)
}

// sendOutcome — чем кончилась отправка пачки (send).
type sendOutcome int

const (
	sendOK        sendOutcome = iota // шина пачку приняла
	sendPanicked                     // публикация упала с паникой: сбросить без повтора
	sendRefused                      // драйвер отверг пачку (ErrUnsendable): сбросить без повтора
	sendAbandoned                    // срок остановки вышел: сбросить вместе с очередью
)

// send отправляет пачку, повторяя отказ, пока шина её не примет, и отдаёт
// исход и отказ последней попытки. Сбросы send не считает: пачку к этому
// времени могла сбросить и посчитать остановка (abandonCouriers), и решает
// carry — под k.mu, по поколению очереди. Отказ драйвера считается один раз
// на пачку, при первой попытке, — пачка одна операция, сколько бы попыток она
// ни заняла, — но не после срока остановки: тогда попытку отменил он, а не
// отказал драйвер. Попытки сверх первой считает BusRetried.
func (c *Core) send(tenantID string, batch []Envelope) (sendOutcome, error) {
	delay := c.busRetryDelay
	for attempt := 1; ; attempt++ {
		err := c.attempt(batch)
		if err == nil {
			return sendOK, nil
		}
		if attempt == 1 && !c.stopping() {
			c.metrics.DriverFailed(DriverBus, busOpPublish)
		}
		var panicked *publishPanicError
		switch {
		case errors.As(err, &panicked):
			return sendPanicked, err
		case errors.Is(err, ErrUnsendable):
			return sendRefused, err
		case c.stopping():
			return sendAbandoned, err
		}
		// Лежащая шина отказывает на каждой попытке (logrepeat).
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-publish/"+tenantID,
			"публикация на шину не удалась, пачка будет отправлена повторно", slog.String("tenant", tenantID),
			slog.Int("envelopes", len(batch)), slog.Duration("delay", delay), slog.Any("error", err))
		if !c.pause(delay) {
			return sendAbandoned, err
		}
		c.metrics.BusRetried()
		delay = nextBusRetryPause(delay, c.busRetryMaxDelay)
	}
}

// attempt — одна попытка отправить пачку остальным инстансам в сроке
// bus.op_timeout. Срок остановки её отменяет (halt). Паника драйвера
// перехватывается и становится publishPanicError: горутина отправителя одна
// на арендатора, и упавшая без перехвата роняла бы процесс.
func (c *Core) attempt(batch []Envelope) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = &publishPanicError{value: p, stack: stack()}
		}
	}()
	ctx, cancel := c.attemptContext()
	defer cancel()
	return c.bus.Publish(ctx, batch...)
}

// attemptContext — контекст одной попытки: срок bus.op_timeout (ноль —
// драйвер ограничит сам) и отмена по сроку остановки. Отмену слышит не всякий
// драйвер: go-redis дочитывает сокет до срока чтения, — поэтому сброшенное
// остановкой Drain считает сам, не дожидаясь попытки.
func (c *Core) attemptContext() (context.Context, context.CancelFunc) {
	if c.busTimeout <= 0 {
		return context.WithCancel(c.halt)
	}
	return context.WithTimeout(c.halt, c.busTimeout)
}

// pause ждёт паузу повтора. false — срок остановки вышел раньше (Drain).
func (c *Core) pause(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-c.halt.Done():
		return false
	}
}

// stopping — вышел ли срок остановки: отказавшую пачку больше не повторяют.
func (c *Core) stopping() bool { return c.halt.Err() != nil }

// unsent сообщает о конвертах, которые сбросил сам отправитель: пачке с
// паникой или отвергнутой драйвером и — после срока остановки — пачке и
// очереди за ней. Зовёт его carry вне k.mu и только о пачке своего поколения
// очереди. Счётчик — раньше записи: кто дождался записи, видит и счёт.
func (c *Core) unsent(tenantID string, outcome sendOutcome, envelopes int, cause error) {
	switch outcome {
	case sendPanicked:
		c.metrics.BusUnsent(BusUnsentPanic, envelopes)
		p := panicOf(cause)
		c.log.Error("публикация на шину упала с паникой",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes),
			slog.String("panic", fmt.Sprint(p.value)), slog.String("stack", p.stack))
	case sendRefused:
		c.metrics.BusUnsent(BusUnsentRefused, envelopes)
		c.repeats.Log(context.Background(), c.log, slog.LevelError, "bus-refused/"+tenantID,
			"пачка не отправлена на шину: драйвер её отверг, повтор не поможет",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendAbandoned:
		c.metrics.BusUnsent(BusUnsentShutdown, envelopes)
		c.log.Error(abandonedRecord,
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendOK:
	}
}

// lateOutcome сообщает об исходе попытки, вернувшейся после того, как пачку
// уже сбросила и посчитала остановка (abandonCouriers): счёт не меняется —
// пачка уже в bus_unsent_total{reason="shutdown"}, — но и молчать нельзя.
// Паника драйвера — дефект, и стек — единственная её улика; отказ
// ErrUnsendable назван тоже. Запись может лечь после «остановка завершена» или
// не успеть до выхода процесса. Отменённая попытка и успех не пишутся: их
// исход сказан записью остановки.
func (c *Core) lateOutcome(tenantID string, outcome sendOutcome, envelopes int, cause error) {
	switch outcome {
	case sendPanicked:
		p := panicOf(cause)
		c.log.Error("публикация на шину упала с паникой после срока остановки: пачка уже посчитана сброшенной",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes),
			slog.String("panic", fmt.Sprint(p.value)), slog.String("stack", p.stack))
	case sendRefused:
		c.log.Error("пачка отвергнута драйвером после срока остановки: она уже посчитана сброшенной",
			slog.String("tenant", tenantID), slog.Int("envelopes", envelopes), slog.Any("error", cause))
	case sendOK, sendAbandoned:
	}
}

// panicOf — паника из исхода sendPanicked: значение и стек.
func panicOf(cause error) *publishPanicError {
	p := &publishPanicError{value: cause}
	errors.As(cause, &p)
	return p
}

// abandonedRecord — запись о конвертах, сброшенных после срока остановки.
const abandonedRecord = "конверты не отправлены на шину: срок остановки вышел, шина не принимает"

// nextBusRetryPause — пауза следующего повтора: вдвое дольше прежней, но не
// дольше потолка.
func nextBusRetryPause(prev, ceiling time.Duration) time.Duration { return min(2*prev, ceiling) }

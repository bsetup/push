package push

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// catchUpLimit — сколько живых сообщений подписка копит, пока читает историю.
// Соединение уже в реестре (I2), а писатель транспорта ещё не запущен: без
// этого списка долгое чтение истории переполнило бы буфер писателя, и
// соединение закрылось бы раньше первого кадра (ADR-0005). Хранятся указатели
// на сообщения рассылки — те же, что у остальных соединений, — а не копии тел.
// Ровно столько собирается целиком; пришло больше — докачка обрезается по
// собранному префиксу (trim), остальное клиент получит следом.
const catchUpLimit = 1000

// catchUp читает историю после курсора, пока соединение уже стоит в реестре,
// и собирает докачку подписки: выборку истории, а следом — живые сообщения,
// пришедшие за время чтения и в выборку не попавшие (ADR-0039).
//
// Сбор живого кончается не с возвратом выборки, а с концом партии, которую
// конвейер исполняет в этот момент (см. settle, ADR-0040). Выборка могла
// увидеть часть партии: n из [m → A, n → B], если ключи прочитаны без общего
// снимка, или s из [e (expiry 0), s]. Рассылка m и e тогда идёт после
// возврата выборки, и без ожидания они легли бы в буфер соединения уже после
// ответа: long-polling выбросил бы их вместе с соединением, а курсор ответа
// (n или s) уже за ними (поправка ADR-0039). Дождавшись партии, подписка
// находит её рассылку в буфере соединения.
func (c *Core) catchUp(
	ctx context.Context,
	tenantID string,
	refs []channel.Ref,
	cursor protocol.MessageID,
	sub *Subscription,
) error {
	live := collect(sub.Conn)
	// Паника драйвера в чтении истории уходит наверх, к net/http, мимо stop:
	// без этого сборщик ждал бы остановки вечно.
	defer live.halt()
	start := time.Now()
	msgs, err := c.store.Since(ctx, tenantID, refs, cursor)
	c.observeStore(StoreOpSince, start, err)
	if err == nil {
		if werr := c.settle(ctx, tenantID); werr != nil {
			// Клиент ушёл или процесс останавливается — тем же кодом 4011,
			// что у ожидания партии перед регистрацией (Subscribe).
			err = fmt.Errorf("подписка не дождалась партии публикаций, видимой в выборке: %w", werr)
		}
	}
	early, more := live.stop()
	if err != nil {
		return fmt.Errorf("%w: арендатор %q, курсор %s: %v", ErrLastMessages, tenantID, cursor, err)
	}

	reason := incomplete(sub.Conn, more)
	switch reason {
	case CatchUpEvicted:
		// Соединение вытеснено лимитом канала и снято с учёта: докачку ему
		// не отдать, и вместо неё клиент получает тот же 4029, что при
		// вытеснении после подписки (FR-35, ADR-0039).
		c.metrics.CatchUpTruncated(reason)
		c.log.Warn("подписка вытеснена лимитом канала, пока читала историю",
			slog.String("tenant", tenantID), slog.String("cursor", cursor.String()))
		return fmt.Errorf("%w: арендатор %q, курсор %s", ErrEvicted, tenantID, cursor)
	case CatchUpResync:
		// Собранное лежало в очереди соединения, снятого восстановлением
		// шины или разрывом номеров её конвертов, а такое не отдаётся
		// (hub.ReasonResync, ADR-0044, ADR-0080). Выборка
		// без собранного перешагнула бы его: конец партии бывает в выборке,
		// а её начало — только в собранном (см. выше). Докачка пуста, и
		// отданное — только курсор: опрос ответит 304 с ним, WebSocket
		// закроется кодом 1012, и клиент докачает всё по своему курсору.
		// Запись журнала одна на все снятые соединения, и пишет её приём
		// с шины (Core.resync, Core.admit).
		c.metrics.CatchUpTruncated(reason)
		sub.Backlog, sub.seen = merge(nil, nil, cursor)
		return nil
	}

	sub.Backlog, sub.seen = merge(msgs, early, cursor)
	if reason != "" {
		last := trim(sub, early, cursor)
		c.metrics.CatchUpTruncated(reason)
		c.log.Warn("докачка обрезана: живое за время чтения истории собрано не целиком",
			slog.String("tenant", tenantID), slog.String("cursor", cursor.String()),
			slog.String("reason", reason), slog.Int("collected", len(early)),
			slog.String("last", midString(last)), slog.Int("backlog", len(sub.Backlog)))
	}
	return nil
}

// incomplete называет причину, по которой живое собрано не целиком, или "".
// Предел списка сам по себе не причина: ровно catchUpLimit сообщений
// собраны целиком, причина — только оставшееся за ним в буфере. Снятие
// восстановлением шины или разрывом номеров — причина при любом собранном:
// конверты соединению не пришли (ADR-0044, ADR-0080). Остальные значения
// Reason (активно, снято) живое не обрывают, и решает предел списка.
func incomplete(conn *hub.Conn, more bool) string {
	switch conn.Reason() { //nolint:exhaustive // прочие причины живое не обрывают, решает предел списка
	case hub.ReasonEvicted:
		return CatchUpEvicted
	case hub.ReasonOverflow:
		return CatchUpOverflow
	case hub.ReasonResync:
		return CatchUpResync
	}
	if more {
		return CatchUpLimit
	}
	return ""
}

// merge собирает докачку по возрастанию mid из выборки истории и живого, в
// неё не попавшего, и множество уже отданного: mid выборки и курсор.
// Дописывает и сортирует выборку на месте: её срез отдан ядру (Store.Since).
func merge(msgs, early []*pb.OutgoingMessage, cursor protocol.MessageID) ([]*pb.OutgoingMessage, map[string]struct{}) {
	seen := make(map[string]struct{}, len(msgs)+1)
	seen[string(cursor.Bytes())] = struct{}{}
	for _, m := range msgs {
		seen[string(m.GetId())] = struct{}{}
	}
	backlog := msgs
	added := false
	for _, m := range early {
		if _, dup := seen[string(m.GetId())]; !dup {
			backlog = append(backlog, m)
			added = true
		}
	}
	if added {
		// Выборка истории идёт по возрастанию mid, живые — тоже (I1), но
		// выборка обрезается пределами докачки, и живое сообщение может
		// оказаться меньше последнего в ней. Клиент берёт курсором mid
		// последнего события ответа, поэтому порядок обязан быть общим.
		slices.SortStableFunc(backlog, func(a, b *pb.OutgoingMessage) int {
			return bytes.Compare(a.GetId(), b.GetId())
		})
	}
	return backlog, seen
}

// trim обрезает докачку по префиксу собранного живого и возвращает его
// последнее сообщение (ADR-0039). Живое приходит в порядке mid (I1), поэтому
// собранное — полный префикс до X, наибольшего собранного mid: всё меньшее
// либо в выборке, либо собрано, а несобранное и потерянное переполнением —
// больше X. История с mid больше X уходит из ответа и из множества
// отданного: long-polling получит её запросом по курсору X, WebSocket —
// следом из буфера писателя, а переполнив его, закроется и докачает
// (ADR-0005, ADR-0043). Префикс вместо отказа: отказ с тем же курсором при
// медленном Since и плотном потоке повторялся бы без конца.
func trim(sub *Subscription, early []*pb.OutgoingMessage, cursor protocol.MessageID) *pb.OutgoingMessage {
	limit := cursor.Bytes()
	var last *pb.OutgoingMessage
	for _, m := range early {
		if bytes.Compare(m.GetId(), limit) > 0 {
			limit, last = m.GetId(), m
		}
	}
	kept := sub.Backlog[:0:0]
	for _, m := range sub.Backlog {
		if bytes.Compare(m.GetId(), limit) <= 0 {
			kept = append(kept, m)
			continue
		}
		delete(sub.seen, string(m.GetId()))
	}
	sub.Backlog = kept
	return last
}

// collector копит живые сообщения соединения, пока подписка читает историю.
type collector struct {
	conn *hub.Conn
	done chan struct{}
	got  chan []*pb.OutgoingMessage
	once sync.Once
}

func collect(conn *hub.Conn) *collector {
	k := &collector{conn: conn, done: make(chan struct{}), got: make(chan []*pb.OutgoingMessage, 1)}
	go func() {
		var early []*pb.OutgoingMessage
		for len(early) < catchUpLimit {
			select {
			case <-conn.Ready():
				// Собранное уходит в докачку подписки, а не в окно писателя:
				// буфер писателя оно не занимает.
				early = k.drain(early)
			case <-k.done:
				// Сигнал остановки и сообщение в буфере бывают готовы
				// одновременно, и select выбирает между ними случайно; всё,
				// что разослано до остановки, уже лежит в буфере — его и
				// дочитываем, не дожидаясь нового.
				k.got <- k.drain(early)
				return
			}
		}
		<-k.done
		k.got <- early
	}()
	return k
}

// drain дочитывает буфер соединения без ожидания, до предела списка.
func (k *collector) drain(early []*pb.OutgoingMessage) []*pb.OutgoingMessage {
	for len(early) < catchUpLimit {
		o := k.conn.Take()
		if o == nil {
			return early
		}
		k.conn.Release(o)
		early = append(early, o.Message)
	}
	return early
}

// stop прекращает сбор и отдаёт собранное и признак, что за пределом списка в
// буфере осталось ещё. Пришедшее после остаётся в буфере соединения — его
// вычитает писатель транспорта, и mid у него больше всего, что вернула выборка
// (I1).
func (k *collector) stop() ([]*pb.OutgoingMessage, bool) {
	k.halt()
	early := <-k.got
	return early, len(early) >= catchUpLimit && k.conn.Queued() > 0
}

// halt прекращает сбор, не забирая собранного: сборщик кладёт его в
// буферизованный got и выходит. Повторный вызов, в том числе после stop, ничего
// не делает.
func (k *collector) halt() { k.once.Do(func() { close(k.done) }) }

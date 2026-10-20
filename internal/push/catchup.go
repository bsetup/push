package push

import (
	"bytes"
	"context"
	"fmt"
	"slices"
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
// Упёршись в предел, подписка не ручается за докачку без пропусков и
// отказывает кодом 4011: клиент повторит запрос с тем же курсором.
const catchUpLimit = 1000

// catchUp читает историю после курсора, пока соединение уже стоит в реестре,
// и собирает докачку подписки: выборку истории, а следом — живые сообщения,
// пришедшие за время чтения и в выборку не попавшие (ADR-0039).
func (c *Core) catchUp(ctx context.Context, tenantID string, refs []channel.Ref, cursor protocol.MessageID, sub *Subscription) error {
	live := collect(sub.Conn)
	start := time.Now()
	msgs, err := c.store.Since(ctx, tenantID, refs, cursor)
	c.observeStore(StoreOpSince, start, err)
	early, full := live.stop()
	if err != nil {
		// Отказ чтения истории виден клиенту — в отличие от отказа записи
		// при публикации, о котором издатель не узнаёт (ADR-0004).
		return fmt.Errorf("%w: арендатор %q, курсор %s: %v", ErrLastMessages, tenantID, cursor, err)
	}
	if err := intact(sub.Conn, full); err != nil {
		return fmt.Errorf("%w: арендатор %q, курсор %s", err, tenantID, cursor)
	}

	sub.seen = make(map[string]struct{}, len(msgs)+1)
	sub.seen[string(cursor.Bytes())] = struct{}{}
	for _, m := range msgs {
		sub.seen[string(m.GetId())] = struct{}{}
	}

	sub.Backlog = msgs
	added := false
	for _, m := range early {
		if !sub.Seen(m) {
			sub.Backlog = append(sub.Backlog, m)
			added = true
		}
	}
	if added {
		// Выборка истории идёт по возрастанию mid, живые — тоже (I1), но
		// выборка обрезается пределами докачки, и живое сообщение может
		// оказаться меньше последнего в ней. Клиент берёт курсором mid
		// последнего события ответа, поэтому порядок обязан быть общим.
		slices.SortStableFunc(sub.Backlog, func(a, b *pb.OutgoingMessage) int {
			return bytes.Compare(a.GetId(), b.GetId())
		})
	}
	return nil
}

// intact проверяет, что живое за время чтения истории собрано целиком. Докачка
// отвечает за всё до своего последнего mid, а у разосланного, но не собранного
// туда нет пути: long-polling с непустой докачкой отвечает только ею. Поэтому
// сбор, упёршийся в предел, и соединение, которое реестр снял за это время,
// — отказ, а не дырявая докачка.
func intact(conn *hub.Conn, full bool) error {
	switch r := conn.Reason(); {
	case r == hub.ReasonEvicted:
		// Вытеснение лимитом канала — тем же кодом 4029, что и вытеснение
		// после подписки (FR-35).
		return ErrEvicted
	case r != hub.ReasonActive:
		return fmt.Errorf("%w: соединение снято за время чтения истории (%s)", ErrLastMessages, r)
	case full:
		return fmt.Errorf("%w: живых сообщений за время чтения истории не меньше %d", ErrLastMessages, catchUpLimit)
	}
	return nil
}

// collector копит живые сообщения соединения, пока подписка читает историю.
type collector struct {
	conn *hub.Conn
	done chan struct{}
	got  chan []*pb.OutgoingMessage
}

func collect(conn *hub.Conn) *collector {
	k := &collector{conn: conn, done: make(chan struct{}), got: make(chan []*pb.OutgoingMessage, 1)}
	go func() {
		var early []*pb.OutgoingMessage
		for len(early) < catchUpLimit {
			select {
			case m := <-conn.Out():
				early = append(early, m)
			case <-k.done:
				// Сигнал остановки и сообщение в буфере бывают готовы
				// одновременно, и select выбирает между ними случайно; всё,
				// что разослано до возврата Since, уже лежит в буфере — его
				// и дочитываем, не дожидаясь нового.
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
		select {
		case m := <-k.conn.Out():
			early = append(early, m)
		default:
			return early
		}
	}
	return early
}

// stop прекращает сбор и отдаёт собранное и признак, что список упёрся в
// предел. Пришедшее после остаётся в буфере соединения — его вычитает писатель
// транспорта, и mid у него больше всего, что вернула выборка (I1).
func (k *collector) stop() ([]*pb.OutgoingMessage, bool) {
	close(k.done)
	early := <-k.got
	return early, len(early) >= catchUpLimit
}

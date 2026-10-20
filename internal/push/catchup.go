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
// Сверх предела сообщения остаются в буфере писателя с его правилом
// переполнения: клиент переподключится и докачает по mid.
const catchUpLimit = 1000

// catchUp читает историю после курсора, пока соединение уже стоит в реестре,
// и собирает докачку подписки: выборку истории, а следом — живые сообщения,
// пришедшие за время чтения и в выборку не попавшие (ADR-0039).
func (c *Core) catchUp(ctx context.Context, tenantID string, refs []channel.Ref, cursor protocol.MessageID, sub *Subscription) error {
	live := collect(sub.Conn)
	start := time.Now()
	msgs, err := c.store.Since(ctx, tenantID, refs, cursor)
	c.observeStore(StoreOpSince, start, err)
	early := live.stop()
	if err != nil {
		// Отказ чтения истории виден клиенту — в отличие от отказа записи
		// при публикации, о котором издатель не узнаёт (ADR-0004).
		return fmt.Errorf("%w: арендатор %q, курсор %s: %v", ErrLastMessages, tenantID, cursor, err)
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

// collector копит живые сообщения соединения, пока подписка читает историю.
type collector struct {
	done chan struct{}
	got  chan []*pb.OutgoingMessage
}

func collect(conn *hub.Conn) *collector {
	k := &collector{done: make(chan struct{}), got: make(chan []*pb.OutgoingMessage, 1)}
	go func() {
		var early []*pb.OutgoingMessage
		for len(early) < catchUpLimit {
			select {
			case m := <-conn.Out():
				early = append(early, m)
			case <-k.done:
				k.got <- early
				return
			}
		}
		<-k.done
		k.got <- early
	}()
	return k
}

// stop прекращает сбор и отдаёт собранное. Пришедшее после остаётся в буфере
// соединения — его вычитает писатель транспорта.
func (k *collector) stop() []*pb.OutgoingMessage {
	close(k.done)
	return <-k.got
}

package transport

import (
	"context"
	"time"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// defaultBatchWindow — окно коалесцирования исходящих сообщений. Значение
// принадлежит внешнему контракту (FR-17, site/content/docs/compatibility/websocket.md §8.2) и ключа
// конфигурации не имеет: клиент рассчитывает на задержку доставки не больше
// этой величины, а не на настройку эксплуатанта.
const defaultBatchWindow = 400 * time.Millisecond

// pendingItem — то, что ждёт отдачи в окне коалесцирования: исходящее
// сообщение рассылки или ответ команды клиента. Писатель у соединения один, а
// источников два (ADR-0005).
type pendingItem struct {
	out   *protocol.Outgoing
	reply *pb.Response
}

// size — цена элемента в окне: у сообщения цена в буфере писателя, у ответа
// команды размер кадра.
func (it pendingItem) size() int64 {
	if it.out != nil {
		return it.out.Size()
	}
	return int64(protoSize(it.reply))
}

// write — единственная горутина-писатель соединения (ADR-0005, NFR-25).
// Правило окна повторяет оригинал (websocket.js:34-92): первый ответ уходит
// немедленно и открывает окно, всё пришедшее за окно копится и уходит одним
// кадром по его истечении, после чего окно закрывается, и следующий ответ
// снова уходит немедленно.
//
// Накопленное в окне ограничено: дойдя до половины буфера писателя, оно уходит
// кадром раньше конца окна, а окно продолжается. Сообщение занимает буфер
// писателя (hub.Conn.Release) до тех пор, пока его кадр не записан: очередь,
// окно и запись делят один предел (ADR-0043).
func (w *wsSession) write(ctx context.Context, backlog []*pb.OutgoingMessage) {
	var (
		pending []pendingItem
		held    int64
		timer   *time.Timer
		// window — канал таймера окна; nil, пока окно закрыто, и ветка
		// select по нему тогда не срабатывает.
		window <-chan time.Time
	)
	flushAt := w.srv.core.Hub().BufferBytes() / 2

	// Контекст записей один на сессию. Отмену сессии он не слушает, а
	// переполнение буфера писателя его отменяет и обрывает начатую запись
	// (причины в dispatch).
	writes, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	stopAbort := context.AfterFunc(w.conn.Context(), func() {
		if w.conn.Reason() == hub.ReasonOverflow {
			abort()
		}
	})
	defer stopAbort()
	w.writes = writes

	defer func() {
		if timer != nil {
			timer.Stop()
		}
		w.release(pending)
		// Конец писателя — конец соединения: читатель ждёт закрытия сокета, и
		// без этого он остался бы висеть на чтении навсегда. Уже закрытое
		// соединение вызов не трогает.
		_ = w.sock.CloseNow()
	}()

	flushWithin := func(limit time.Duration) bool {
		batch := pending
		pending, held = nil, 0
		defer w.release(batch)
		return w.dispatch(batch, limit)
	}
	flush := func() bool { return flushWithin(w.srv.wsWriteTimeout) }
	// last отдаёт накопленное перед закрытием: окно и всё, что уже лежит в
	// очереди, иначе эфемерное сообщение (expiry = 0) терялось бы насовсем.
	// Срок для него closeGrace, а не wsWriteTimeout.
	last := func() {
		pending = w.takeQueued(pending)
		if len(pending) > 0 {
			flushWithin(w.srv.closeGrace)
		}
	}
	send := func(it pendingItem) bool {
		if window != nil {
			pending = append(pending, it)
			held += it.size()
			if held >= flushAt {
				// Окно ещё идёт, а накоплено уже полбуфера: кадр уходит
				// сейчас, иначе окно копило бы без предела.
				return flush()
			}
			return true
		}
		ok := w.dispatch([]pendingItem{it}, w.srv.wsWriteTimeout)
		w.release([]pendingItem{it})
		if !ok {
			return false
		}
		timer = time.NewTimer(defaultBatchWindow)
		window = timer.C
		return true
	}

	// Докачка по курсору уходит одним Response со всеми сообщениями, как её
	// собирает addToAdapter оригинала (application.js:150-158), и открывает
	// окно наравне с любым другим ответом.
	if len(backlog) > 0 {
		if !w.dispatch([]pendingItem{{reply: outgoingResponse(backlog)}}, w.srv.wsWriteTimeout) {
			return
		}
		timer = time.NewTimer(defaultBatchWindow)
		window = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			// Остановка: накопленное уходит до 1001.
			if shuttingDown(w.rq.http.Context()) {
				last()
			}
			w.closeOnContext()
			return

		case <-w.conn.Done():
			// Вытеснение: накопленное уходит до 4029. Клиент читает, а лежащее в
			// очереди до вытеснения новое соединение пары не получит: оно
			// встало в реестр позже. Переполнение: накопленное выбрасывается,
			// клиент не читает, и своё он докачает по mid (ADR-0005).
			// Снятие ради докачки пропущенного на шине: выбрасывается тоже
			// (ReasonResync, ADR-0044, ADR-0080).
			if w.conn.Reason() == hub.ReasonEvicted {
				last()
			}
			w.closeReason(w.conn.Reason())
			return

		case <-w.conn.Ready():
			o := w.conn.Take()
			if o == nil {
				continue
			}
			if w.conn.Reason() == hub.ReasonResync {
				// Снятие ради докачки пропущенного на шине уже случилось, а
				// select выбрал сообщение: оно не отдаётся, а следующий круг
				// закроет соединение кодом 1012 (ADR-0044, ADR-0080).
				w.conn.Release(o)
				continue
			}
			if w.seen(o.Message) {
				// Живая копия того, что уже ушло докачкой: соединение встало в
				// реестр раньше чтения истории (ADR-0039).
				w.conn.Release(o)
				continue
			}
			if !send(pendingItem{out: o}) {
				return
			}

		case resp := <-w.replies:
			if !send(pendingItem{reply: resp}) {
				return
			}

		case <-window:
			timer, window = nil, nil
			if len(pending) == 0 {
				// Пустое окно кадра не порождает: оригинал не шлёт пустой batch
				// (websocket.js:80-88).
				continue
			}
			if !flush() {
				return
			}
		}
	}
}

// takeQueued забирает в окно всё, что уже лежит в очереди соединения, не
// дожидаясь нового.
func (w *wsSession) takeQueued(pending []pendingItem) []pendingItem {
	for {
		o := w.conn.Take()
		if o == nil {
			return pending
		}
		if w.seen(o.Message) {
			w.conn.Release(o)
			continue
		}
		pending = append(pending, pendingItem{out: o})
	}
}

// release освобождает в буфере писателя цену отданных или выброшенных
// сообщений.
func (w *wsSession) release(items []pendingItem) {
	for _, it := range items {
		if it.out != nil {
			w.conn.Release(it.out)
		}
	}
}

// outgoingResponse — ответ подписки: сообщения внутри одного Response.
func outgoingResponse(msgs []*pb.OutgoingMessage) *pb.Response {
	return &pb.Response{Command: &pb.Response_OutgoingMessages{
		OutgoingMessages: &pb.OutgoingMessagesResponse{Messages: msgs},
	}}
}

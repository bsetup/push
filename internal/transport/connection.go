package transport

import (
	"context"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Connection — соединение реестра глазами транспорта. Реестр в сокет не пишет:
// он кладёт сообщение в очередь соединения, а вычитывает её
// транспорт — long-polling здесь, горутина-писатель WebSocket в ws_writer.go
// (site/content/docs/architecture/delivery.md §8, ADR-0005).
type Connection struct {
	conn *hub.Conn

	// seen — сообщения, уже отданные клиенту докачкой или его курсором
	// (push.Subscription.Seen): соединение встаёт в реестр раньше чтения
	// истории, и их живые копии пропускаются (ADR-0039).
	seen func(*pb.OutgoingMessage) bool
}

// newConnection оборачивает соединение реестра; nil вместо seen означает, что
// пропускать нечего.
func newConnection(c *hub.Conn, seen func(*pb.OutgoingMessage) bool) *Connection {
	if seen == nil {
		seen = func(*pb.OutgoingMessage) bool { return false }
	}
	return &Connection{conn: c, seen: seen}
}

// Next ждёт очередное сообщение соединения. Три исхода различаются парой
// возвращаемых значений:
//
//   - сообщение и hub.ReasonActive — пришло сообщение;
//   - nil и причина, отличная от hub.ReasonActive, — реестр снял соединение;
//   - nil и hub.ReasonActive — истёк контекст ожидания.
//
// Взятое сообщение сразу отпускает буфер писателя (hub.Conn.Release): опрос
// отдаёт одно сообщение и закрывается, копить ему нечего.
func (c *Connection) Next(ctx context.Context) (*protocol.Outgoing, hub.Reason) {
	for {
		select {
		case <-c.conn.Ready():
			o := c.conn.Take()
			if o == nil {
				continue
			}
			c.conn.Release(o)
			if c.conn.Reason() == hub.ReasonResync {
				// Готовы и сообщение, и снятие, а select выбрал сообщение:
				// после снятия ради докачки пропущенного на шине лежащее в
				// очереди не отдаётся (см. ветку Done ниже).
				return nil, hub.ReasonResync
			}
			if c.seen(o.Message) {
				continue
			}
			return o, hub.ReasonActive

		case <-c.conn.Done():
			reason := c.conn.Reason()
			if reason.Code() != 0 {
				// Вытеснение лимитом (4029) клиенту важнее очередного
				// сообщения: связь всё равно занята более новым соединением,
				// и следующий опрос упрётся в тот же лимит. Само сообщение
				// сохранено в хранилище и придёт докачкой по mid.
				return nil, reason
			}
			if reason == hub.ReasonResync {
				// Шина восстановлена после разрыва (ADR-0044) или издатель
				// потерял конверты арендатора (ADR-0080): опрос отвечает как
				// по таймауту, со своим курсором, и следующий опрос докачает
				// пропущенное. Лежащее в очереди не отдаётся (ReasonResync).
				return nil, reason
			}
			// Переполнение буфера прикладного кода не имеет: сообщение могло
			// попасть в очередь до снятия, и отдать его честнее, чем потерять.
			return c.pending(), reason

		case <-ctx.Done():
			// Когда готовы сразу два случая, select выбирает между ними
			// равновероятно: сообщение, доставленное на границе таймаута,
			// иначе примерно в половине случаев проигрывало бы истёкшему
			// контексту. Для эфемерного сообщения (expiry = 0, FR-28) это
			// потеря навсегда: в хранилище его нет. Однопоточный оригинал
			// такой гонки не имел: он писал ответ в тот же момент, когда
			// сообщение появлялось.
			return c.pending(), hub.ReasonActive
		}
	}
}

// closedError — соединение снято реестром с прикладным кодом. Такой код есть
// только у вытеснения лимитом max_conn_per_channel: 4029 (FR-35, hub.Reason).
// Отображение в HTTP-статус общее (NFR-12, см. failCode).
type closedError struct {
	reason hub.Reason
}

func (e closedError) Error() string {
	return "соединение снято реестром: " + e.reason.String()
}

func (e closedError) Code() protocol.Code { return e.reason.Code() }

// pending забирает сообщение, уже лежащее в очереди, не дожидаясь нового.
func (c *Connection) pending() *protocol.Outgoing {
	for {
		o := c.conn.Take()
		if o == nil {
			return nil
		}
		c.conn.Release(o)
		if !c.seen(o.Message) {
			return o
		}
	}
}

// arrived — чем отвечать опросу по таймауту, когда курсор ответа прочитан с
// ожиданием партии: за это ожидание с соединением случается то же, что с
// ожидающим опросом, и исходы те же, что у Next.
//
//   - пришло сообщение — отдать его, а не курсор за ним;
//   - буфер переполнился — отдать первое, что успело попасть в очередь:
//     курсор LastID уже за партией, и снятое соединение без этого унесло бы
//     её сохранённые сообщения, а с mid ответа следующий опрос их докачает;
//   - вытеснено лимитом канала — nil и причина с кодом 4029: связь занята
//     новым соединением пары; легшее сюда до вытеснения не получит никто;
//   - снято ради докачки пропущенного на шине — nil: лежащее в очереди не
//     отдаётся (ReasonResync, ADR-0044, ADR-0080).
//
// Порядок — как у Next: сначала взять, потом проверить причину, чтобы
// снятие, случившееся рядом со взятием, не прошло незамеченным.
func (c *Connection) arrived() (*protocol.Outgoing, hub.Reason) {
	o := c.pending()
	reason := c.conn.Reason()
	if reason.Code() != 0 || reason == hub.ReasonResync {
		return nil, reason
	}
	return o, reason
}

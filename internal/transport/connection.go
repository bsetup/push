package transport

import (
	"context"

	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

type Connection struct {
	conn *hub.Conn

	seen func(*pb.OutgoingMessage) bool
}

func newConnection(c *hub.Conn, seen func(*pb.OutgoingMessage) bool) *Connection {
	if seen == nil {
		seen = func(*pb.OutgoingMessage) bool { return false }
	}
	return &Connection{conn: c, seen: seen}
}

// Next возвращает nil и ReasonActive, если ожидание истекло без сообщения.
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
				return nil, hub.ReasonResync
			}
			if c.seen(o.Message) {
				continue
			}
			return o, hub.ReasonActive

		case <-c.conn.Done():
			reason := c.conn.Reason()
			if reason.Code() != 0 {
				return nil, reason
			}
			if reason == hub.ReasonResync {
				return nil, reason
			}
			return c.pending(), reason

		case <-ctx.Done():
			// На границе таймаута очередь проверяется повторно: эфемерное сообщение не хранится.
			return c.pending(), hub.ReasonActive
		}
	}
}

type closedError struct {
	reason hub.Reason
}

func (e closedError) Error() string {
	return "соединение снято реестром: " + e.reason.String()
}

func (e closedError) Code() protocol.Code { return e.reason.Code() }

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

// arrived читает очередь до причины, чтобы заметить параллельное снятие.
func (c *Connection) arrived() (*protocol.Outgoing, hub.Reason) {
	o := c.pending()
	reason := c.conn.Reason()
	if reason.Code() != 0 || reason == hub.ReasonResync {
		return nil, reason
	}
	return o, reason
}

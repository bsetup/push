package push

import (
	"context"
	"errors"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Draft: Id и Created назначает Commit; Message принадлежит вызывающему
// и не изменяется драйвером.
type Draft struct {
	Message *pb.OutgoingMessage
	Rcpt    []channel.Ref
}

var ErrUncertain = errors.New("исход фиксации партии неизвестен")

// Store изолирован по арендатору; приватный и публичный индексы
// независимы (FR-43, site/content/docs/architecture/state.md §3).
type Store interface {
	// Commit атомарно назначает последовательные mid в порядке черновиков;
	// эфемерные и сообщения без получателей не попадают в историю.
	// ErrUncertain запрещает повтор; остальные ошибки означают отсутствие
	// фиксации с оговоркой Redis в ADR-0040. См. также ADR-0002.
	Commit(ctx context.Context, tenant string, drafts []Draft) ([]protocol.MessageID, error)

	// Since читает после курсора; нулевой означает начало истории.
	// Возвращённый срез принадлежит вызывающему (FR-30).
	Since(ctx context.Context, tenant string, rcpt []channel.Ref, cursor protocol.MessageID) ([]*pb.OutgoingMessage, error)

	// LastID возвращает нулевой идентификатор для пустой истории.
	LastID(ctx context.Context, tenant string, rcpt []channel.Ref) (protocol.MessageID, error)
}

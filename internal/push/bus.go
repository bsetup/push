package push

import (
	"context"
	"errors"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
)

type Bus interface {
	// Publish сохраняет порядок; исход отказавшей партии неизвестен, неповторимый отказ — ErrUnsendable.
	Publish(ctx context.Context, envs ...Envelope) error

	// Subscribe отбрасывает свои конверты и устанавливает подписку до возврата при доступной шине.
	// При недоступной шине драйвер переподключается; отмена ctx закрывает поток.
	Subscribe(ctx context.Context) (<-chan Envelope, error)
}

// ErrUnsendable означает, что повтор партии не поможет и её следует сбросить.
var ErrUnsendable = errors.New("пачка не может быть отправлена на шину")

type Envelope struct {
	Origin string

	Tenant string

	Rcpt []channel.Ref

	Message *pb.OutgoingMessage

	// Seq — номер пары (Origin, Tenant); ноль отключает проверку последовательности (ADR-0080).
	Seq uint64

	// Resync отмечает восстановление с недочитанным разрывом до первого конверта; другие поля пусты.
	Resync bool

	// Resumed подтверждает отсутствие потерь и предшествует первому новому конверту (ADR-0080).
	Resumed bool

	// Missed — только у Resumed: пропущенные конверты других процессов по порядку.
	// Отдельно в потоке они не воспроизводятся.
	Missed []Envelope

	// Broken ставится один раз на разрыв до попыток переподключения; остальные поля пусты.
	Broken bool
}

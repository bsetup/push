// local не проходит контракт доставки между инстансами: второй стороны нет.
package bustest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type Options struct {
	Origin string
}

// Factory регистрирует освобождение через t.Cleanup.
// Вызовы одного теста создают шины одного транспорта.
type Factory func(t *testing.T, o Options) push.Bus

const (
	originA = "host-a-84213-9f2c7a1b"
	originB = "host-b-11111-0badc0de"

	tenantA = "portal-a"

	// seqA проверяет сохранение старших битов номера конверта.
	seqA = 1<<33 + 5

	chanPriv  = "aa000000000000000000000000000001"
	chanPub   = "bb000000000000000000000000000002"
	chanOther = "cc000000000000000000000000000003"

	// silence короче: ожидание отсутствия платится в каждом тесте.
	arrival = 5 * time.Second
	silence = 300 * time.Millisecond
)

func Run(t *testing.T, newBus Factory) {
	t.Helper()

	t.Run("конверт доходит до подписчика другого инстанса", func(t *testing.T) { testEnvelopeReachesOther(t, newBus) })
	t.Run("получатели переживают круг в том же составе", func(t *testing.T) { testRecipientsSurvive(t, newBus) })
	t.Run("сообщение переживает круг поле в поле", func(t *testing.T) { testMessageSurvives(t, newBus) })
	t.Run("собственный конверт издателю не возвращается", func(t *testing.T) { testOwnEnvelopeDropped(t, newBus) })
	t.Run("конверты приходят в порядке публикации", func(t *testing.T) { testOrderPreserved(t, newBus) })
	t.Run("пачка приходит целиком и в порядке аргументов", func(t *testing.T) { testBatchArrivesInOrder(t, newBus) })
	t.Run("поток закрывается по отмене контекста", func(t *testing.T) { testStreamClosesWithContext(t, newBus) })
}

func subscribe(t *testing.T, b push.Bus) <-chan push.Envelope {
	t.Helper()
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	return stream
}

func publish(t *testing.T, b push.Bus, env push.Envelope) {
	t.Helper()
	require.NoErrorf(t, b.Publish(t.Context(), env), "публикация конверта инстанса %q обязана пройти", env.Origin)
}

func receive(t *testing.T, stream <-chan push.Envelope) push.Envelope {
	t.Helper()
	select {
	case env, ok := <-stream:
		require.Truef(t, ok, "поток конвертов закрылся до прихода ожидаемого конверта")
		return env
	case <-time.After(arrival):
		t.Fatalf("конверт не пришёл подписчику за %s: межинстансная доставка не работает (FR-37)", arrival)
		return push.Envelope{}
	}
}

func requireSilent(t *testing.T, stream <-chan push.Envelope, why string) {
	t.Helper()
	select {
	case env, ok := <-stream:
		if !ok {
			t.Fatalf("поток конвертов закрылся, хотя проверялось молчание: %s", why)
		}
		t.Fatalf("пришёл конверт инстанса %q, хотя %s", env.Origin, why)
	case <-time.After(silence):
	}
}

func envelope(t *testing.T, body string) push.Envelope {
	t.Helper()
	return push.Envelope{
		Origin:  originA,
		Tenant:  tenantA,
		Rcpt:    []channel.Ref{privateRef(t, chanPriv)},
		Message: message(body),
		Seq:     seqA,
	}
}

func message(body string) *pb.OutgoingMessage {
	return &pb.OutgoingMessage{
		Id:      []byte{0x17, 0x5b, 0x2c, 0x9d, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a},
		Body:    body,
		Expiry:  86400,
		Created: 1785240000,
		Sender: &pb.Sender{
			Type: pb.SenderType_CLIENT,
			Id:   mustID(chanPub),
		},
	}
}

func mustID(hexID string) []byte {
	id, err := channel.ParseID(hexID)
	if err != nil {
		panic("идентификатор канала контракта обязан разбираться: " + hexID)
	}
	return id.Bytes()
}

func privateRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

func cancellable(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return ctx, cancel
}

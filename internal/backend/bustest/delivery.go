package bustest

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Сообщение, опубликованное на одном инстансе, доходит до подписчика на
// другом (FR-37); конверт несёт uid издателя (FR-38), арендатора (FR-43) и
// номер (FR-67).
func testEnvelopeReachesOther(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	publish(t, a, envelope(t, "привет соседу"))

	got := receive(t, stream)
	assert.Equalf(t, originA, got.Origin, "конверт обязан нести uid инстанса-издателя (FR-38)")
	assert.Equalf(t, tenantA, got.Tenant, "конверт обязан нести арендатора публикации (FR-43)")
	assert.Equalf(t, uint64(seqA), got.Seq,
		"конверт обязан нести номер издателя (FR-67): без него приёмник не видит повторов и потерь")
	assert.Equalf(t, "привет соседу", got.Message.GetBody(), "тело сообщения обязано дойти неизменным")
}

// Получатели переживают круг в том же составе и порядке — включая обе формы
// адреса: приватный канал, публичный псевдоним и пару. Инстанс-приёмник ищет
// их по своей карте трансляции, и потерянная публичная часть означала бы
// недоставку всем, кто подписался публичным идентификатором
// (site/content/docs/architecture/delivery.md §7.2).
func testRecipientsSurvive(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	want := []channel.Ref{
		privateRef(t, chanPriv),
		publicRef(t, chanPub),
		pairRef(t, chanOther, chanPub),
	}
	env := envelope(t, "трём получателям")
	env.Rcpt = want
	publish(t, a, env)

	got := receive(t, stream)
	require.Lenf(t, got.Rcpt, len(want), "получателей обязано прийти столько же, сколько отправлено")
	for i, ref := range want {
		assert.Equalf(t, ref.Private, got.Rcpt[i].Private, "получатель %d: приватная часть обязана дойти неизменной", i)
		assert.Equalf(t, ref.HasPublic, got.Rcpt[i].HasPublic, "получатель %d: признак публичной части обязан дойти", i)
		assert.Equalf(t, ref.Public, got.Rcpt[i].Public, "получатель %d: публичная часть обязана дойти неизменной", i)
	}
}

// Сообщение переживает круг поле в поле: конверт несёт его целиком, чтобы
// приёмник рассылал, не заглядывая в хранилище (ADR-0024). Сравнивается
// выжимка (msgDigest), а не сам protobuf-тип.
func testMessageSurvives(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	want := message("тело с <тегами> и \"кавычками\"")
	env := envelope(t, "")
	env.Message = want
	publish(t, a, env)

	got := receive(t, stream)
	assert.Equalf(t, digest(want), digest(got.Message), "сообщение обязано пережить круг по шине без потерь")
}

// Инстанс не доставляет самому себе сообщение, пришедшее с шины, но
// опубликованное им же (FR-38): своим соединениям он разослал его при
// публикации, и второй раз оно ушло бы тем же сокетам. Проверка идёт после
// того, как конверт увидел сосед: иначе молчание издателя доказывало бы лишь
// то, что доставка ещё не состоялась.
func testOwnEnvelopeDropped(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	own := subscribe(t, a)
	other := subscribe(t, b)

	publish(t, a, envelope(t, "себе не надо"))

	receive(t, other)
	requireSilent(t, own, "конверт опубликован этим же инстансом (FR-38)")
}

// Последовательные публикации приходят в порядке публикации: порядок доставки
// сохраняется на всём пути сообщения, а не только в горутине-писателе
// соединения (NFR-25).
func testOrderPreserved(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	want := []string{"первое", "второе", "третье"}
	for _, body := range want {
		publish(t, a, envelope(t, body))
	}

	for i, body := range want {
		got := receive(t, stream)
		assert.Equalf(t, body, got.Message.GetBody(), "конверт %d обязан прийти в порядке публикации", i)
	}
}

// Пачка, отправленная одним вызовом Publish, приходит целиком и в порядке
// аргументов (ADR-0053): отправитель ядра шлёт накопившиеся конверты одной
// операцией, и порядок mid на приёмнике держится только этим.
func testBatchArrivesInOrder(t *testing.T, newBus Factory) {
	a := newBus(t, Options{Origin: originA})
	b := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	const size = 50
	batch := make([]push.Envelope, 0, size)
	for i := range size {
		batch = append(batch, envelope(t, fmt.Sprintf("конверт %02d", i)))
	}
	ctx, cancel := context.WithTimeout(t.Context(), arrival)
	defer cancel()
	require.NoErrorf(t, a.Publish(ctx, batch...), "пачка из %d конвертов обязана публиковаться", size)

	for i := range size {
		got := receive(t, stream)
		require.Equalf(t, fmt.Sprintf("конверт %02d", i), got.Message.GetBody(),
			"конверт %d пачки обязан прийти на своём месте", i)
	}
}

// Поток закрывается вместе с контекстом: цикл приёма в ядре завершается по
// закрытию канала, а не по отдельному сигналу (push.Core.Consume).
func testStreamClosesWithContext(t *testing.T, newBus Factory) {
	b := newBus(t, Options{Origin: originB})
	ctx, cancel := cancellable(t)

	stream, err := b.Subscribe(ctx)
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	cancel()

	select {
	case _, ok := <-stream:
		assert.Falsef(t, ok, "после отмены контекста поток обязан закрыться, а не отдавать конверты")
	case <-time.After(arrival):
		t.Fatalf("отмена контекста обязана закрывать поток конвертов за %s", arrival)
	}
}

// msgDigest — выжимка сообщения для ассершнов: сравнивать сгенерированные
// protobuf-структуры между собой нельзя, внутри у них служебное состояние.
type msgDigest struct {
	ID         string
	Body       string
	Expiry     uint32
	Created    uint32
	SenderType string
	SenderID   string
}

func digest(m *pb.OutgoingMessage) msgDigest {
	return msgDigest{
		ID:         hex.EncodeToString(m.GetId()),
		Body:       m.GetBody(),
		Expiry:     m.GetExpiry(),
		Created:    m.GetCreated(),
		SenderType: m.GetSender().GetType().String(),
		SenderID:   hex.EncodeToString(m.GetSender().GetId()),
	}
}

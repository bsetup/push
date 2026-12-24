// Package bustest — контрактный набор тестов порта Bus, единый для всех
// драйверов (NFR-10). Драйвер объявляет у себя один тест, вызывающий Run со
// своей фабрикой, и добавляет рядом только то, что специфично для него;
// драйвер, чья фабрика умеет рвать связь, — ещё и RunBreaks (breaks.go).
// Имя пакета без суффикса _test объяснено в docs/development/testing.md §5.
//
// Драйвер local (internal/backend/memory) контракту не удовлетворяет и не
// обязан: он не доставляет никому (см. memory.Bus). Контракт описывает шину, у
// которой есть вторая сторона.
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

// Options — то, чем контракт управляет в драйвере: uid инстанса, которому
// принадлежит шина. Без него не проверить FR-38: отбрасывание собственного
// конверта — это сравнение uid издателя с собственным.
type Options struct {
	Origin string
}

// Factory открывает шину указанного инстанса и сама регистрирует освобождение
// ресурсов через t.Cleanup. Два вызова в пределах одного теста обязаны дать
// две шины **одного** транспорта: контракт проверяет доставку между
// инстансами, а не внутри одного.
type Factory func(t *testing.T, o Options) push.Bus

const (
	// Uid'ы инстансов контракта: настоящие имеют вид <hostname>-<pid>-<nonce>
	// (ADR-0019), контракту важна только различимость.
	originA = "host-a-84213-9f2c7a1b"
	originB = "host-b-11111-0badc0de"

	tenantA = "portal-a"

	// seqA — номер конверта контракта, многобайтовый: драйвер, усекающий или
	// теряющий номер, молча выключил бы приёмнику проверку повторов и потерь
	// (ADR-0080).
	seqA = 1<<33 + 5

	// Идентификаторы каналов контракта: настоящие порождаются как md5.
	chanPriv  = "aa000000000000000000000000000001"
	chanPub   = "bb000000000000000000000000000002"
	chanOther = "cc000000000000000000000000000003"

	// Сколько ждать конверта, который обязан прийти, и сколько — убеждаясь,
	// что не придёт ничего. Первое — потолок на медленной машине, второе
	// платится временем на каждом прогоне, поэтому короче.
	arrival = 5 * time.Second
	silence = 300 * time.Millisecond
)

// Run прогоняет контракт порта Bus поверх фабрики драйвера (NFR-10).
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

// subscribe открывает поток конвертов. Подписка обязана быть установлена к
// возврату Subscribe: иначе публикация, отправленная следующей строкой,
// прошла бы мимо неё (контракт push.Bus.Subscribe).
func subscribe(t *testing.T, b push.Bus) <-chan push.Envelope {
	t.Helper()
	stream, err := b.Subscribe(t.Context())
	require.NoErrorf(t, err, "подписка на шину обязана открываться")
	return stream
}

// publish отправляет конверт и требует успеха: отказ публикации — это отказ
// драйвера, а не молчаливая потеря.
func publish(t *testing.T, b push.Bus, env push.Envelope) {
	t.Helper()
	require.NoErrorf(t, b.Publish(t.Context(), env), "публикация конверта инстанса %q обязана пройти", env.Origin)
}

// receive дожидается конверта. Отсутствие конверта — провал: молчащая шина не
// доставляет ничего никуда (FR-37).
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

// requireSilent убеждается, что в поток ничего не пришло.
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

// envelope — конверт контракта: издатель originA, номер seqA, один приватный
// получатель и сообщение с заполненными полями.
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

// message — сообщение с непустыми полями всех типов схемы: идентификатор в 13
// байт, тело, срок, время создания и отправитель (site/content/docs/compatibility/formats.md §7.2).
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

// mustID — 16 байт идентификатора канала для полей bytes.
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

// publicRef — канал, названный публичным идентификатором: приватной части у
// такого адреса нет.
func publicRef(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Public: id, HasPublic: true}
}

// pairRef — канал с публичным псевдонимом: обе части в одном получателе.
func pairRef(t *testing.T, privateHex, publicHex string) channel.Ref {
	t.Helper()
	ref := privateRef(t, privateHex)
	pub := publicRef(t, publicHex)
	ref.Public, ref.HasPublic = pub.Public, true
	return ref
}

// cancellable — контекст, который тест отменяет сам: t.Context() отменяется
// только по завершении теста, а закрытие потока проверяется до него.
func cancellable(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return ctx, cancel
}

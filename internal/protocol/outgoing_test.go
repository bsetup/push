package protocol

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
)

func outgoingMessage(t *testing.T, body string, counter uint64) *pb.OutgoingMessage {
	t.Helper()
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)
	id, err = NewMessageID(id.Created(), counter)
	require.NoError(t, err)
	return &pb.OutgoingMessage{Id: id.Bytes(), Body: body, Expiry: 60, Created: 1785874935}
}

// Кадр сообщения кодируется один раз на сообщение, а не на подписчика (П7-02):
// тысяча подписчиков одного канала получают один и тот же срез байт, и ни
// копии тела, ни повторного прохода по нему на каждого нет.
func TestOutgoingFramesAreEncodedOnce(t *testing.T) {
	o := NewOutgoing(outgoingMessage(t, labBody, 3))

	first, err := o.Legacy()
	require.NoErrorf(t, err, "легаси-кадр обязан собираться")
	second, err := o.Legacy()
	require.NoErrorf(t, err, "легаси-кадр обязан собираться и второй раз")
	require.NotEmptyf(t, first, "легаси-кадр не пуст")
	assert.Samef(t, &first[0], &second[0], "второй подписчик обязан получить тот же кадр, а не новую копию")

	frames, err := DecodeLegacy(string(first))
	require.NoErrorf(t, err, "кадр обязан разбираться: %s", first)
	require.Lenf(t, frames, 1, "одно сообщение — один кадр")
	assert.Equalf(t, labBody, frames[0].Text, "тело подставлено сырым (ADR-0017)")

	bin, err := o.Frame()
	require.NoErrorf(t, err, "бинарный кадр обязан собираться")
	again, err := o.Frame()
	require.NoError(t, err)
	assert.Samef(t, &bin[0], &again[0], "бинарный кадр тоже кодируется один раз")
}

// Бинарный кадр нескольких сообщений — склейка их одиночных кадров: у
// повторяемого поля protobuf склейка сериализаций и есть сериализация списка,
// поэтому окно коалесцирования собирает ResponseBatch, не кодируя сообщения
// заново. Результат совпадает с кодированием всего батча байт в байт.
func TestOutgoingFramesConcatenateIntoBatch(t *testing.T) {
	var (
		joined []byte
		want   = &pb.ResponseBatch{}
	)
	for i, body := range []string{`{"a":1}`, `{"b":2}`, `{"c":3}`} {
		m := outgoingMessage(t, body, uint64(i+1))
		frame, err := NewOutgoing(m).Frame()
		require.NoError(t, err)
		joined = append(joined, frame...)
		want.Responses = append(want.Responses, &pb.Response{Command: &pb.Response_OutgoingMessages{
			OutgoingMessages: &pb.OutgoingMessagesResponse{Messages: []*pb.OutgoingMessage{m}},
		}})
	}

	expected, err := EncodeFrame(want)
	require.NoError(t, err)
	assert.Equalf(t, expected, joined, "склейка одиночных кадров обязана совпасть с кадром всего батча байт в байт")
}

// Цена сообщения в буфере писателя — тело плюс постоянная надбавка на
// обрамление и служебные поля: буфер — предел памяти, а не учёт до байта.
func TestOutgoingSizeCountsBodyAndOverhead(t *testing.T) {
	small := NewOutgoing(outgoingMessage(t, `{}`, 1))
	large := NewOutgoing(outgoingMessage(t, string(make([]byte, 10_000)), 2))

	assert.Equalf(t, int64(10_000-2), large.Size()-small.Size(), "цена растёт ровно на разницу тел")
	assert.Greaterf(t, small.Size(), int64(len(`{}`)), "у пустого тела цена — обрамление, а не ноль")
}

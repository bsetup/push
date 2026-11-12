package redis

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// Конверт переживает кодирование и разбор целиком: приёмник рассылает
// сообщение своим соединениям, не заглядывая в хранилище, и потерянное здесь
// поле там уже не восстановить (docs/architecture.md §7.2).
func TestEnvelopeSurvivesRoundTrip(t *testing.T) {
	want := push.Envelope{
		Origin: "host-a-84213-9f2c7a1b",
		Tenant: "portal-a",
		Rcpt: []channel.Ref{
			{Private: parseID(t, "aa000000000000000000000000000001")},
			{Public: parseID(t, "bb000000000000000000000000000002"), HasPublic: true},
			{
				Private:   parseID(t, "cc000000000000000000000000000003"),
				Public:    parseID(t, "dd000000000000000000000000000004"),
				HasPublic: true,
			},
		},
		Message: &pb.OutgoingMessage{
			Id:      []byte{0x17, 0x5b, 0x2c, 0x9d, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a},
			Body:    `{"module_id":"main","command":"тест"}`,
			Expiry:  86400,
			Created: 1785240000,
			Sender:  &pb.Sender{Type: pb.SenderType_CLIENT, Id: parseID(t, "bb000000000000000000000000000002").Bytes()},
		},
	}

	got, err := decodeEnvelope(mustEncode(t, want))

	require.NoErrorf(t, err, "конверт, закодированный этим же кодеком, обязан разбираться")
	assert.Equalf(t, want.Origin, got.Origin, "uid инстанса-издателя обязан пережить круг (FR-38)")
	assert.Equalf(t, want.Tenant, got.Tenant, "арендатор публикации обязан пережить круг (FR-43)")
	require.Lenf(t, got.Rcpt, len(want.Rcpt), "получателей обязано разобраться столько же, сколько закодировано")
	for i, ref := range want.Rcpt {
		assert.Equalf(t, ref, got.Rcpt[i], "получатель %d обязан пережить круг в обеих частях", i)
	}
	assert.Equalf(t, want.Message.GetBody(), got.Message.GetBody(), "тело сообщения обязано пережить круг")
	assert.Equalf(t, hex.EncodeToString(want.Message.GetId()), hex.EncodeToString(got.Message.GetId()),
		"идентификатор сообщения обязан пережить круг байт в байт")
	assert.Equalf(t, want.Message.GetExpiry(), got.Message.GetExpiry(), "срок жизни сообщения обязан пережить круг")
	assert.Equalf(t, want.Message.GetCreated(), got.Message.GetCreated(), "время создания обязано пережить круг")
	assert.Equalf(
		t,
		want.Message.GetSender().GetType(),
		got.Message.GetSender().GetType(),
		"тип отправителя обязан пережить круг (FR-12)",
	)
	assert.Equalf(
		t,
		hex.EncodeToString(want.Message.GetSender().GetId()),
		hex.EncodeToString(got.Message.GetSender().GetId()),
		"публичный канал отправителя обязан пережить круг",
	)
}

// Конверт без получателей — тоже конверт: список получателей проверяет ядро, а
// не кодек.
func TestEnvelopeWithoutRecipientsSurvives(t *testing.T) {
	want := push.Envelope{Origin: "host-a-1-a", Tenant: "portal-a", Message: &pb.OutgoingMessage{Body: "пусто"}}

	got, err := decodeEnvelope(mustEncode(t, want))

	require.NoErrorf(t, err, "конверт без получателей обязан разбираться")
	assert.Emptyf(t, got.Rcpt, "получателей не было — не должно появиться и на разборе")
	assert.Equalf(t, "пусто", got.Message.GetBody(), "сообщение обязано пережить круг и без получателей")
}

// Неизвестное поле пропускается, а не валит разбор: формат конверта наш, и
// расширять его придётся раньше, чем обновится последний инстанс кластера.
func TestEnvelopeSkipsUnknownField(t *testing.T) {
	raw := mustEncode(
		t,
		push.Envelope{Origin: "host-a-1-a", Tenant: "portal-a", Message: &pb.OutgoingMessage{Body: "тело"}},
	)
	raw = protowire.AppendTag(raw, 15, protowire.VarintType)
	raw = protowire.AppendVarint(raw, 42)

	got, err := decodeEnvelope(raw)

	require.NoErrorf(t, err, "поле с неизвестным номером обязано пропускаться, а не валить разбор")
	assert.Equalf(t, "тело", got.Message.GetBody(), "известные поля обязаны разобраться, несмотря на неизвестное")
}

// Обрезанный конверт — отказ, а не полуразобранный результат: рассылать
// половину сообщения хуже, чем не рассылать вовсе.
func TestEnvelopeRejectsTruncatedInput(t *testing.T) {
	raw := mustEncode(t, push.Envelope{
		Origin:  "host-a-1-a",
		Tenant:  "portal-a",
		Rcpt:    []channel.Ref{{Private: parseID(t, "aa000000000000000000000000000001")}},
		Message: &pb.OutgoingMessage{Body: "тело"},
	})

	_, err := decodeEnvelope(raw[:len(raw)-3])

	require.Errorf(t, err, "обрезанный конверт обязан давать отказ разбора")
}

// Получатель — фиксированные 33 байта: две части канала и признак наличия
// публичной. Длина, отличная от неё, означает чужой или битый формат.
func TestEnvelopeRejectsMalformedRecipient(t *testing.T) {
	raw := protowire.AppendTag(nil, fieldRcpt, protowire.BytesType)
	raw = protowire.AppendBytes(raw, make([]byte, 7))

	_, err := decodeEnvelope(raw)

	require.Errorf(t, err, "получатель длиной 7 байт вместо 33 обязан давать отказ разбора")
}

// Конверт без сообщения бесполезен: приёмник разослал бы соединениям пустоту.
func TestEnvelopeRejectsMissingMessage(t *testing.T) {
	raw := protowire.AppendTag(nil, fieldOrigin, protowire.BytesType)
	raw = protowire.AppendString(raw, "host-a-1-a")

	_, err := decodeEnvelope(raw)

	require.Errorf(t, err, "конверт без сообщения обязан давать отказ разбора")
}

// Тело, не являющееся корректным UTF-8, кодированию не поддаётся: поле body
// схемы объявлено как string. Отказ обязан быть явным — иначе конверт ушёл бы
// на шину обрезанным (NFR-13).
func TestEnvelopeRejectsInvalidUTF8Body(t *testing.T) {
	env := push.Envelope{
		Origin:  "host-a-1-a",
		Tenant:  "portal-a",
		Message: &pb.OutgoingMessage{Body: string([]byte{0xff, 0xfe})},
	}

	_, err := encodeEnvelope(env)

	require.Errorf(t, err, "тело с некорректным UTF-8 обязано давать отказ кодирования, а не молчаливую потерю")
}

func mustEncode(t *testing.T, env push.Envelope) []byte {
	t.Helper()
	raw, err := encodeEnvelope(env)
	require.NoErrorf(t, err, "конверт инстанса %q обязан кодироваться", env.Origin)
	return raw
}

func parseID(t *testing.T, hexID string) channel.ID {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return id
}

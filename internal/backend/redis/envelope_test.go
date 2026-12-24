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

func TestEnvelopeWithoutRecipientsSurvives(t *testing.T) {
	want := push.Envelope{Origin: "host-a-1-a", Tenant: "portal-a", Message: &pb.OutgoingMessage{Body: "пусто"}}

	got, err := decodeEnvelope(mustEncode(t, want))

	require.NoErrorf(t, err, "конверт без получателей обязан разбираться")
	assert.Emptyf(t, got.Rcpt, "получателей не было — не должно появиться и на разборе")
	assert.Equalf(t, "пусто", got.Message.GetBody(), "сообщение обязано пережить круг и без получателей")
}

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

func TestEnvelopeCarriesSequence(t *testing.T) {
	const seq = 1<<40 + 3
	numbered := push.Envelope{
		Origin: "host-a-1-a", Tenant: "portal-a", Seq: seq, Message: &pb.OutgoingMessage{Body: "тело"},
	}

	got, err := decodeEnvelope(mustEncode(t, numbered))

	require.NoErrorf(t, err, "конверт с номером обязан разбираться")
	assert.Equalf(t, uint64(seq), got.Seq, "номер конверта обязан пережить круг")

	legacy := protowire.AppendTag(nil, fieldOrigin, protowire.BytesType)
	legacy = protowire.AppendString(legacy, "host-a-1-a")
	legacy = protowire.AppendTag(legacy, fieldMessage, protowire.BytesType)
	legacy = protowire.AppendBytes(legacy, nil)

	old, err := decodeEnvelope(legacy)

	require.NoErrorf(t, err, "конверт без номера обязан разбираться")
	assert.Zerof(t, old.Seq, "у конверта без поля номера номера нет")
}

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

func TestEnvelopeRejectsMalformedRecipient(t *testing.T) {
	raw := protowire.AppendTag(nil, fieldRcpt, protowire.BytesType)
	raw = protowire.AppendBytes(raw, make([]byte, 7))

	_, err := decodeEnvelope(raw)

	require.Errorf(t, err, "получатель длиной 7 байт вместо 33 обязан давать отказ разбора")
}

func TestEnvelopeRejectsMissingMessage(t *testing.T) {
	raw := protowire.AppendTag(nil, fieldOrigin, protowire.BytesType)
	raw = protowire.AppendString(raw, "host-a-1-a")

	_, err := decodeEnvelope(raw)

	require.Errorf(t, err, "конверт без сообщения обязан давать отказ разбора")
}

func TestEnvelopeRejectsInvalidUTF8Body(t *testing.T) {
	env := push.Envelope{
		Origin:  "host-a-1-a",
		Tenant:  "portal-a",
		Message: &pb.OutgoingMessage{Body: string([]byte{0xff, 0xfe})},
	}

	_, err := encodeEnvelope(env)

	require.Errorf(t, err, "тело с некорректным UTF-8 обязано давать отказ кодирования, а не молчаливую потерю")
}

func TestPublishRefusesUnencodableBatchAsUnsendable(t *testing.T) {
	bus, err := NewBus(BusOptions{DSN: "redis://127.0.0.1:1/0", Origin: "host-a-1-a"})
	require.NoErrorf(t, err, "шина обязана собираться без связи с сервером")
	t.Cleanup(func() { _ = bus.Close() })
	good := push.Envelope{Origin: "host-a-1-a", Tenant: "portal-a", Message: &pb.OutgoingMessage{Body: "{}"}}
	bad := push.Envelope{
		Origin:  "host-a-1-a",
		Tenant:  "portal-a",
		Message: &pb.OutgoingMessage{Body: string([]byte{0xff, 0xfe})},
	}

	err = bus.Publish(t.Context(), good, bad)

	require.ErrorIsf(t, err, push.ErrUnsendable,
		"пачка с конвертом, который не кодируется, обязана отказать как неотправляемая, получено %v", err)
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

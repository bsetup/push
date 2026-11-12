package protocol

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"bsetup-push/internal/protocol/pb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func labOutgoing(t *testing.T) *pb.OutgoingMessage {
	t.Helper()
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)
	return &pb.OutgoingMessage{
		Id:      id.Bytes(),
		Body:    labBody,
		Expiry:  3600,
		Created: labMIDCreated,
		Sender:  &pb.Sender{Type: pb.SenderType_BACKEND},
	}
}

func labResponseBatch(t *testing.T) *pb.ResponseBatch {
	t.Helper()
	return &pb.ResponseBatch{Responses: []*pb.Response{{
		Command: &pb.Response_OutgoingMessages{
			OutgoingMessages: &pb.OutgoingMessagesResponse{
				Messages: []*pb.OutgoingMessage{labOutgoing(t)},
			},
		},
	}}}
}

// FR-21: одно тело HTTP-запроса или один кадр WebSocket несут ровно один
// RequestBatch/ResponseBatch, записанный как есть. Varint-префикса длины перед
// сообщением нет — оригинал сгенерирован с --no-delimited, и привычка добавить
// префикс в стиле gRPC сломала бы /rest/, /pub/?binaryMode=true и WS-кадры.
func TestEncodeFrameHasNoLengthPrefix(t *testing.T) {
	batch := labResponseBatch(t)

	frame, err := EncodeFrame(batch)
	require.NoErrorf(t, err, "кадр обязан кодироваться")

	var delimited bytes.Buffer
	_, err = protodelim.MarshalTo(&delimited, batch)
	require.NoError(t, err)

	assert.NotEqualf(t, delimited.Bytes(), frame,
		"кадр не должен совпадать с delimited-формой: именно её префикс длины и запрещён")
	assert.Truef(t, bytes.HasSuffix(delimited.Bytes(), frame),
		"delimited-форма — это тот же кадр с приписанным спереди varint длины")
	assert.Lenf(t, frame, delimited.Len()-1,
		"кадр обязан быть ровно на длину varint-префикса короче delimited-формы")
	assert.Equalf(t, protowire.AppendTag(nil, 1, protowire.BytesType), frame[:1],
		"первый байт кадра — тег поля responses, а не длина сообщения")
}

// FR-24: created закодировано как fixed32 — тег 0x25 ((4<<3)|5) и четыре байта
// значения в little-endian. Если тип переписать «по смыслу» в uint32, генератор
// даст varint с тегом 0x20, тест Go↔Go этого не заметит, а реальные PHP- и
// JS-клиенты сломаются.
func TestEncodeFrameKeepsCreatedAsFixed32(t *testing.T) {
	frame, err := EncodeFrame(labOutgoing(t))
	require.NoError(t, err)

	const (
		createdField = protowire.Number(4)
		created      = uint32(labMIDCreated)
	)

	fixed := protowire.AppendFixed32(protowire.AppendTag(nil, createdField, protowire.Fixed32Type), created)
	assert.Truef(t, bytes.Contains(frame, fixed),
		"поле created обязано уходить как fixed32: тег %#x и четыре байта little-endian\nкадр: %x", fixed[0], frame)
	assert.Lenf(t, fixed, 5, "fixed32 занимает ровно пять байт вместе с тегом")

	varint := protowire.AppendVarint(protowire.AppendTag(nil, createdField, protowire.VarintType), uint64(created))
	assert.Falsef(t, bytes.Contains(frame, varint),
		"поле created не должно уходить varint-ом — это и есть «очевидная» правка, ломающая PHP- и JS-клиентов")
}

// Идентификатор сообщения уходит сырыми 13 байтами, а не 26-символьной hex-
// строкой (docs/compatibility.md §7.1).
func TestEncodeFrameCarriesMessageIDAsThirteenRawBytes(t *testing.T) {
	id, err := ParseMessageID(labMID)
	require.NoError(t, err)

	frame, err := EncodeFrame(labOutgoing(t))
	require.NoError(t, err)

	assert.Truef(t, bytes.Contains(frame, id.Bytes()),
		"кадр обязан нести 13 сырых байт идентификатора")
	assert.Falsef(t, bytes.Contains(frame, []byte(labMID)),
		"кадр не должен нести идентификатор 26-символьной hex-строкой")
}

// Кадр обязан разбираться обратно тем же кодеком: на этом держится приём
// RequestBatch на /rest/ и /pub/?binaryMode=true.
func TestFrameRoundTrip(t *testing.T) {
	want := labResponseBatch(t)

	frame, err := EncodeFrame(want)
	require.NoError(t, err)

	var got pb.ResponseBatch
	require.NoErrorf(t, DecodeFrame(frame, &got), "собственный кадр обязан разбираться")

	assert.Truef(t, proto.Equal(want, &got), "разбор кадра обязан вернуть исходное сообщение")

	msg := got.GetResponses()[0].GetOutgoingMessages().GetMessages()[0]
	assert.Equalf(t, uint32(labMIDCreated), msg.GetCreated(), "created обязано пережить круговой обход")
	assert.Equalf(t, pb.SenderType_BACKEND, msg.GetSender().GetType(),
		"доверенный источник помечается BACKEND (docs/compatibility.md §4.3)")

	id, err := MessageIDFromBytes(msg.GetId())
	require.NoErrorf(t, err, "13 байт из кадра обязаны читаться как идентификатор сообщения")
	assert.Equalf(t, labMID, id.String(), "идентификатор обязан пережить круговой обход")
}

// Тело, которое не разбирается как RequestBatch, — это код 4013, а не паника и
// не молчаливо пустой батч (docs/compatibility.md §5.2).
func TestDecodeFrameRejectsGarbage(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "мусор", data: []byte{0xff, 0xff, 0xff, 0xff}},
		{name: "оборванный varint", data: []byte{0x08}},
		{name: "неверный тип поля", data: []byte{0x0d, 0x01}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got pb.RequestBatch
			assert.Errorf(t, DecodeFrame(tt.data, &got), "неразбираемое тело обязано давать ошибку")
		})
	}
}

// Пустое тело — законный, пусть и бессодержательный, RequestBatch: proto3 не
// отличает пустое сообщение от отсутствующего, и придумывать здесь отказ
// значило бы отклониться от оригинала.
func TestDecodeFrameAcceptsEmptyBody(t *testing.T) {
	var got pb.RequestBatch

	require.NoErrorf(t, DecodeFrame(nil, &got), "пустое тело — это пустой батч, а не ошибка")
	assert.Emptyf(t, got.GetRequests(), "в пустом батче нет запросов")
}

// Разбор кадра предельного размера не раздувает память на порядок больше
// самого кадра. На коде до шага 23 кадр в 1 МиБ из пустых Request (поле 1,
// длина 0) разбирается целиком — полмиллиона сообщений-структур, 54 МиБ
// выделений, — и только потом валидатор отвергает батч (П3-11). Число полей
// считается до разбора, по protowire.
func TestDecodeFrameOfEmptyRequestsStaysProportionalToFrame(t *testing.T) {
	data := bytes.Repeat([]byte{0x0a, 0x00}, 1<<19)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var got pb.RequestBatch
	_ = DecodeFrame(data, &got)
	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	assert.LessOrEqualf(t, allocated, uint64(8*len(data)),
		"разбор кадра в %d КиБ выделил %d КиБ: память обязана расти не больше чем в восемь раз от кадра",
		len(data)/1024, allocated/1024)
}

// Golden-файл здесь — ВХОД, а не ожидаемый выход: байты зафиксированы один раз
// и разбираются protowire-ом, чтобы проверить номер и wire type каждого поля
// кадра (docs/development.md §7). Сравнивать с ним выход proto.Marshal нельзя:
// библиотека протобуфа намеренно не обещает побайтовой стабильности
// сериализации, и такой тест падал бы при обновлении зависимости, ничего не
// говоря о совместимости. Инварианты, которые действительно на проводе, —
// номера полей и wire type — проверяются здесь напрямую.
func TestGoldenFrameKeepsFieldNumbersAndWireTypes(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("testdata", "outgoing_message.bin"))
	require.NoErrorf(t, err, "golden-файл кадра обязан лежать в testdata")

	type onWire struct {
		Number protowire.Number
		Type   protowire.Type
	}

	var seen []onWire
	for rest := golden; len(rest) > 0; {
		number, typ, tagLen := protowire.ConsumeTag(rest)
		require.Positivef(t, tagLen, "тег поля обязан разбираться: %x", rest)
		rest = rest[tagLen:]

		valueLen := protowire.ConsumeFieldValue(number, typ, rest)
		require.Positivef(t, valueLen, "значение поля %d обязано разбираться", number)
		rest = rest[valueLen:]

		seen = append(seen, onWire{number, typ})
	}

	want := []onWire{
		{Number: 1, Type: protowire.BytesType},   // id — 13 сырых байт
		{Number: 2, Type: protowire.BytesType},   // body
		{Number: 3, Type: protowire.VarintType},  // expiry
		{Number: 4, Type: protowire.Fixed32Type}, // created — именно fixed32, не varint
		{Number: 5, Type: protowire.BytesType},   // sender
	}
	assert.Equalf(t, want, seen, "номера полей и wire type кадра обязаны совпасть с контрактом")

	var got pb.OutgoingMessage
	require.NoErrorf(t, DecodeFrame(golden, &got), "golden-кадр обязан разбираться нашим кодеком")
	assert.Truef(t, proto.Equal(labOutgoing(t), &got),
		"golden-кадр обязан разбираться в то же сообщение, которое строит эталонная фикстура")
}

// Тела, которые не разбирает и оригинал, оставлены за контрактом сознательно:
// поведение на кадре с delimited-префиксом здесь не закрепляется. Оригинал
// точно так же отдаёт весь буфер в RequestBatch.decode и никакой отдельной
// проверки на префикс не делает, поэтому утверждать «такой кадр обязан быть
// отвергнут» значило бы придумать гарантию, которой у протокола нет. Сторону
// отправителя закрепляет TestEncodeFrameHasNoLengthPrefix, а запрет самого
// пакета protodelim — guard-тест.

// Подсчёт вложенных сообщений до разбора не отвергает настоящих батчей: ни
// наибольшего по пределам — сто сообщений по сто получателей (ADR-0032), — ни
// крошечного из команд без полей.
func TestDecodeFrameAcceptsLegitimateBatches(t *testing.T) {
	var msgs []*pb.IncomingMessage
	for i := range 100 {
		var rcpt []*pb.Receiver
		for j := range 100 {
			rcpt = append(
				rcpt,
				&pb.Receiver{Id: bytes.Repeat([]byte{byte(i), byte(j)}, 8), Signature: bytes.Repeat([]byte{1}, 20)},
			)
		}
		msgs = append(msgs, &pb.IncomingMessage{Receivers: rcpt, Body: `{"n":1}`, Expiry: 60})
	}
	large := &pb.RequestBatch{Requests: []*pb.Request{{
		Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs}},
	}}}
	small := &pb.RequestBatch{}
	for range 10 {
		small.Requests = append(
			small.Requests,
			&pb.Request{Command: &pb.Request_ServerStats{ServerStats: &pb.ServerStatsRequest{}}},
		)
	}

	for name, batch := range map[string]*pb.RequestBatch{"наибольший": large, "из пустых команд": small} {
		data, err := EncodeFrame(batch)
		require.NoErrorf(t, err, "%s батч кодируется", name)
		var got pb.RequestBatch
		require.NoErrorf(t, DecodeFrame(data, &got), "%s батч обязан разбираться", name)
		assert.Lenf(t, got.GetRequests(), len(batch.GetRequests()), "%s батч разобран целиком", name)
	}
}

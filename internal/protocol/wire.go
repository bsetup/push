package protocol

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// EncodeFrame сериализует сообщение в кадр протокола: тело HTTP-ответа или
// кадр WebSocket несут одно сообщение без varint-префикса длины (FR-21).
//
// Отсутствие префикса — не опция proto3, а правило кодирования на стороне
// приложения: оригинал сгенерирован с --no-delimited, поэтому пакет
// encoding/protodelim здесь запрещён (TestPackageSourcesKeepWireInvariants).
// Привычка добавить длину в стиле gRPC сломала бы /rest/,
// /pub/?binaryMode=true и WebSocket-кадры (site/content/docs/compatibility/formats.md §7.1).
func EncodeFrame(m proto.Message) ([]byte, error) {
	data, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("кодирование кадра protobuf: %w", err)
	}
	return data, nil
}

// DecodeFrame разбирает весь буфер в m как одно сообщение: потока из
// нескольких сообщений в этом протоколе нет. Пустой буфер даёт пустое
// сообщение без ошибки: proto3 не отличает пустое сообщение от
// отсутствующего, и отказ здесь отклонился бы от оригинала.
//
// Число вложенных сообщений считается до разбора, по protowire (ADR-0045):
// разбор кадра в мегабайт из пустых Request выделил бы полмиллиона структур,
// 54 МиБ, прежде чем валидатор отверг бы батч. Кадр, где на вложенное
// сообщение в среднем меньше minBytesPerMessage байт (сверх запаса
// messageAllowance), отвергается до выделений.
func DecodeFrame(data []byte, m proto.Message) error {
	budget := len(data)/minBytesPerMessage + messageAllowance
	if err := countMessages(data, m.ProtoReflect().Descriptor(), &budget); err != nil {
		return fmt.Errorf("разбор кадра protobuf: %w", err)
	}
	if err := proto.Unmarshal(data, m); err != nil {
		return fmt.Errorf("разбор кадра protobuf: %w", err)
	}
	return nil
}

const (
	// minBytesPerMessage — сколько байт кадра в среднем приходится на
	// вложенное сообщение у разумного клиента: у самых лёгких, Receiver и
	// ChannelId, один идентификатор канала весит шестнадцать.
	minBytesPerMessage = 8

	// messageAllowance — запас на крошечный кадр: пустой Request,
	// serverStats и прочие сообщения без полей весят по два байта.
	messageAllowance = 64
)

// errTooManyMessages — кадр несёт больше вложенных сообщений, чем допускает
// его размер.
var errTooManyMessages = errors.New("вложенных сообщений больше, чем допускает размер кадра")

// countMessages проходит кадр по схеме md и списывает с budget по единице на
// каждое вложенное сообщение. Ничего не выделяет: только срезы кадра. Поле,
// которое не разбирается, оставляет разбору — его отказ точнее.
func countMessages(data []byte, md protoreflect.MessageDescriptor, budget *int) error {
	fields := md.Fields()
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil
		}
		data = data[n:]
		fd := fields.ByNumber(num)
		if typ == protowire.BytesType && fd != nil && fd.Kind() == protoreflect.MessageKind {
			v, size := protowire.ConsumeBytes(data)
			if size < 0 {
				return nil
			}
			*budget--
			if *budget < 0 {
				return errTooManyMessages
			}
			if err := countMessages(v, fd.Message(), budget); err != nil {
				return err
			}
			data = data[size:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return nil
		}
		data = data[n:]
	}
	return nil
}

package protocol

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Кадр не имеет префикса длины: оригинал использует --no-delimited (FR-21).
func EncodeFrame(m proto.Message) ([]byte, error) {
	data, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("кодирование кадра protobuf: %w", err)
	}
	return data, nil
}

// Бюджет вложенных сообщений предотвращает чрезмерные выделения до валидации (ADR-0045).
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
	// Бюджет основан на размере идентификатора канала в обычном сообщении.
	minBytesPerMessage = 8

	// Запас допускает небольшие сообщения без полей.
	messageAllowance = 64
)

var errTooManyMessages = errors.New("вложенных сообщений больше, чем допускает размер кадра")

// Некорректное поле оставляется основному разборщику, который даст точную ошибку.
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

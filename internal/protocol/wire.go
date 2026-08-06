package protocol

import (
	"fmt"

	"google.golang.org/protobuf/proto"
)

// EncodeFrame сериализует сообщение в кадр протокола. Одно тело HTTP-ответа
// или один кадр WebSocket несут ровно одно сообщение, записанное как есть, —
// без varint-префикса длины (FR-21).
//
// Отсутствие префикса — не опция proto3, а правило кодирования на стороне
// приложения: оригинал сгенерирован с --no-delimited, поэтому пакет
// encoding/protodelim здесь запрещён (закреплено guard-тестом). Привычка
// добавить длину в стиле gRPC сломала бы /rest/, /pub/?binaryMode=true и
// WebSocket-кадры (docs/compatibility.md §7.1).
func EncodeFrame(m proto.Message) ([]byte, error) {
	data, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("кодирование кадра protobuf: %w", err)
	}
	return data, nil
}

// DecodeFrame разбирает кадр целиком в m — весь буфер считается одним
// сообщением, потока из нескольких сообщений в этом протоколе нет. Пустой
// буфер даёт пустое сообщение без ошибки: proto3 не отличает пустое сообщение
// от отсутствующего, и придумывать здесь отказ значило бы отклониться от
// оригинала.
func DecodeFrame(data []byte, m proto.Message) error {
	if err := proto.Unmarshal(data, m); err != nil {
		return fmt.Errorf("разбор кадра protobuf: %w", err)
	}
	return nil
}

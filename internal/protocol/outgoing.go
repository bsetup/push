package protocol

import (
	"sync"

	"bsetup-push/internal/protocol/pb"
)

// outgoingOverhead — цена сообщения в буфере писателя сверх тела: структура
// сообщения, обрамление кадра (шаблон легаси-формата — около полутора сотен
// байт) и указатели очереди. Постоянная, а не точный размер: буфер писателя —
// предел памяти соединения, а не её учёт до байта (ADR-0043).
const outgoingOverhead = 256

// Outgoing — исходящее сообщение рассылки: одно на рассылку и общее для всех
// получателей. Кадры обоих форматов кодируются в нём не больше одного раза и
// лишь по требованию — подписчики одного канала получают один и тот же срез
// байт, без копии тела и без повторного прохода по нему (П7-02).
//
// Поля tag и time легаси-кадра поэтому — момент первой отдачи сообщения
// процессом, а не отдачи каждому подписчику: клиент кладёт их только в курсор
// сессии, который сервер не читает (docs/compatibility.md §6.1, ADR-0043).
type Outgoing struct {
	Message *pb.OutgoingMessage

	legacyOnce sync.Once
	legacy     []byte
	legacyErr  error

	frameOnce sync.Once
	frame     []byte
	frameErr  error
}

// NewOutgoing готовит сообщение к рассылке; ничего не кодирует.
func NewOutgoing(m *pb.OutgoingMessage) *Outgoing { return &Outgoing{Message: m} }

// Size — цена сообщения в буфере писателя: тело плюс постоянная надбавка.
func (o *Outgoing) Size() int64 { return int64(len(o.Message.GetBody())) + outgoingOverhead }

// Legacy — легаси-текстовый кадр сообщения (FR-22, docs/compatibility.md §6.1).
// Несколько сообщений легаси-потока идут подряд без разделителя, поэтому кадр
// окна коалесцирования — склейка этих кадров. Сообщение с неразбираемым mid
// кадра не имеет: поле mid входит в шаблон.
func (o *Outgoing) Legacy() ([]byte, error) {
	o.legacyOnce.Do(func() {
		id, err := MessageIDFromBytes(o.Message.GetId())
		if err != nil {
			o.legacyErr = err
			return
		}
		m := LegacyMessage{ID: id, Body: o.Message.GetBody()}
		o.legacy = LegacyEncoder{}.Append(make([]byte, 0, legacySize(m)), m)
	})
	return o.legacy, o.legacyErr
}

// Frame — бинарный кадр сообщения: ResponseBatch из одного Response с одним
// сообщением, как его отдаёт писатель WebSocket (FR-21). Повторяемое поле
// protobuf кодируется склейкой своих элементов, поэтому склейка таких кадров —
// кадр ResponseBatch из нескольких Response, байт в байт тот же, что дало бы
// кодирование всего батча.
func (o *Outgoing) Frame() ([]byte, error) {
	o.frameOnce.Do(func() {
		o.frame, o.frameErr = EncodeFrame(&pb.ResponseBatch{Responses: []*pb.Response{{
			Command: &pb.Response_OutgoingMessages{
				OutgoingMessages: &pb.OutgoingMessagesResponse{Messages: []*pb.OutgoingMessage{o.Message}},
			},
		}}})
	})
	return o.frame, o.frameErr
}

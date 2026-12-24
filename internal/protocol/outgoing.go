package protocol

import (
	"sync"

	"bsetup-push/internal/protocol/pb"
)

// Надбавка оценивает накладные расходы, не измеряя память до байта (ADR-0043).
const outgoingOverhead = 256

// tag и time относятся к первой отдаче сообщения процессом, не каждому подписчику (ADR-0043).
type Outgoing struct {
	Message *pb.OutgoingMessage

	legacyOnce sync.Once
	legacy     []byte
	legacyErr  error

	frameOnce sync.Once
	frame     []byte
	frameErr  error
}

func NewOutgoing(m *pb.OutgoingMessage) *Outgoing { return &Outgoing{Message: m} }

func (o *Outgoing) Size() int64 { return int64(len(o.Message.GetBody())) + outgoingOverhead }

func (o *Outgoing) Legacy() ([]byte, error) {
	o.legacyOnce.Do(func() {
		id, err := MessageIDFromBytes(o.Message.GetId())
		if err != nil {
			o.legacyErr = err
			return
		}
		o.legacy = LegacyEncoder{}.EncodeBytes(LegacyMessage{ID: id, Body: o.Message.GetBody()})
	})
	return o.legacy, o.legacyErr
}

// Повторяемые поля protobuf допускают склейку кадров в один ResponseBatch.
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

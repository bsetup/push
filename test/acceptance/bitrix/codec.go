//go:build harness

package main

import (
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// incoming — событие после кодека: mid и тело (text).
type incoming struct {
	mid  string
	text string
}

// decode — LegacyCodec или ProtobufCodec клиента: события ответа или кадра.
func decode(raw []byte, binary bool) ([]incoming, error) {
	var out []incoming
	if !binary {
		frames, err := protocol.DecodeLegacy(string(raw))
		if err != nil {
			return nil, err
		}
		for _, f := range frames {
			out = append(out, incoming{mid: f.MID.String(), text: f.Text})
		}
		return out, nil
	}
	var batch pb.ResponseBatch
	if err := proto.Unmarshal(raw, &batch); err != nil {
		return nil, err
	}
	for _, r := range batch.GetResponses() {
		for _, m := range r.GetOutgoingMessages().GetMessages() {
			id, err := protocol.MessageIDFromBytes(m.GetId())
			if err != nil {
				return nil, err
			}
			out = append(out, incoming{mid: id.String(), text: m.GetBody()})
		}
	}
	return out, nil
}

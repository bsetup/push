package push

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

func TestEmptyCommandIsWrongRequestData(t *testing.T) {
	for _, trust := range []Trust{Trusted, Untrusted} {
		t.Run(trust.String(), func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, trust, batch(&pb.Request{})))

			assert.Equalf(t, protocol.CodeWrongRequestData, codeOf(t, err),
				"Request без команды — 4013 у источника %s", trust)
		})
	}
}

func TestFirstRequestDecidesLikeOriginal(t *testing.T) {
	over := make([]*pb.IncomingMessage, testLimits().MaxMessagesPerRequest+1)
	for i := range over {
		over[i] = message("тело", 60, publicReceiver(t, chanPublic))
	}
	noReceivers := incoming(message("тело", 60))

	for _, tt := range []struct {
		name  string
		batch *pb.RequestBatch
		want  protocol.Code
	}{
		{"пустая команда, затем 101 сообщение", batch(&pb.Request{}, incoming(over...)), protocol.CodeWrongRequestData},
		{"101 сообщение, затем пустая команда", batch(incoming(over...), &pb.Request{}), protocol.CodeTooManyMessages},
		{"сообщение без получателей, затем serverStats", batch(noReceivers, serverStats()), protocol.CodeNoChannelsFound},
		{"serverStats, затем сообщение без получателей", batch(serverStats(), noReceivers), protocol.CodeCommandNotAllowed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, Untrusted, tt.batch))

			assert.Equalf(t, tt.want, codeOf(t, err), "отказ батча — отказ его первого Request")
		})
	}
}

func TestMessageCountOutranksReceiversOfFirstMessage(t *testing.T) {
	limits := testLimits()
	tooMany := make([]*pb.Receiver, limits.MaxChannelsPerRequest+1)
	for i := range tooMany {
		tooMany[i] = privateReceiver(t, fmt.Sprintf("%032x", i+1))
	}

	for _, tt := range []struct {
		name  string
		first *pb.IncomingMessage
	}{
		{"у первого 101 получатель", message("тело", 60, tooMany...)},
		{"у первого получателей нет", message("тело", 60)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msgs := []*pb.IncomingMessage{tt.first}
			for len(msgs) <= limits.MaxMessagesPerRequest {
				msgs = append(msgs, message("тело", 60, privateReceiver(t, chanPrivate)))
			}
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, Trusted, batch(incoming(msgs...))))

			assert.Equalf(t, protocol.CodeTooManyMessages, codeOf(t, err),
				"%d сообщений — 4016 раньше проверки получателей первого", len(msgs))
		})
	}
}

func TestUntrustedChecksPrivacyAndSignatureBeforeIDLength(t *testing.T) {
	short := []byte("коротко")

	for _, tt := range []struct {
		name string
		rcpt *pb.Receiver
		want protocol.Code
	}{
		{"короткий приватный", &pb.Receiver{Id: short, IsPrivate: true}, protocol.CodePrivateChannelNotAllowed},
		{"короткий публичный без подписи", &pb.Receiver{Id: short}, protocol.CodeInvalidChannelSignature},
		{"короткий публичный с чужой подписью", &pb.Receiver{Id: short, Signature: sign(t, chanPublic)}, protocol.CodeInvalidChannelSignature},
	} {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, Untrusted, batch(incoming(message("тело", 60, tt.rcpt)))))

			assert.Equalf(t, tt.want, codeOf(t, err), "у недоверенного %s", tt.name)
		})
	}
}

func TestRefusalTextNamesChannelByPosition(t *testing.T) {
	long := make([]byte, 64<<10)
	long[0] = 0xdd
	signed := &pb.Receiver{Id: idBytes(t, chanOther), Signature: sign(t, chanOther)}
	for _, id := range [][]byte{idBytes(t, chanPrivate), long} {
		for _, tt := range []struct {
			name string
			rcpt *pb.Receiver
			want protocol.Code
		}{
			{"приватный", &pb.Receiver{Id: id, IsPrivate: true}, protocol.CodePrivateChannelNotAllowed},
			{"публичный с чужой подписью", &pb.Receiver{Id: id, Signature: sign(t, chanPublic)}, protocol.CodeInvalidChannelSignature},
		} {
			core := newCore(t, Options{})

			_, err := core.Prepare(request(t, Untrusted, batch(incoming(message("тело", 60, signed, tt.rcpt)))))

			require.Equalf(t, tt.want, codeOf(t, err), "второй получатель — %s, %d байт", tt.name, len(id))
			text := err.Error()
			assert.Containsf(t, text, "элемент 2 списка каналов", "отказ называет номер получателя: %.120s", text)
			assert.NotContainsf(t, text, hex.EncodeToString(id[:16]), "идентификатора в тексте нет: %.120s", text)
			assert.Lessf(t, len(text), 200, "текст отказа короток: %d байт", len(text))
		}
	}
}

func TestUntrustedSignedShortIDIsInvalidChannelID(t *testing.T) {
	core := newCore(t, Options{})
	short := []byte{0xbb, 0x01, 0x02}
	rcpt := &pb.Receiver{Id: short, Signature: sign(t, hex.EncodeToString(short))}

	_, err := core.Prepare(request(t, Untrusted, batch(incoming(message("тело", 60, rcpt)))))
	assert.Equalf(t, protocol.CodeInvalidChannelID, codeOf(t, err), "подписанный короткий получатель — 4019")

	_, err = core.Prepare(
		request(t, Untrusted, batch(channelStats(&pb.ChannelId{Id: short, Signature: rcpt.GetSignature()}))),
	)
	assert.Equalf(t, protocol.CodeInvalidChannelID, codeOf(t, err), "подписанный короткий канал channelStats — 4019")
}

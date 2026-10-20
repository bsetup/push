package push

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Доверие — свойство маршрута, а не сети (FR-08): /pub/ и /server-stat/
// доверенные, /rest/ и кадры WebSocket — нет. Недоверенному доступны только
// incomingMessages и channelStats (FR-09); registration не доступен никому —
// обработчика этой команды у нас нет вовсе (docs/compatibility.md §7.3).
func TestCommandsAllowedBySourceTrust(t *testing.T) {
	tests := []struct {
		name    string
		trust   Trust
		request func(t *testing.T) *pb.Request
		want    protocol.Code
	}{
		{name: "публикация доверенным", trust: Trusted, request: trustedPublish},
		{name: "публикация недоверенным", trust: Untrusted, request: untrustedPublish},
		{name: "channelStats доверенным", trust: Trusted, request: trustedStats},
		{name: "channelStats недоверенным", trust: Untrusted, request: untrustedStats},
		{name: "serverStats доверенным", trust: Trusted, request: func(*testing.T) *pb.Request { return serverStats() }},
		{
			name: "serverStats недоверенным", trust: Untrusted,
			request: func(*testing.T) *pb.Request { return serverStats() },
			want:    protocol.CodeCommandNotAllowed,
		},
		{
			name: "registration доверенным", trust: Trusted,
			request: func(*testing.T) *pb.Request { return registration() },
			want:    protocol.CodeCommandNotAllowed,
		},
		{
			name: "registration недоверенным", trust: Untrusted,
			request: func(*testing.T) *pb.Request { return registration() },
			want:    protocol.CodeCommandNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{ServerStats: func(context.Context) (string, error) { return "[]", nil }})

			_, err := core.Publish(t.Context(), request(t, tt.trust, batch(tt.request(t))))

			if tt.want == 0 {
				require.NoErrorf(t, err, "команда обязана быть доступна этому источнику")
				return
			}
			assert.Equalf(t, tt.want, codeOf(t, err), "команда обязана отвергаться кодом %d", int(tt.want))
		})
	}
}

// Приватный канал недоверенному источнику недоступен (FR-10): публиковать в
// него вправе только доверенный бэкенд.
func TestUntrustedSourceCannotAddressPrivateChannel(t *testing.T) {
	core := newCore(t, Options{})
	b := batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))

	_, err := core.Publish(t.Context(), request(t, Untrusted, b))

	assert.Equalf(t, protocol.CodePrivateChannelNotAllowed, codeOf(t, err),
		"приватный получатель от недоверенного источника обязан давать 4020")
}

// Каждый публичный канал-получатель недоверенный обязан подписать по схеме №3
// (FR-10). Верная подпись пропускает публикацию, любая другая — нет.
func TestUntrustedSourceMustSignEveryPublicReceiver(t *testing.T) {
	tests := map[string]func(t *testing.T) *pb.Receiver{
		"верная подпись": func(t *testing.T) *pb.Receiver { return publicReceiver(t, chanPublic) },
		"подписи нет": func(t *testing.T) *pb.Receiver {
			return &pb.Receiver{Id: idBytes(t, chanPublic)}
		},
		"подпись чужого канала": func(t *testing.T) *pb.Receiver {
			return &pb.Receiver{Id: idBytes(t, chanPublic), Signature: sign(t, chanOther)}
		},
		"подпись испорчена": func(t *testing.T) *pb.Receiver {
			sig := sign(t, chanPublic)
			sig[0]++
			return &pb.Receiver{Id: idBytes(t, chanPublic), Signature: sig}
		},
	}

	for name, receiver := range tests {
		t.Run(name, func(t *testing.T) {
			core := newCore(t, Options{})
			b := batch(incoming(message("тело", 60, receiver(t))))

			_, err := core.Publish(t.Context(), request(t, Untrusted, b))

			if name == "верная подпись" {
				require.NoErrorf(t, err, "подписанный публичный получатель обязан приниматься")
				return
			}
			assert.Equalf(t, protocol.CodeInvalidChannelSignature, codeOf(t, err),
				"неподписанный публичный получатель обязан давать 4021")
		})
	}
}

// Подпись и запрет приватного канала проверяются у каждого получателя, а не
// только у первого: подписанный первым получатель не открывает путь
// неподписанному или приватному следом. Аудит П11-01: мутант «проверять только
// первого» выживал, потому что тесты выше держат по одному получателю.
func TestUntrustedSourceChecksEveryReceiverNotOnlyFirst(t *testing.T) {
	tests := []struct {
		name   string
		second func(t *testing.T) *pb.Receiver
		want   protocol.Code
	}{
		{
			name:   "второй получатель без подписи",
			second: func(t *testing.T) *pb.Receiver { return &pb.Receiver{Id: idBytes(t, chanOther)} },
			want:   protocol.CodeInvalidChannelSignature,
		},
		{
			name:   "второй получатель приватный",
			second: func(t *testing.T) *pb.Receiver { return privateReceiver(t, chanPrivate) },
			want:   protocol.CodePrivateChannelNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})
			b := batch(incoming(message("тело", 60, publicReceiver(t, chanPublic), tt.second(t))))

			_, err := core.Publish(t.Context(), request(t, Untrusted, b))

			assert.Equalf(t, tt.want, codeOf(t, err), "%s после подписанного обязан давать %d", tt.name, tt.want)
		})
	}
}

// Доверенному подписи получателей не нужны — проверяется только длина
// идентификатора в 16 байт (FR-11).
func TestTrustedSourceNeedsNoReceiverSignature(t *testing.T) {
	core := newCore(t, Options{})
	b := batch(incoming(message("тело", 60,
		privateReceiver(t, chanPrivate),
		&pb.Receiver{Id: idBytes(t, chanPublic)},
	)))

	_, err := core.Publish(t.Context(), request(t, Trusted, b))

	require.NoErrorf(t, err, "доверенному источнику подписи получателей не нужны")
}

// Идентификатор канала — ровно 16 байт, иначе 4019 (FR-11). Проверка длины
// идёт первой и для недоверенного источника тоже: подписать можно что угодно,
// но каналом от этого оно не станет — короткий идентификатор дальше по стеку
// просто нечем представить.
func TestChannelIDMustBeSixteenBytes(t *testing.T) {
	for _, trust := range []Trust{Trusted, Untrusted} {
		t.Run(trust.String(), func(t *testing.T) {
			core := newCore(t, Options{})
			b := batch(incoming(message("тело", 60, &pb.Receiver{Id: []byte("коротко")})))

			_, err := core.Publish(t.Context(), request(t, trust, b))

			assert.Equalf(t, protocol.CodeInvalidChannelID, codeOf(t, err),
				"идентификатор канала не в 16 байт обязан давать 4019 у источника %s", trust)
		})
	}
}

// Отправителя проставляет сервер, значение из запроса игнорируется всегда
// (FR-12): доверенный источник — BACKEND без идентификатора, недоверенный —
// CLIENT с публичным каналом своего соединения.
func TestSenderIsAlwaysSetByServer(t *testing.T) {
	tests := []struct {
		name   string
		trust  Trust
		want   pb.SenderType
		wantID func(t *testing.T) []byte
	}{
		{
			name: "доверенный источник", trust: Trusted, want: pb.SenderType_BACKEND,
			wantID: func(*testing.T) []byte { return nil },
		},
		{
			name: "недоверенный источник", trust: Untrusted, want: pb.SenderType_CLIENT,
			wantID: func(t *testing.T) []byte { return idBytes(t, chanPublic) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newFakeBus()
			core := newCore(t, Options{Bus: bus})
			// Отправитель, присланный клиентом, обязан быть выброшен.
			msg := message("тело", 60, publicReceiver(t, chanPublic))
			msg.Sender = &pb.Sender{Type: pb.SenderType_BACKEND, Id: idBytes(t, chanOther)}

			_, err := core.Publish(t.Context(), request(t, tt.trust, batch(incoming(msg))))
			require.NoErrorf(t, err, "публикация обязана пройти")
			require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

			sent := bus.envelopes()
			require.Lenf(t, sent, 1, "публикация обязана уйти на шину ровно одним конвертом")
			got := sent[0].Message.GetSender()
			assert.Equalf(t, tt.want, got.GetType(), "тип отправителя проставляет сервер")
			assert.Equalf(t, tt.wantID(t), got.GetId(), "идентификатор отправителя проставляет сервер")
		})
	}
}

// Недоверенное соединение обязано иметь публичный канал: без него нечего
// подставить в Sender.id (4012).
func TestUntrustedSourceRequiresPublicChannelOfConnection(t *testing.T) {
	core := newCore(t, Options{})
	b := batch(incoming(message("тело", 60, publicReceiver(t, chanPublic))))

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: testTenant(t), Trust: Untrusted, Batch: b})

	assert.Equalf(t, protocol.CodePublicChannelIDRequired, codeOf(t, err),
		"недоверенный источник без публичного канала соединения обязан давать 4012")
}

// --- вспомогательное ---

// request собирает запрос публикации. Недоверенный источник всегда приходит с
// публичным каналом соединения: без него он не проходит дальше 4012, и все
// прочие проверки остались бы недостижимыми.
func request(t *testing.T, trust Trust, b *pb.RequestBatch) PublishRequest {
	t.Helper()
	req := PublishRequest{Tenant: testTenant(t), Trust: trust, Batch: b}
	if trust == Untrusted {
		id, err := channel.ParseID(chanPublic)
		require.NoErrorf(t, err, "идентификатор канала соединения обязан разбираться")
		req.Sender = id
	}
	return req
}

func codeOf(t *testing.T, err error) protocol.Code {
	t.Helper()
	require.Errorf(t, err, "ожидался отказ, а его нет")
	code, ok := protocol.CodeOf(err)
	require.Truef(t, ok, "ошибка %v обязана нести протокольный код", err)
	return code
}

func trustedPublish(t *testing.T) *pb.Request {
	t.Helper()
	return incoming(message("тело", 60, privateReceiver(t, chanPrivate)))
}

func untrustedPublish(t *testing.T) *pb.Request {
	t.Helper()
	return incoming(message("тело", 60, publicReceiver(t, chanPublic)))
}

func trustedStats(t *testing.T) *pb.Request {
	t.Helper()
	return channelStats(privateChannelID(t, chanPrivate))
}

func untrustedStats(t *testing.T) *pb.Request {
	t.Helper()
	return channelStats(publicChannelID(t, chanPublic))
}

package push

import (
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// fuzzSign — подпись публичного канала по схеме №3, посчитанная мимо
// Verifier: оракул не должен проверять реализацию ею же.
func fuzzSign(id []byte) []byte {
	m := hmac.New(sha1.New, []byte(testKey))
	m.Write([]byte("public:" + hex.EncodeToString(id)))
	return m.Sum(nil)
}

func fuzzID(f *testing.F, hexID string) []byte {
	f.Helper()
	b, err := hex.DecodeString(hexID)
	if err != nil {
		f.Fatalf("идентификатор канала %q: %v", hexID, err)
	}
	return b
}

// Фазз-цель аудита П11 (docs/plans/02-audit.md): батч, который Prepare
// пропустил, обязан соблюдать модель доверия, лимиты (FR-08–FR-12, FR-34) и
// правило тела недоверенной публикации (ADR-0057) целиком, а отказ — нести
// протокольный код. Обычный go test прогоняет её на
// затравках; поиском фаззер занимается make fuzz (шаг 24).
//
// Лимит каналов здесь — на каждый список получателей, а не на сумму по
// батчу: это поведение оригинала (application.js:407-414) и цель шага 17. На
// коде до шага 17 сумма по батчу строже, и свойство держится и так.
func FuzzPrepare(f *testing.F) {
	pub := fuzzID(f, chanPublic)
	priv := fuzzID(f, chanPrivate)
	seeds := []*pb.RequestBatch{
		{Requests: []*pb.Request{{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{
				{Receivers: []*pb.Receiver{{Id: pub, Signature: fuzzSign(pub)}}, Body: "{}", Expiry: 60},
			},
		}}}}},
		{Requests: []*pb.Request{{Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
			Messages: []*pb.IncomingMessage{
				{Receivers: []*pb.Receiver{{Id: priv, IsPrivate: true, Signature: fuzzSign(priv)}}, Body: "{}"},
			},
		}}}}},
		{Requests: []*pb.Request{{Command: &pb.Request_ChannelStats{ChannelStats: &pb.ChannelStatsRequest{
			Channels: []*pb.ChannelId{{Id: pub, Signature: fuzzSign(pub)}, {Id: priv, IsPrivate: true}},
		}}}}},
		{Requests: []*pb.Request{{Command: &pb.Request_ServerStats{ServerStats: &pb.ServerStatsRequest{}}}, {}}},
	}
	for _, s := range seeds {
		b, err := proto.Marshal(s)
		if err != nil {
			f.Fatalf("затравка не кодируется: %v", err)
		}
		f.Add(b, false)
		f.Add(b, true)
	}

	f.Fuzz(func(t *testing.T, data []byte, trusted bool) {
		var rb pb.RequestBatch
		if err := protocol.DecodeFrame(data, &rb); err != nil {
			return
		}
		trust := Untrusted
		if trusted {
			trust = Trusted
		}
		core := newCore(t, Options{})
		req := PublishRequest{Tenant: testTenant(t), Trust: trust, Batch: &rb}
		if trust == Untrusted {
			sender, err := channel.ParseID(chanPublic)
			if err != nil {
				t.Fatalf("канал соединения: %v", err)
			}
			req.Sender = sender
		}

		plan, err := core.Prepare(req)
		if err != nil {
			if _, ok := protocol.CodeOf(err); !ok {
				t.Fatalf("отказ Prepare без протокольного кода: %v", err)
			}
			return
		}
		_ = plan.HasAnswer()

		limits := testLimits()
		messages, notJSON := 0, 0
		for _, r := range rb.GetRequests() {
			switch c := r.GetCommand().(type) {
			case *pb.Request_IncomingMessages:
				for _, m := range c.IncomingMessages.GetMessages() {
					messages++
					if !json.Valid([]byte(m.GetBody())) {
						if trust == Untrusted {
							t.Fatalf("недоверенному пропущено тело не одним JSON-значением (ADR-0057): %q", m.GetBody())
						}
						notJSON++
					}
					if len(m.GetReceivers()) == 0 {
						t.Fatalf("пропущено сообщение без получателей")
					}
					if len(m.GetReceivers()) > limits.MaxChannelsPerRequest {
						t.Fatalf(
							"пропущено сообщение с %d получателями при пределе %d",
							len(m.GetReceivers()),
							limits.MaxChannelsPerRequest,
						)
					}
					for _, rc := range m.GetReceivers() {
						if len(rc.GetId()) != 16 {
							t.Fatalf("пропущен получатель не из 16 байт")
						}
						if trust == Untrusted && (rc.GetIsPrivate() || !hmac.Equal(rc.GetSignature(), fuzzSign(rc.GetId()))) {
							t.Fatalf("недоверенному пропущен приватный или неподписанный получатель: %v", rc)
						}
					}
				}
			case *pb.Request_ChannelStats:
				channels := c.ChannelStats.GetChannels()
				if len(channels) == 0 {
					t.Fatalf("пропущен channelStats без каналов")
				}
				if len(channels) > limits.MaxChannelsPerRequest {
					t.Fatalf("пропущен channelStats из %d каналов при пределе %d", len(channels), limits.MaxChannelsPerRequest)
				}
				for _, ch := range channels {
					if trust == Untrusted && (ch.GetIsPrivate() || !hmac.Equal(ch.GetSignature(), fuzzSign(ch.GetId()))) {
						t.Fatalf("недоверенному пропущен channelStats с приватным или неподписанным каналом")
					}
				}
			case *pb.Request_ServerStats:
				if trust == Untrusted {
					t.Fatalf("недоверенному пропущен serverStats")
				}
			default:
				t.Fatalf("пропущена команда %T", c)
			}
		}
		if messages > limits.MaxMessagesPerRequest {
			t.Fatalf("пропущено %d сообщений при пределе %d на батч", messages, limits.MaxMessagesPerRequest)
		}
		if plan.NotJSON() != notJSON {
			t.Fatalf("план насчитал %d тел не JSON, а их %d", plan.NotJSON(), notJSON)
		}
	})
}

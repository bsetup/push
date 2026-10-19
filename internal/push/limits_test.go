package push

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

// Предел размера тела — тоже поарендный ключ (FR-44): транспорт спрашивает его
// у ядра, потому что правило наследования лимитов принадлежит ядру (NFR-12).
func TestMaxPayloadPrefersTenantValue(t *testing.T) {
	core := newCore(t, Options{})

	assert.Equalf(t, 1048576, core.MaxPayload(testTenant(t)),
		"арендатор без собственного предела наследует общий (FR-33)")

	own := testLimits()
	own.MaxPayload = 4096
	assert.Equalf(t, 4096, core.MaxPayload(tenantWithLimits(t, own)),
		"собственный предел арендатора обязан действовать (FR-44)")
}

// Лимиты (FR-34, ADR-0032): сообщения считаются суммой по RequestBatch, а
// каналы — на каждый список отдельно, как у оригинала (application.js:407-433):
// получатели одного IncomingMessage и каналы одного channelStats. Сумма
// получателей по батчу ограничена произведением двух пределов — без этого
// отправитель раздувал бы батч дроблением channelStats на множество Request.
func TestBatchLimitsAreCountedOverWholeBatch(t *testing.T) {
	tests := []struct {
		name  string
		batch func(t *testing.T) *pb.RequestBatch
		want  protocol.Code
	}{
		{
			name: "сто сообщений в двух запросах — в пределах лимита",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(incoming(messages(t, 50)...), incoming(messages(t, 50)...))
			},
		},
		{
			name: "сто первое сообщение в двух запросах",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(incoming(messages(t, 50)...), incoming(messages(t, 51)...))
			},
			want: protocol.CodeTooManyMessages,
		},
		{
			name: "сто получателей у одного сообщения — в пределах лимита",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(incoming(message("тело", 60, receivers(t, 0, 100)...)))
			},
		},
		{
			name: "сто первый получатель одного сообщения",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(incoming(message("тело", 60, receivers(t, 0, 101)...)))
			},
			want: protocol.CodeTooManyChannels,
		},
		{
			name: "по сто получателей у сообщений разных запросов",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(
					incoming(message("тело", 60, receivers(t, 0, 100)...)),
					incoming(message("тело", 60, receivers(t, 100, 100)...)),
				)
			},
		},
		{
			name: "сто каналов channelStats — в пределах лимита",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(channelStats(channelIDs(t, 0, 100)...))
			},
		},
		{
			name: "channelStats из ста одного канала",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(channelStats(channelIDs(t, 0, 101)...))
			},
			want: protocol.CodeTooManyChannels,
		},
		{
			name: "каналы channelStats не складываются с получателями сообщений",
			batch: func(t *testing.T) *pb.RequestBatch {
				return batch(
					incoming(message("тело", 60, receivers(t, 0, 100)...)),
					channelStats(channelIDs(t, 100, 100)...),
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeStore()
			core := newCore(t, Options{Store: store})

			_, err := core.Publish(t.Context(), request(t, Trusted, tt.batch(t)))

			if tt.want == 0 {
				require.NoErrorf(t, err, "батч в пределах лимита обязан приниматься")
				return
			}
			assert.Equalf(t, tt.want, codeOf(t, err), "превышение лимита обязано давать код %d", int(tt.want))
			assert.Emptyf(t, store.appends(),
				"лимит проверяется до записи любого сообщения батча: отказ обязан быть целиком (ADR-0032)")
		})
	}
}

// Лимиты — поарендные (FR-44): арендатор со своим значением упирается в него,
// а не в общее.
func TestLimitsComeFromTenant(t *testing.T) {
	tight := testLimits()
	tight.MaxMessagesPerRequest = 1
	reg := tenant.NewRegistry(
		tenant.Default{Key: testKey, Algo: "sha1", Limits: testLimits()},
		tenant.NewConfigSource([]config.Tenant{
			{ID: "portal-tight", Key: testKey, Enabled: true, Limits: tight},
		}),
	)
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")
	tn, err := reg.Resolve(t.Context(), "", "")
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	core := newCore(t, Options{})
	b := batch(incoming(messages(t, 2)...))

	_, err = core.Publish(t.Context(), PublishRequest{Tenant: tn, Trust: Trusted, Batch: b})

	assert.Equalf(t, protocol.CodeTooManyMessages, codeOf(t, err),
		"лимит арендатора (%d) обязан действовать вместо общего (%d)",
		tight.MaxMessagesPerRequest, testLimits().MaxMessagesPerRequest)
}

// Батч без единого Request разбирать нечего: 4013 «Wrong Request Data.»
func TestBatchWithoutRequestsIsRejected(t *testing.T) {
	tests := map[string]*pb.RequestBatch{
		"батча нет":      nil,
		"запросов ноль":  batch(),
		"пустой элемент": batch(&pb.Request{}),
	}

	for name, b := range tests {
		t.Run(name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Publish(t.Context(), request(t, Trusted, b))

			want := protocol.CodeWrongRequestData
			if name == "пустой элемент" {
				// Request есть, а команды в нём нет — это уже другой отказ.
				want = protocol.CodeWrongRequestCommand
			}
			assert.Equalf(t, want, codeOf(t, err), "обязан быть код %d", int(want))
		})
	}
}

// Пустой список получателей — 4017 «No channels found.»: подтверждено стендом
// на всех транспортах.
func TestMessageWithoutReceiversIsRejected(t *testing.T) {
	tests := map[string]*pb.Request{
		"сообщение без получателей": incoming(message("тело", 60)),
		"channelStats без каналов":  channelStats(),
	}

	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Publish(t.Context(), request(t, Trusted, batch(req)))

			assert.Equalf(t, protocol.CodeNoChannelsFound, codeOf(t, err), "пустой список каналов обязан давать 4017")
		})
	}
}

// PHP-модуль pull кладёт все события хита в один Request: событие режется на
// сообщения по max_channels получателей, и до ста сообщений идут одним
// IncomingMessagesRequest (protobuftransport.php:243-313). Оригинал проверяет
// лимит каналов на каждое сообщение (application.js:407-414), поэтому хит
// [100+50] или [60+60] получателей им принимается. На коде до шага 17 лимит —
// сумма по батчу: такой хит получал 4018, а PHP ответа не читает, и события
// хита терялись молча (П2-01, блокер Б2).
func TestPHPHitWithManyReceiversInOneRequestIsAccepted(t *testing.T) {
	tests := map[string][]int{
		"событие на 150 получателей: [100+50]": {100, 50},
		"два события по 60: [60+60]":           {60, 60},
	}
	for name, split := range tests {
		t.Run(name, func(t *testing.T) {
			core := newCore(t, Options{})
			var msgs []*pb.IncomingMessage
			from := 0
			for _, n := range split {
				msgs = append(msgs, message("событие", 60, receivers(t, from, n)...))
				from += n
			}

			_, err := core.Publish(t.Context(), request(t, Trusted, batch(incoming(msgs...))))

			require.NoErrorf(t, err, "хит PHP с сообщениями %v получателей в одном Request обязан приниматься", split)
		})
	}
}

// Сумма получателей и каналов по батчу ограничена произведением двух пределов
// (ADR-0032): сообщений в батче не больше max_messages_per_request, и у каждого
// не больше max_channels_per_request получателей, а channelStats сообщением не
// считается — без общего предела батч из тысячи channelStats по сто каналов
// прошёл бы целиком. Пределы здесь арендатора: два сообщения по три
// получателя — ровно шесть, седьмой канал любой команды — отказ.
func TestBatchChannelTotalIsBoundedByProductOfLimits(t *testing.T) {
	own := testLimits()
	own.MaxMessagesPerRequest = 2
	own.MaxChannelsPerRequest = 3
	full := func(t *testing.T) []*pb.Request {
		return []*pb.Request{
			incoming(message("тело", 60, receivers(t, 0, 3)...), message("тело", 60, receivers(t, 3, 3)...)),
		}
	}
	tests := []struct {
		name  string
		extra func(t *testing.T) []*pb.Request
		want  protocol.Code
	}{
		{name: "ровно произведение", extra: func(*testing.T) []*pb.Request { return nil }},
		{
			name:  "канал channelStats сверх произведения",
			extra: func(t *testing.T) []*pb.Request { return []*pb.Request{channelStats(channelIDs(t, 6, 1)...)} },
			want:  protocol.CodeTooManyChannels,
		},
		{
			name: "три channelStats, каждый в пределе, вместе сверх произведения",
			extra: func(t *testing.T) []*pb.Request {
				return []*pb.Request{
					channelStats(channelIDs(t, 0, 1)...), channelStats(channelIDs(t, 1, 1)...), channelStats(channelIDs(t, 2, 1)...),
				}
			},
			want: protocol.CodeTooManyChannels,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core := newCore(t, Options{})

			_, err := core.Publish(t.Context(), PublishRequest{Tenant: tenantWithLimits(t, own), Trust: Trusted,
				Batch: batch(append(full(t), tt.extra(t)...)...)})

			if tt.want == 0 {
				require.NoErrorf(t, err, "шесть получателей при пределах 2×3 обязаны приниматься")
				return
			}
			assert.Equalf(t, tt.want, codeOf(t, err), "сумма каналов батча сверх 2×3 обязана давать 4018")
		})
	}
}

// Произведение пределов, не умещающееся в int, не превращается в отказ всему:
// валидатор диапазонов у пределов сверху нет, а переполнение дало бы
// отрицательную границу и 4018 на первом же получателе.
func TestBatchChannelTotalSurvivesHugeLimits(t *testing.T) {
	own := testLimits()
	own.MaxMessagesPerRequest = math.MaxInt/2 + 1
	own.MaxChannelsPerRequest = 4
	core := newCore(t, Options{})

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: tenantWithLimits(t, own), Trust: Trusted,
		Batch: batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate))))})

	require.NoErrorf(t, err, "сообщение с одним получателем при огромных пределах обязано приниматься")
}

// Лимит каналов на запрос — поарендный (FR-44): собственное значение
// арендатора сильнее общего. Аудит П11-03: мутант «лимит каналов арендатора
// игнорируется» выживал — тест на поарендный лимит держал только размер тела.
func TestTenantChannelLimitApplies(t *testing.T) {
	own := testLimits()
	own.MaxChannelsPerRequest = 1
	core := newCore(t, Options{})

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: tenantWithLimits(t, own), Trust: Trusted,
		Batch: batch(incoming(message("тело", 60, privateReceiver(t, chanPrivate), privateReceiver(t, chanOther))))})

	assert.Equalf(t, protocol.CodeTooManyChannels, codeOf(t, err),
		"второй получатель при собственном лимите арендатора в один канал обязан давать 4018")
}

// Потолок expiry — тоже поарендный (FR-29, FR-44): сообщение арендатора с
// message_ttl в минуту уходит подписчику с expiry не больше минуты. Аудит
// П11-03: мутант «потолок арендатора игнорируется» выживал.
func TestTenantMessageTTLCapsExpiry(t *testing.T) {
	own := testLimits()
	own.MessageTTL = config.Duration(time.Minute)
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h})
	tn := tenantWithLimits(t, own)
	conn := h.Add(tn.ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: tn, Trust: Trusted,
		Batch: batch(incoming(message("тело", 3600, privateReceiver(t, chanPrivate))))})
	require.NoErrorf(t, err, "публикация обязана приниматься")

	assert.Equalf(t, uint32(60), receive(t, conn).GetExpiry(),
		"expiry сообщения обязан упираться в message_ttl арендатора, а не в общий")
}

// --- вспомогательное ---

// channelHex — различимые идентификаторы каналов для проверок лимитов.
func channelHex(i int) string { return fmt.Sprintf("%032x", i+1) }

func messages(t *testing.T, count int) []*pb.IncomingMessage {
	t.Helper()
	out := make([]*pb.IncomingMessage, 0, count)
	for i := range count {
		out = append(out, message(fmt.Sprintf("тело %d", i), 60, privateReceiver(t, chanPrivate)))
	}
	return out
}

func receivers(t *testing.T, from, count int) []*pb.Receiver {
	t.Helper()
	out := make([]*pb.Receiver, 0, count)
	for i := range count {
		out = append(out, privateReceiver(t, channelHex(from+i)))
	}
	return out
}

func channelIDs(t *testing.T, from, count int) []*pb.ChannelId {
	t.Helper()
	out := make([]*pb.ChannelId, 0, count)
	for i := range count {
		out = append(out, privateChannelID(t, channelHex(from+i)))
	}
	return out
}

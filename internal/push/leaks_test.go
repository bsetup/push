package push

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Ресурсы, которые ядро обязано отпустить: массив опустевшей очереди
// конвейера и отправителя в шину (SAF-11) и регистрацию с горутиной сборщика
// подписки, упавшей с паникой драйвера (CON-01). Снаружи ни то ни другое не
// видно ничем, кроме памяти процесса, поэтому тесты смотрят внутрь.

// lineQueue — очередь конвейера арендатора как она есть.
func (c *Core) lineQueue(tenantID string) []*group {
	l := c.lineOf(tenantID)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.queue
}

// courierQueue — очередь отправителя в шину арендатора как она есть.
func (c *Core) courierQueue(tenantID string) []Envelope {
	k := c.courierOf(tenantID)
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.queue
}

// Опустевшая очередь конвейера не держит массив, выросший под всплеск:
// подсрез q[n:] держал бы его целиком у арендатора, который больше не
// публикует, до конца жизни процесса (SAF-11). Вынутые элементы обнулены и
// раньше; держался сам массив.
func TestIdleLineReleasesQueueArrayGrownByBurst(t *testing.T) {
	store := newGatedNext(t)
	core := newCore(t, Options{Store: store})
	tenantID := testTenant(t).ID

	const burst = 300
	waits := []<-chan error{runAsync(context.Background(), core, publishBatch(t, 1, 1))}
	<-store.held
	for range burst {
		waits = append(waits, runAsync(context.Background(), core, publishBatch(t, 1, 1)))
	}
	require.Eventuallyf(t, func() bool { return len(core.lineQueue(tenantID)) == burst },
		5*time.Second, time.Millisecond, "всплеск из %d групп обязан встать в очередь за стоящим конвейером", burst)

	store.open()
	for i, w := range waits {
		require.NoErrorf(t, <-w, "публикация %d обязана исполниться", i)
	}
	require.NoErrorf(t, core.Drain(t.Context()), "конвейер обязан опустеть")

	assert.Nilf(t, core.lineQueue(tenantID), "опустевшая очередь конвейера не держит массив всплеска")
}

// То же у отправителя в шину: под висящей шиной его очередь растёт до десяти
// тысяч конвертов — около 0,7 МиБ массива на арендатора.
func TestIdleCourierReleasesQueueArrayGrownByBurst(t *testing.T) {
	bus := newStuckBus(t)
	core := newCore(t, Options{Bus: bus})
	tenantID := testTenant(t).ID

	_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
	require.NoErrorf(t, err, "первая публикация обязана исполниться и при висящей шине")
	<-bus.entered
	const burst = 300
	for i := range burst {
		_, err := core.Publish(t.Context(), publishBatch(t, 1, 1))
		require.NoErrorf(t, err, "публикация %d обязана исполниться и при висящей шине", i)
	}
	// Первый конверт отправитель уже взял, и он висит в шине.
	require.Lenf(t, core.courierQueue(tenantID), burst, "конверты всплеска обязаны встать в очередь за висящей шиной")

	bus.open()
	require.NoErrorf(t, core.Drain(t.Context()), "очередь шины обязана опустеть")

	assert.Nilf(t, core.courierQueue(tenantID), "опустевшая очередь шины не держит массив всплеска")
}

// panickyHistory — хранилище, чтение истории которого падает с паникой: так
// выглядит ошибка в драйвере.
type panickyHistory struct{ *fakeStore }

func (panickyHistory) Since(context.Context, string, []channel.Ref, protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	panic("чтение истории сломано")
}

// panickyTouch — присутствие, отметка которого падает с паникой.
type panickyTouch struct{ *fakePresence }

func (panickyTouch) Touch(context.Context, string, []channel.Ref) error {
	panic("отметка присутствия сломана")
}

// Паника драйвера в подписке доходит до net/http, как и раньше, но не
// оставляет за собой ни соединения в реестре — транспорт его не получил и
// снять не может, а оно занимало бы место канала (max_conn_per_channel) и
// копило рассылку, — ни горутины сборщика живого, ждущей остановки вечно.
// Пузырь synctest дожидается всех своих горутин: оставшаяся — отказ теста.
func TestDriverPanicInSubscribeLeavesNoConnectionOrCollector(t *testing.T) {
	cases := []struct {
		name   string
		opts   Options
		cursor bool
		panic  string
	}{
		{
			name:   "чтение истории",
			opts:   Options{Store: panickyHistory{newFakeStore()}},
			cursor: true,
			panic:  "чтение истории сломано",
		},
		{
			name:  "отметка присутствия",
			opts:  Options{Presence: panickyTouch{newFakePresence()}},
			panic: "отметка присутствия сломана",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := hub.New(hub.Options{})
				o := tc.opts
				o.Hub = h
				core := newCore(t, o)
				req := SubscribeRequest{Tenant: testTenant(t), Refs: []channel.Ref{ref(t, chanPrivate)}}
				if tc.cursor {
					req.Cursor = &protocol.MessageID{}
				}

				assert.PanicsWithValuef(t, tc.panic, func() { _, _ = core.Subscribe(t.Context(), req) },
					"паника драйвера доходит до вызывающего как есть")
				assert.Zerof(t, h.Channels(), "соединение подписки, упавшей с паникой, обязано сняться с реестра")
			})
		})
	}
}

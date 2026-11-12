package push

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
)

// След отказа квоты недоверенных (ADR-0054): запись в журнале, прореженная
// раздельно по источникам, и счётчики — publish_total{overflow} для всякого
// отказа и свой счётчик только для отказа квоты (СК-191). Сама квота — в
// quota_test.go.

// Отказ публикации портала журнал называет и посреди потока отказов
// браузерам: ключи прореживания у источников раздельные. Иначе отказы квоты
// недоверенных закрывали бы окно, и единственный след потерянной публикации
// PHP — запись в журнале, ответ портал не разбирает (ADR-0004) — пропал бы.
func TestTrustedRefusalIsLoggedAmidUntrustedRefusals(t *testing.T) {
	store := newGatedNext(t)
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Metrics: spy, Logger: sink.logger(), QueueMessages: 4})

	first := runAsync(context.Background(), core, trustedBody(t, 10))
	<-store.held
	untrusted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return untrustedBody(t, 10) })
	require.ErrorIsf(t, refusal, ErrQueueFull, "недоверенная сверх половины предела обязана отвергаться")
	for i := range 3 {
		_, err := core.Publish(t.Context(), untrustedBody(t, 10))
		require.ErrorIsf(t, err, ErrQueueFull, "повторная недоверенная %d сверх квоты обязана отвергаться", i)
	}
	trusted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return trustedBody(t, 10) })
	require.ErrorIsf(t, refusal, ErrQueueFull, "публикация портала сверх предела обязана отвергаться")

	log := sink.String()
	assert.Equalf(t, 2, strings.Count(log, "публикация отвергнута до выдачи mid"),
		"отказы браузерам и отказ порталу — по записи на источник в окне, журнал: %s", log)
	assert.Containsf(t, log, "trust=недоверенный", "запись об отказе называет источник, журнал: %s", log)
	assert.Containsf(t, log, "trust=доверенный", "отказ порталу виден и после отказов браузерам, журнал: %s", log)
	published, _, _, _ := spy.snapshot()
	assert.Equalf(t, 5, countOf(published, PublishOverflow), "метрика считает каждый отказ, получено %v", published)
	assert.Lenf(t, spy.untrustedOverflows(), 4,
		"счётчик квоты недоверенных — только отказы браузерам, без отказа порталу (СК-191)")

	store.open()
	for i, w := range append(append([]<-chan error{first}, untrusted...), trusted...) {
		require.NoErrorf(t, outcome(t, w, 2*time.Second, "принятая публикация не исполнилась"),
			"принятая публикация %d обязана исполниться", i)
	}
}

// groupOfTwo — группа из двух сообщений источника trust: портала — приватному
// каналу, браузера — публичному с подписью.
func groupOfTwo(t *testing.T, trust Trust) PublishRequest {
	t.Helper()
	receiver := func() *pb.Receiver { return privateReceiver(t, chanPrivate) }
	if trust == Untrusted {
		receiver = func() *pb.Receiver { return publicReceiver(t, chanPublic) }
	}
	return request(t, trust, batch(incoming(
		message(jsonBody("m", 10), 60, receiver()),
		message(jsonBody("m", 10), 60, receiver()),
	)))
}

// Отказ квоты недоверенных считают две серии: publish_total{overflow} — как
// всякий отказ до выдачи mid, и свой счётчик — только его, по сообщению
// группы (СК-191). Отказ порталу при полной очереди свой счётчик не трогает:
// по нему эксплуатант отличает «браузеры упёрлись в свою половину» от
// «очередь арендатора забита целиком», а панели по overflow видят оба.
func TestUntrustedQuotaRefusalIsCountedApartFromFullQueue(t *testing.T) {
	cases := []struct {
		name      string
		trust     Trust
		untrusted int // отказов квоты недоверенных: по сообщению отвергнутой группы
	}{
		{name: "квота недоверенных", trust: Untrusted, untrusted: 2},
		{name: "полная очередь у портала", trust: Trusted, untrusted: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newGatedNext(t)
			spy := &metricsSpy{}
			core := newCore(t, Options{Store: store, Metrics: spy, QueueMessages: 4})
			tenantID := testTenant(t).ID

			first := runAsync(context.Background(), core, trustedBody(t, 10))
			<-store.held
			accepted, refusal := fillUntilRefused(t, core, spy, 4, func() PublishRequest { return groupOfTwo(t, tc.trust) })
			require.ErrorIsf(t, refusal, ErrQueueFull, "группа %s сверх доступного ей предела обязана отвергаться", tc.trust)

			published, _, _, _ := spy.snapshot()
			assert.Equalf(t, 2, countOf(published, PublishOverflow),
				"publish_total{overflow} считает каждое сообщение отвергнутой группы любого источника, получено %v", published)
			got := spy.untrustedOverflows()
			assert.Equalf(t, tc.untrusted, countOf(got, tenantID),
				"счётчик квоты недоверенных под арендатором %q, получено %v", tenantID, got)
			assert.Lenf(t, got, tc.untrusted, "счётчик квоты недоверенных — только отказы квоты, получено %v", got)

			store.open()
			for i, w := range append([]<-chan error{first}, accepted...) {
				require.NoErrorf(t, outcome(t, w, 2*time.Second, "принятая публикация не исполнилась"),
					"принятая публикация %d обязана исполниться", i)
			}
		})
	}
}

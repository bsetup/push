package push

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/hub"
)

func newSharedResyncStand(t *testing.T, st Store) *resyncStand {
	t.Helper()
	s := &resyncStand{bus: newFakeBus(), presence: newFakePresence(), sink: &logSink{}, metrics: &metricsSpy{}}
	s.bus.stream = make(chan Envelope)
	s.core = newCore(t, Options{Store: st, Bus: s.bus, Presence: s.presence, Logger: s.sink.logger(), Metrics: s.metrics})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.core.Consume(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var err error
	s.sub, err = s.core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t)})
	require.NoErrorf(t, err, "подписка обязана пройти")
	return s
}

func TestBusBreakDoesNotLetLocalMessageLeapOverPeerMessage(t *testing.T) {
	shared := &historyStore{}
	s := newSharedResyncStand(t, shared)
	local := &deliveryRig{core: s.core, store: shared, refs: deliveryRefs(t)}
	peerBus := newFakeBus()
	peer := &deliveryRig{
		core:  newCore(t, Options{Store: shared, Bus: peerBus, Origin: peerOther}),
		store: shared,
		refs:  local.refs,
	}
	s.registry(testOrigin, peerOther)
	s.observe(t)

	s.breakBus(t)
	peer.publish(t, `"m1"`)
	require.NoErrorf(t, peer.core.Drain(t.Context()), "конверт m1 обязан уйти на шину соседа")
	m1 := local.lastStored(t)
	local.publish(t, `"L"`)

	live := nextLive(s.sub, 2*time.Second)
	require.NotNilf(t, live, "локальная публикация L обязана дойти до подписчика и в разрыве шины")
	require.Equalf(t, `"L"`, live.GetBody(), "подписчику приходит L: конверта m1 нет, подписка шины в разрыве")
	cursor := midOf(t, live)
	require.Negativef(t, m1.Compare(cursor), "m1 получил mid раньше L из общего счётчика: %s < %s (ADR-0002)", m1, cursor)

	log := s.resume(t, peerBus.envelopes()...)

	missed := nextLive(s.sub, 2*time.Second)
	require.NotNilf(t, missed, "m1, дочитанный шиной за разрыв, обязан дойти живьём по тому же соединению "+
		"(причина соединения: %v), журнал: %s", s.sub.Conn.Reason(), log)
	assert.Equalf(t, `"m1"`, missed.GetBody(), "следом за L приходит m1, пропущенный за разрыв")
	assert.Equalf(t, m1, midOf(t, missed),
		"курсор клиента откатывается к m1 (%s): L после него клиент получит по курсору повтором", m1)
	assert.Equalf(t, hub.ReasonActive, s.sub.Conn.Reason(),
		"непрерывность доказана — соединение не снимается, журнал: %s", log)
	assert.Containsf(t, log, "level=INFO", "восстановление с дочитанным — запись info: %s", log)
	assert.Containsf(t, log, "envelopes=1", "запись называет число дочитанных конвертов: %s", log)
}

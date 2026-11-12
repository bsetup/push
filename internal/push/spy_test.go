package push

import (
	"context"
	"sync/atomic"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// portSpy считает обращения ядра к трём портам — любым методом, с любым
// исходом. Нужен там, где свойство — «ни одного обращения», и проверять его
// последствиями (записи, метки) значит пропустить обращение без последствий:
// пустую партию или чтение присутствия.
type portSpy struct {
	store, presence, bus atomic.Int64
}

func (s *portSpy) calls() [3]int64 {
	return [3]int64{s.store.Load(), s.presence.Load(), s.bus.Load()}
}

type spyStore struct {
	Store
	spy *portSpy
}

func (s spyStore) Commit(ctx context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	s.spy.store.Add(1)
	return s.Store.Commit(ctx, tn, drafts)
}

func (s spyStore) Since(
	ctx context.Context,
	tn string,
	rcpt []channel.Ref,
	c protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	s.spy.store.Add(1)
	return s.Store.Since(ctx, tn, rcpt, c)
}

func (s spyStore) LastID(ctx context.Context, tn string, rcpt []channel.Ref) (protocol.MessageID, error) {
	s.spy.store.Add(1)
	return s.Store.LastID(ctx, tn, rcpt)
}

type spyPresence struct {
	Presence
	spy *portSpy
}

func (p spyPresence) Touch(ctx context.Context, tn string, rcpt []channel.Ref) error {
	p.spy.presence.Add(1)
	return p.Presence.Touch(ctx, tn, rcpt)
}

func (p spyPresence) Online(ctx context.Context, tn string, rcpt []channel.Ref) ([]bool, error) {
	p.spy.presence.Add(1)
	return p.Presence.Online(ctx, tn, rcpt)
}

func (p spyPresence) PublishStats(ctx context.Context, s ProcessStats) error {
	p.spy.presence.Add(1)
	return p.Presence.PublishStats(ctx, s)
}

func (p spyPresence) Processes(ctx context.Context) ([]ProcessStats, error) {
	p.spy.presence.Add(1)
	return p.Presence.Processes(ctx)
}

func (p spyPresence) RemoveStats(ctx context.Context, uid string) error {
	p.spy.presence.Add(1)
	return p.Presence.RemoveStats(ctx, uid)
}

type spyBus struct {
	Bus
	spy *portSpy
}

func (b spyBus) Publish(ctx context.Context, envs ...Envelope) error {
	b.spy.bus.Add(1)
	return b.Bus.Publish(ctx, envs...)
}

func (b spyBus) Subscribe(ctx context.Context) (<-chan Envelope, error) {
	b.spy.bus.Add(1)
	return b.Bus.Subscribe(ctx)
}

// spiedOptions — порты ядра за шпионом.
func spiedOptions(spy *portSpy) Options {
	return Options{
		Store:    spyStore{Store: newFakeStore(), spy: spy},
		Presence: spyPresence{Presence: newFakePresence(), spy: spy},
		Bus:      spyBus{Bus: newFakeBus(), spy: spy},
	}
}

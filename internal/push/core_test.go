package push

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/tenant"
)

const (
	chanPrivate = "aa000000000000000000000000000001"
	chanPublic  = "bb000000000000000000000000000002"
	chanOther   = "cc000000000000000000000000000003"

	testKey = "ключ подписи стенда"

	testOrigin = "host-1-84213-9f2c7a1b"
)

var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

// Реальные драйверы импортируют push и создали бы цикл; фейки позволяют
// управлять задержкой записи (ADR-0004).
func newCore(t testing.TB, o Options) *Core {
	t.Helper()
	if o.Store == nil {
		o.Store = newFakeStore()
	}
	if o.Bus == nil {
		o.Bus = newFakeBus()
	}
	if o.Presence == nil {
		o.Presence = newFakePresence()
	}
	if o.Origin == "" {
		o.Origin = testOrigin
	}
	if o.Limits == (config.Limits{}) {
		o.Limits = testLimits()
	}
	return New(o)
}

func testLimits() config.Limits {
	return config.Limits{
		MaxPayload:            1048576,
		MaxMessagesPerRequest: 100,
		MaxChannelsPerRequest: 100,
		MaxConnPerChannel:     100,
		MessageTTL:            config.Duration(24 * time.Hour),
		ChannelTTL:            config.Duration(24 * time.Hour),
		OnlineTTL:             config.Duration(120 * time.Second),
		OnlineDelta:           config.Duration(10 * time.Second),
	}
}

func testTenant(t testing.TB) *tenant.Tenant {
	t.Helper()
	reg := tenant.FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1"},
		Limits:     testLimits(),
		TenantList: []config.Tenant{{ID: "default", Key: testKey, Enabled: true, Limits: testLimits()}},
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")

	tn, err := reg.Resolve(t.Context(), tenant.Selector{})
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться без признаков запроса")
	return tn
}

// sign вычисляет подпись независимо от Verifier, чтобы не проверять реализацию ею же.
func sign(t *testing.T, hexID string) []byte {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte("public:" + hexID))
	return mac.Sum(nil)
}

func idBytes(t testing.TB, hexID string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан быть hex", hexID)
	return raw
}

func batch(reqs ...*pb.Request) *pb.RequestBatch { return &pb.RequestBatch{Requests: reqs} }

func incoming(msgs ...*pb.IncomingMessage) *pb.Request {
	return &pb.Request{Command: &pb.Request_IncomingMessages{
		IncomingMessages: &pb.IncomingMessagesRequest{Messages: msgs},
	}}
}

func channelStats(ids ...*pb.ChannelId) *pb.Request {
	return &pb.Request{Command: &pb.Request_ChannelStats{
		ChannelStats: &pb.ChannelStatsRequest{Channels: ids},
	}}
}

func serverStats() *pb.Request {
	return &pb.Request{Command: &pb.Request_ServerStats{ServerStats: &pb.ServerStatsRequest{}}}
}

func registration() *pb.Request {
	return &pb.Request{Command: &pb.Request_Registration{Registration: &pb.RegisterRequest{Host: "portal.example"}}}
}

func message(body string, expiry uint32, rcpt ...*pb.Receiver) *pb.IncomingMessage {
	return &pb.IncomingMessage{Receivers: rcpt, Body: body, Expiry: expiry}
}

func privateReceiver(t testing.TB, hexID string) *pb.Receiver {
	t.Helper()
	return &pb.Receiver{Id: idBytes(t, hexID), IsPrivate: true}
}

func publicReceiver(t *testing.T, hexID string) *pb.Receiver {
	t.Helper()
	return &pb.Receiver{Id: idBytes(t, hexID), Signature: sign(t, hexID)}
}

func privateChannelID(t *testing.T, hexID string) *pb.ChannelId {
	t.Helper()
	return &pb.ChannelId{Id: idBytes(t, hexID), IsPrivate: true}
}

func publicChannelID(t *testing.T, hexID string) *pb.ChannelId {
	t.Helper()
	return &pb.ChannelId{Id: idBytes(t, hexID), Signature: sign(t, hexID)}
}

func ref(t *testing.T, hexID string) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	return channel.Ref{Private: id}
}

type storeCall struct {
	tenant string
	msg    *pb.OutgoingMessage
	rcpt   []channel.Ref
}

// gate задерживает Commit, entered отмечает вход; reject отклоняет всю партию
// без записи, как драйвер (ADR-0040).
type fakeStore struct {
	mu      sync.Mutex
	counter uint64
	calls   []storeCall
	parts   []int

	gate      chan struct{}
	entered   chan struct{}
	commitErr error
	reject    func(Draft) error
	since     []*pb.OutgoingMessage
	sinceErr  error
	last      protocol.MessageID
	lastErr   error
	sinceArgs []channel.Ref
}

func newFakeStore() *fakeStore {
	return &fakeStore{entered: make(chan struct{}, 1)}
}

func (s *fakeStore) Commit(_ context.Context, tn string, drafts []Draft) ([]protocol.MessageID, error) {
	s.mu.Lock()
	gate, err, reject := s.gate, s.commitErr, s.reject
	s.parts = append(s.parts, len(drafts))
	s.mu.Unlock()
	// Заполненный канал отметок не должен остановить синхронную фиксацию.
	select {
	case s.entered <- struct{}{}:
	default:
	}
	if gate != nil {
		<-gate
	}
	if err != nil {
		return nil, err
	}
	for _, d := range drafts {
		if reject == nil {
			break
		}
		if err := reject(d); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]protocol.MessageID, len(drafts))
	for i, d := range drafts {
		s.counter++
		id, err := protocol.NewMessageID(base, s.counter)
		if err != nil {
			return nil, err
		}
		ids[i] = id
		if d.Message.GetExpiry() > 0 {
			s.calls = append(s.calls, storeCall{tenant: tn, msg: d.Message, rcpt: d.Rcpt})
		}
	}
	return ids, nil
}

func (s *fakeStore) partitions() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.parts...)
}

func (s *fakeStore) Since(
	_ context.Context,
	_ string,
	rcpt []channel.Ref,
	_ protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sinceArgs = rcpt
	return s.since, s.sinceErr
}

func (s *fakeStore) LastID(_ context.Context, _ string, _ []channel.Ref) (protocol.MessageID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last, s.lastErr
}

func (s *fakeStore) sinceRefs() []channel.Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sinceArgs
}

func (s *fakeStore) appends() []storeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storeCall(nil), s.calls...)
}

type fakeBus struct {
	mu      sync.Mutex
	sent    []Envelope
	batches []int
	err     error
	stream  chan Envelope
}

func newFakeBus() *fakeBus { return &fakeBus{stream: make(chan Envelope, 16)} }

func (b *fakeBus) Publish(_ context.Context, envs ...Envelope) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	b.sent = append(b.sent, envs...)
	b.batches = append(b.batches, len(envs))
	return nil
}

func (b *fakeBus) batchSizes() []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.batches...)
}

func (b *fakeBus) Subscribe(_ context.Context) (<-chan Envelope, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stream, b.err
}

func (b *fakeBus) envelopes() []Envelope {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Envelope(nil), b.sent...)
}

type fakePresence struct {
	mu      sync.Mutex
	on      map[channel.ID]bool
	touched [][]channel.Ref
	err     error
	procs   []ProcessStats

	// hold вызывается перед чтением реестра вне блокировки; nil отключает ожидание.
	hold func()
}

func newFakePresence() *fakePresence { return &fakePresence{on: map[channel.ID]bool{}} }

func (p *fakePresence) Touch(_ context.Context, _ string, rcpt []channel.Ref) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.touched = append(p.touched, rcpt)
	return nil
}

func (p *fakePresence) Online(_ context.Context, _ string, rcpt []channel.Ref) ([]bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	out := make([]bool, 0, len(rcpt))
	for _, r := range rcpt {
		out = append(out, p.on[r.Private] || p.on[r.Public])
	}
	return out, nil
}

func (p *fakePresence) PublishStats(_ context.Context, s ProcessStats) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.procs = append(p.procs, s)
	return p.err
}

func (p *fakePresence) RemoveStats(context.Context, string) error { return nil }

func (p *fakePresence) Processes(_ context.Context) ([]ProcessStats, error) {
	p.mu.Lock()
	hold := p.hold
	p.mu.Unlock()
	if hold != nil {
		hold()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.procs, p.err
}

func (p *fakePresence) markOnline(t *testing.T, hexID string) {
	t.Helper()
	id, err := channel.ParseID(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан разбираться", hexID)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.on[id] = true
}

func (p *fakePresence) touches() [][]channel.Ref {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]channel.Ref(nil), p.touched...)
}

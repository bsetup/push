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
	// Идентификаторы каналов: настоящие порождаются как md5, тестам важна
	// только различимость.
	chanPrivate = "aa000000000000000000000000000001"
	chanPublic  = "bb000000000000000000000000000002"
	chanOther   = "cc000000000000000000000000000003"

	// Ключ подписи арендатора: байты строки как есть, без hex-декодирования
	// (FR-04).
	testKey = "ключ подписи стенда"

	// Идентификатор процесса-издателя (ADR-0019).
	testOrigin = "host-1-84213-9f2c7a1b"
)

// base — время часов фейкового хранилища: фиксированное, чтобы created и mid
// в ассершнах были предсказуемы.
var base = time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)

// newCore собирает ядро на фейковых портах. Реальные драйверы из
// internal/backend здесь недоступны и не нужны: они импортируют этот пакет
// (push.Envelope, push.ProcessStats), и тест в пакете push замкнул бы импорт в
// цикл. Фейки к тому же дают то, чего живой драйвер не даст, — управляемую
// задержку записи (ADR-0004).
func newCore(t *testing.T, o Options) *Core {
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

// testLimits — умолчания FR-33 выписаны в тесте намеренно: если умолчание
// уедет, тесты лимитов обязаны говорить о нём прямо, а не подстраиваться.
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

// testTenant резолвит арендатора тем же путём, каким это делает транспорт, —
// через реестр, а не собирая структуру руками: иначе тест не заметил бы, что
// реестр перестал подставлять Verifier или лимиты.
func testTenant(t *testing.T) *tenant.Tenant {
	t.Helper()
	reg := tenant.FromConfig(config.Config{
		Security: config.Security{Key: testKey, Algo: "sha1"},
		Limits:   testLimits(),
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр арендаторов обязан загружаться")

	tn, err := reg.Resolve(t.Context(), "", "")
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться без признаков запроса")
	return tn
}

// sign — подпись публичного канала-получателя, схема №3: HMAC от ASCII-строки
// "public:"+hex(id). Тест считает её независимо от Verifier — иначе он
// проверял бы реализацию саму собой.
func sign(t *testing.T, hexID string) []byte {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(testKey))
	mac.Write([]byte("public:" + hexID))
	return mac.Sum(nil)
}

func idBytes(t *testing.T, hexID string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(hexID)
	require.NoErrorf(t, err, "идентификатор канала %q обязан быть hex", hexID)
	return raw
}

// --- строители запроса ---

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

func privateReceiver(t *testing.T, hexID string) *pb.Receiver {
	t.Helper()
	return &pb.Receiver{Id: idBytes(t, hexID), IsPrivate: true}
}

// publicReceiver — публичный получатель с верной подписью (схема №3).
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

// --- фейковые порты ---

// storeCall — одна запись в хранилище, как её увидел драйвер.
type storeCall struct {
	tenant string
	msg    *pb.OutgoingMessage
	rcpt   []channel.Ref
}

// fakeStore выдаёт mid от фиксированных часов и записывает всё, что ему
// отдали. gate позволяет задержать Append, не задерживая NextID: именно на
// этом различии стоит проверка ADR-0004.
type fakeStore struct {
	mu      sync.Mutex
	counter uint64
	calls   []storeCall

	gate      chan struct{}
	appended  chan struct{}
	nextErr   error
	appendErr error
	since     []*pb.OutgoingMessage
	sinceErr  error
	last      protocol.MessageID
	lastErr   error
	sinceArgs []channel.Ref
}

func newFakeStore() *fakeStore { return &fakeStore{appended: make(chan struct{}, 64)} }

func (s *fakeStore) NextID(_ context.Context, _ string) (protocol.MessageID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextErr != nil {
		return protocol.MessageID{}, s.nextErr
	}
	s.counter++
	return protocol.NewMessageID(base, s.counter)
}

func (s *fakeStore) Append(_ context.Context, tn string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	s.mu.Lock()
	gate, err := s.gate, s.appendErr
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}

	s.mu.Lock()
	s.calls = append(s.calls, storeCall{tenant: tn, msg: msg, rcpt: rcpt})
	s.mu.Unlock()

	s.appended <- struct{}{}
	return err
}

func (s *fakeStore) Since(_ context.Context, _ string, rcpt []channel.Ref, _ protocol.MessageID) ([]*pb.OutgoingMessage, error) {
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

// sinceRefs — каналы, по которым спрашивали историю; nil, если не спрашивали.
func (s *fakeStore) sinceRefs() []channel.Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sinceArgs
}

// appends — копия записанного: читается из теста, пишется из горутины записи.
func (s *fakeStore) appends() []storeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storeCall(nil), s.calls...)
}

// waitAppend дожидается завершения очередной записи. Ожидание с таймаутом
// вместо time.Sleep: запись асинхронна по ADR-0004, но не бесконечна.
func (s *fakeStore) waitAppend(t *testing.T) {
	t.Helper()
	select {
	case <-s.appended:
	case <-time.After(2 * time.Second):
		t.Fatalf("запись в хранилище не состоялась за две секунды")
	}
}

// fakeBus запоминает конверты и умеет отдавать поток входящих.
type fakeBus struct {
	mu     sync.Mutex
	sent   []Envelope
	err    error
	stream chan Envelope
}

func newFakeBus() *fakeBus { return &fakeBus{stream: make(chan Envelope, 16)} }

func (b *fakeBus) Publish(_ context.Context, env Envelope) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	b.sent = append(b.sent, env)
	return nil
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

// fakePresence отвечает по заранее заданному множеству онлайн-каналов.
type fakePresence struct {
	mu      sync.Mutex
	on      map[channel.ID]bool
	touched [][]channel.Ref
	err     error
	procs   []ProcessStats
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

func (p *fakePresence) Processes(_ context.Context) ([]ProcessStats, error) {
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

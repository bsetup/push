package push

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Доставка без потерь глазами клиента long-polling: всё, что опубликовано с
// expiry > 0 и легло в историю, клиент с курсором обязан получить — живьём
// или докачкой (FR-14). Аудит перед 1.0.0 нашёл два окна, в которых
// сохранённое сообщение пропадает молча (docs/plans/02-audit.md, П4-01 и
// П4-02, блокер Б1): оба теста ниже утверждают правильное поведение и падают
// на коде до шага 20.

// storedMessage — запись истории, как её видит фейковое хранилище.
type storedMessage struct {
	id   protocol.MessageID
	msg  *pb.OutgoingMessage
	rcpt []channel.Ref
}

// historyStore — хранилище с настоящей семантикой истории (Since отдаёт
// записанное строго после курсора) и двумя задвижками: выдачу mid можно
// задержать после выдачи, запись — до записи. Живой драйвер здесь не годится:
// internal/backend импортирует этот пакет, и тест замкнул бы импорт в цикл.
type historyStore struct {
	mu      sync.Mutex
	counter uint64
	stored  []storedMessage

	holdNext   chan struct{}
	nextHeld   chan struct{}
	holdAppend chan struct{}
	appendHeld chan struct{}
	holdStored chan struct{}
	storedHeld chan struct{}
	holdSince  chan struct{}
	sinceHeld  chan struct{}
	holdRead   chan struct{}
	readHeld   chan struct{}
}

// gateRead задерживает следующее чтение истории до выборки: всё, что
// запишется за время задержки, в неё попадёт.
func (s *historyStore) gateRead() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdRead, s.readHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateStored задерживает следующую запись уже после того, как она легла в
// историю: сообщение видно докачке, а рассылки ещё не было.
func (s *historyStore) gateStored() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdStored, s.storedHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateSince задерживает следующее чтение истории после того, как выборка
// сделана: всё, что запишется за время задержки, в неё уже не попадёт.
func (s *historyStore) gateSince() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdSince, s.sinceHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateNextID задерживает следующий NextID сразу после выдачи mid: held
// закрывается, когда издатель получил mid и стоит, release его отпускает.
func (s *historyStore) gateNextID() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdNext, s.nextHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateAppend задерживает следующую запись до того, как она легла в историю.
func (s *historyStore) gateAppend() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdAppend, s.appendHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *historyStore) NextID(_ context.Context, _ string) (protocol.MessageID, error) {
	s.mu.Lock()
	s.counter++
	id, err := protocol.NewMessageID(base, s.counter)
	hold, entered := s.holdNext, s.nextHeld
	s.holdNext, s.nextHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return id, err
}

func (s *historyStore) Append(_ context.Context, _ string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	s.mu.Lock()
	hold, entered := s.holdAppend, s.appendHeld
	s.holdAppend, s.appendHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}

	id, err := protocol.MessageIDFromBytes(msg.GetId())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.stored = append(s.stored, storedMessage{id: id, msg: msg, rcpt: slices.Clone(rcpt)})
	hold, entered = s.holdStored, s.storedHeld
	s.holdStored, s.storedHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return nil
}

func (s *historyStore) Since(_ context.Context, _ string, refs []channel.Ref, cursor protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	s.mu.Lock()
	hold, entered := s.holdRead, s.readHeld
	s.holdRead, s.readHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	out := s.since(refs, cursor)
	s.mu.Lock()
	hold, entered = s.holdSince, s.sinceHeld
	s.holdSince, s.sinceHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return out, nil
}

func (s *historyStore) since(refs []channel.Ref, cursor protocol.MessageID) []*pb.OutgoingMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []storedMessage
	for _, m := range s.stored {
		if m.id.Compare(cursor) > 0 && addressed(m.rcpt, refs) {
			found = append(found, m)
		}
	}
	slices.SortFunc(found, func(a, b storedMessage) int { return a.id.Compare(b.id) })
	out := make([]*pb.OutgoingMessage, 0, len(found))
	for _, m := range found {
		out = append(out, m.msg)
	}
	return out
}

func (s *historyStore) LastID(_ context.Context, _ string, refs []channel.Ref) (protocol.MessageID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last protocol.MessageID
	for _, m := range s.stored {
		if addressed(m.rcpt, refs) && m.id.Compare(last) > 0 {
			last = m.id
		}
	}
	return last, nil
}

// storedBodies — тела сообщений истории в порядке записи.
func (s *historyStore) storedBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.stored))
	for _, m := range s.stored {
		out = append(out, m.msg.GetBody())
	}
	return out
}

// addressed — адресовано ли сообщение хотя бы одному каналу подписки.
func addressed(rcpt, refs []channel.Ref) bool {
	for _, r := range rcpt {
		for _, s := range refs {
			if !r.Private.IsZero() && r.Private == s.Private {
				return true
			}
		}
	}
	return false
}

// deliveryRig — ядро на historyStore и приватный канал подписчика.
type deliveryRig struct {
	core  *Core
	store *historyStore
	refs  []channel.Ref
}

func newDeliveryRig(t *testing.T) *deliveryRig {
	t.Helper()
	st := &historyStore{}
	return &deliveryRig{core: newCore(t, Options{Store: st}), store: st, refs: deliveryRefs(t)}
}

// deliveryRefs — подписка на приватный канал, в который публикует rig.
func deliveryRefs(t *testing.T) []channel.Ref {
	t.Helper()
	return []channel.Ref{ref(t, chanPrivate)}
}

// publish — публикация так, как её делает PHP-модуль на доверенном маршруте:
// одно сообщение приватному каналу, expiry > 0 — то есть с записью в историю.
func (r *deliveryRig) publish(t *testing.T, body string) {
	t.Helper()
	require.NoErrorf(t, r.send(r.request(t, body)), "публикация %s обязана приниматься", body)
}

// request — запрос публикации одного сообщения с записью в историю. Собирается
// в горутине теста: require из чужой горутины не останавливает тест
// (FailNow обязан звать тот, кто его запустил).
func (r *deliveryRig) request(t *testing.T, body string) PublishRequest {
	t.Helper()
	return PublishRequest{Tenant: testTenant(t), Trust: Trusted,
		Batch: batch(incoming(message(body, 3600, privateReceiver(t, chanPrivate))))}
}

func (r *deliveryRig) send(req PublishRequest) error {
	_, err := r.core.Publish(context.Background(), req)
	return err
}

// publishAsync — публикация в своей горутине: издатель может стоять на
// задвижке хранилища, и тест не должен стоять вместе с ним. Исход приходит
// каналом и проверяется в горутине теста.
func (r *deliveryRig) publishAsync(t *testing.T, body string) <-chan error {
	t.Helper()
	req := r.request(t, body)
	done := make(chan error, 1)
	go func() { done <- r.send(req) }()
	return done
}

// waitStored дожидается, пока в истории окажутся все названные тела.
func (r *deliveryRig) waitStored(t *testing.T, bodies ...string) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		stored := r.store.storedBodies()
		for _, b := range bodies {
			if !slices.Contains(stored, b) {
				return false
			}
		}
		return true
	}, 2*time.Second, time.Millisecond, "история обязана получить %v", bodies)
}

// subscribe — подписка с курсором; накопленное докачкой сразу идёт в got.
func (r *deliveryRig) subscribe(t *testing.T, cursor protocol.MessageID, got map[string]bool) *Subscription {
	t.Helper()
	sub, err := r.core.Subscribe(context.Background(), SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: cursor})
	require.NoErrorf(t, err, "подписка с курсором %s обязана проходить", cursor)
	for _, m := range sub.Backlog {
		got[m.GetBody()] = true
	}
	return sub
}

// nextLive забирает очередное живое сообщение соединения или nil по истечении
// limit.
func nextLive(sub *Subscription, limit time.Duration) *pb.OutgoingMessage {
	select {
	case m := <-sub.Conn.Out():
		return m
	case <-time.After(limit):
		return nil
	}
}

func midOf(t *testing.T, m *pb.OutgoingMessage) protocol.MessageID {
	t.Helper()
	id, err := protocol.MessageIDFromBytes(m.GetId())
	require.NoErrorf(t, err, "mid доставленного сообщения обязан разбираться")
	return id
}

// П4-01: клиент переподключается с курсором, пока запись B ещё не легла в
// историю. На коде до шага 20 рассылка B уже прошла мимо (клиента в реестре
// не было), докачка B не находит (записи ещё нет), а следующее живое C
// сдвигает курсор за B — и B не придёт уже никогда.
func TestCursorSubscriberGetsMessageWhoseWriteIsPending(t *testing.T) {
	r := newDeliveryRig(t)
	got := map[string]bool{}

	r.publish(t, `"A"`)
	r.waitStored(t, `"A"`)
	cursorA, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор после A обязан читаться")

	held, release := r.store.gateAppend()
	t.Cleanup(release)
	doneB := r.publishAsync(t, `"B"`)
	<-held

	sub := r.subscribe(t, cursorA, got)
	release()
	r.publish(t, `"C"`)
	var last *pb.OutgoingMessage
	for last == nil || last.GetBody() != `"C"` {
		last = nextLive(sub, 2*time.Second)
		require.NotNilf(t, last, "живое C обязано дойти до подписчика; получено: %v", got)
		got[last.GetBody()] = true
	}
	r.core.Unsubscribe(sub.Conn)
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	r.waitStored(t, `"B"`, `"C"`)

	again := r.subscribe(t, midOf(t, last), got)
	r.core.Unsubscribe(again.Conn)

	require.Truef(t, got[`"B"`], "B (expiry > 0, лежит в истории) обязан дойти до клиента с курсором; получено: %v", got)
}

// П4-02: A получил mid₁ раньше, чем B получил mid₂, но разослан позже.
// Long-polling отвечает первым пришедшим сообщением и переподключается с его
// mid; на коде до шага 20 это B (mid₂), A приходит в реестр, где клиента уже
// нет, а докачка с курсором mid₂ не вернёт mid₁ никогда.
func TestMessageWithSmallerMidIsNotDeliveredAfterLargerOne(t *testing.T) {
	r := newDeliveryRig(t)
	got := map[string]bool{}

	r.publish(t, `"seed"`)
	r.waitStored(t, `"seed"`)
	seed, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор после seed обязан читаться")
	sub := r.subscribe(t, seed, got)

	held, release := r.store.gateNextID()
	t.Cleanup(release)
	doneA := r.publishAsync(t, `"A"`)
	<-held
	doneB := r.publishAsync(t, `"B"`)

	// Первым приходит то, что разослано первым. Пока A стоит на задвижке,
	// упорядоченная доставка не разошлёт и B — тогда A отпускается, и
	// первым приходит он; без упорядочивания первым приходит B.
	first := nextLive(sub, 300*time.Millisecond)
	if first == nil {
		release()
		first = nextLive(sub, 2*time.Second)
	}
	require.NotNilf(t, first, "хотя бы одно из A и B обязано дойти живьём")
	got[first.GetBody()] = true
	r.core.Unsubscribe(sub.Conn)

	release()
	require.NoErrorf(t, <-doneA, "публикация A обязана приниматься")
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	r.waitStored(t, `"A"`, `"B"`)

	again := r.subscribe(t, midOf(t, first), got)
	r.core.Unsubscribe(again.Conn)

	require.Truef(t, got[`"A"`] && got[`"B"`],
		"и A, и B лежат в истории и обязаны дойти до клиента; получено: %v", got)
}

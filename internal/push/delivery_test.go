package push

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Доставка без потерь глазами клиента long-polling: всё, что опубликовано с
// expiry > 0 и легло в историю, клиент с курсором обязан получить — живьём
// или докачкой (FR-14). Два окна, в которых сохранённое сообщение пропадало
// молча, закрыла запись до рассылки (ADR-0039): оба теста ниже утверждают
// правильное поведение и падали на коде, рассылавшем раньше записи.

// storedMessage — запись истории, как её видит фейковое хранилище.
type storedMessage struct {
	id   protocol.MessageID
	msg  *pb.OutgoingMessage
	rcpt []channel.Ref
}

// historyStore — хранилище с настоящей семантикой истории (Since отдаёт
// записанное строго после курсора) и задвижками: фиксацию можно задержать
// до того, как партия легла в историю, и после. Живой драйвер здесь не
// годится: internal/backend импортирует этот пакет, и тест замкнул бы импорт в
// цикл.
type historyStore struct {
	mu      sync.Mutex
	counter uint64
	stored  []storedMessage

	holdCommit chan struct{}
	commitHeld chan struct{}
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

// gateStored задерживает следующую фиксацию уже после того, как партия
// легла в историю: сообщения видны докачке, а рассылки ещё не было.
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

// gateCommit задерживает следующую фиксацию до того, как партия легла в
// историю: held закрывается, когда издатель стоит на задвижке, release его
// отпускает.
func (s *historyStore) gateCommit() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdCommit, s.commitHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *historyStore) Commit(_ context.Context, _ string, drafts []Draft) ([]protocol.MessageID, error) {
	s.mu.Lock()
	hold, entered := s.holdCommit, s.commitHeld
	s.holdCommit, s.commitHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}

	s.mu.Lock()
	ids := make([]protocol.MessageID, len(drafts))
	for i, d := range drafts {
		s.counter++
		id, err := protocol.NewMessageID(base, s.counter)
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		ids[i] = id
		if d.Message.GetExpiry() > 0 {
			// История хранит своё представление сообщения: mid и created
			// выданы, остальное — копия черновика.
			msg := &pb.OutgoingMessage{Id: id.Bytes(), Body: d.Message.GetBody(), Expiry: d.Message.GetExpiry(),
				Created: createdSeconds(id), Sender: d.Message.GetSender()}
			s.stored = append(s.stored, storedMessage{id: id, msg: msg, rcpt: slices.Clone(d.Rcpt)})
		}
	}
	hold, entered = s.holdStored, s.storedHeld
	s.holdStored, s.storedHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return ids, nil
}

func (s *historyStore) Since(
	_ context.Context,
	_ string,
	refs []channel.Ref,
	cursor protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	s.mu.Lock()
	hold, entered := s.holdRead, s.readHeld
	s.holdRead, s.readHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	out := s.sinceInHistory(refs, cursor)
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

func (s *historyStore) sinceInHistory(refs []channel.Ref, cursor protocol.MessageID) []*pb.OutgoingMessage {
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

// subscribe — подписка с курсором (nil — без курсора); накопленное докачкой
// сразу идёт в got.
func (r *deliveryRig) subscribe(t *testing.T, cursor *protocol.MessageID, got map[string]bool) *Subscription {
	t.Helper()
	sub, err := r.core.Subscribe(
		context.Background(),
		SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: cursor},
	)
	require.NoErrorf(t, err, "подписка с курсором %v обязана проходить", cursor)
	for _, m := range sub.Backlog {
		got[m.GetBody()] = true
	}
	return sub
}

// await дожидается подписки, начатой subscribeAsync, и складывает её
// докачку в got. Подписка с курсором ждёт партию, которую конвейер
// исполняет сейчас (ADR-0040), поэтому тест, держащий партию на задвижке,
// подписывается в своей горутине.
func (r *deliveryRig) await(t *testing.T, pending <-chan subscribed, got map[string]bool) *Subscription {
	t.Helper()
	res := <-pending
	require.NoErrorf(t, res.err, "подписка с курсором обязана проходить")
	sub := res.sub
	for _, m := range sub.Backlog {
		got[m.GetBody()] = true
	}
	return sub
}

// giveRegistration даёт подписке, начатой subscribeAsync, встать в реестр:
// подписка, не ждущая партии, встаёт сразу, а ждущая — не встанет, пока
// партию держат, и тогда ожидание кончается по сроку. Больше в реестре этого
// стенда никого нет.
func (r *deliveryRig) giveRegistration() {
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
		if r.core.Hub().Channels() > 0 {
			return
		}
		runtime.Gosched()
	}
}

// nextLive забирает очередное живое сообщение соединения или nil по истечении
// limit.
func nextLive(sub *Subscription, limit time.Duration) *pb.OutgoingMessage {
	if got := awaitOut(sub.Conn, limit); got != nil {
		return got.Message
	}
	return nil
}

// awaitOut ждёт очередное сообщение в очереди соединения не дольше limit;
// nil — не пришло.
func awaitOut(conn *hub.Conn, limit time.Duration) *protocol.Outgoing {
	deadline := time.After(limit)
	for {
		if o := conn.Take(); o != nil {
			return o
		}
		select {
		case <-conn.Ready():
		case <-deadline:
			return nil
		}
	}
}

func midOf(t *testing.T, m *pb.OutgoingMessage) protocol.MessageID {
	t.Helper()
	id, err := protocol.MessageIDFromBytes(m.GetId())
	require.NoErrorf(t, err, "mid доставленного сообщения обязан разбираться")
	return id
}

// Клиент переподключается с курсором, пока запись B ещё не легла в
// историю. Когда рассылка шла раньше записи, она проходила мимо (клиента в
// реестре не было), докачка B не находила (записи ещё нет), а следующее живое
// C сдвигало курсор за B — и B не приходил уже никогда.
func TestCursorSubscriberGetsMessageWhoseWriteIsPending(t *testing.T) {
	r := newDeliveryRig(t)
	got := map[string]bool{}

	r.publish(t, `"A"`)
	r.waitStored(t, `"A"`)
	cursorA, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор после A обязан читаться")

	held, release := r.store.gateCommit()
	t.Cleanup(release)
	doneB := r.publishAsync(t, `"B"`)
	<-held

	pending := r.subscribeAsync(t, cursorA)
	r.giveRegistration()
	release()
	sub := r.await(t, pending, got)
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

	again := r.subscribe(t, new(midOf(t, last)), got)
	r.core.Unsubscribe(again.Conn)

	require.Truef(t, got[`"B"`], "B (expiry > 0, лежит в истории) обязан дойти до клиента с курсором; получено: %v", got)
}

// A получил mid₁ раньше, чем B получил mid₂, но разослан позже.
// Long-polling отвечает первым пришедшим сообщением и переподключается с его
// mid; когда порядок рассылки расходился с порядком mid, это был B (mid₂), A
// приходил в реестр, где клиента уже нет, а докачка с курсором mid₂ не вернёт
// mid₁ никогда.
func TestMessageWithSmallerMidIsNotDeliveredAfterLargerOne(t *testing.T) {
	r := newDeliveryRig(t)
	got := map[string]bool{}

	r.publish(t, `"seed"`)
	r.waitStored(t, `"seed"`)
	seed, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор после seed обязан читаться")
	sub := r.subscribe(t, &seed, got)

	held, release := r.store.gateCommit()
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

	again := r.subscribe(t, new(midOf(t, first)), got)
	r.core.Unsubscribe(again.Conn)

	require.Truef(t, got[`"A"`] && got[`"B"`],
		"и A, и B лежат в истории и обязаны дойти до клиента; получено: %v", got)
}

// Партия становится видна в истории целиком, а расходится по сообщению: между
// фиксацией и рассылкой её сообщения видны чтению истории (ADR-0040). Клиент,
// получивший курсор последнего mid партии в этом окне, переподключается с ним,
// и его новая подписка не должна получить живьём начало той же партии: mid
// меньше курсора — инверсия порядка, а для клиента — повтор. Ни докачка, ни
// Last-Message-Id ответа по таймауту такой курсор этому процессу уже не
// отдадут — оба ждут партию, видимую в чтении, — но курсор, прочитанный из
// общей истории без ожидания этой партии, клиент приносит с другого инстанса
// кластера: так он и читается здесь, прямо из хранилища. Пока публикация
// фиксировалась по одному сообщению, в этом окне стояло одно сообщение, и его
// покрывал курсор в множестве Seen; у партии их несколько. Подписка, вставшая
// в реестр раньше, чем рассылку отпустили, — это и есть окно.
func TestReconnectAfterReadingPartitionFromHistoryGetsNoEarlierLive(t *testing.T) {
	r := newDeliveryRig(t)

	r.publish(t, `"seed"`)
	r.waitStored(t, `"seed"`)

	storedHeld, releaseStored := r.store.gateStored()
	t.Cleanup(releaseStored)
	done := make(chan error, 1)
	req := PublishRequest{Tenant: testTenant(t), Trust: Trusted, Batch: batch(incoming(
		message(`"A1"`, 3600, privateReceiver(t, chanPrivate)),
		message(`"A2"`, 3600, privateReceiver(t, chanPrivate)),
	))}
	go func() { done <- r.send(req) }()
	<-storedHeld

	cursor, err := r.store.LastID(context.Background(), testTenant(t).ID, r.refs)
	require.NoErrorf(t, err, "курсор обязан читаться")
	require.Equalf(t, `"A2"`, r.store.storedBodies()[2], "партия видна истории целиком ещё до рассылки")

	pending := r.subscribeAsync(t, cursor)
	r.giveRegistration()
	releaseStored()
	require.NoErrorf(t, <-done, "публикация партии обязана приниматься")
	second := r.await(t, pending, map[string]bool{})
	t.Cleanup(func() { r.core.Unsubscribe(second.Conn) })

	r.publish(t, `"B"`)
	assert.Equalf(t, []string{`"B"`}, received(second),
		"после курсора %s клиент обязан получить ровно B — ни докачкой, ни живьём начала уже прочитанной партии", cursor)
}

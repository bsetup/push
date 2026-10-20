package push

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// I2 (ADR-0039): подписка встаёт в реестр раньше, чем читает историю. Иначе
// сообщение, записанное после выборки и разосланное до регистрации, клиент не
// получал ни докачкой, ни живьём (П4-01, сторона подписки).

// subscribeAsync — подписка с курсором в своей горутине: чтение истории стоит
// на задвижке, и тест не должен стоять вместе с ним. Запрос собирается в
// горутине теста — require из чужой горутины тест не останавливает.
func (r *deliveryRig) subscribeAsync(t *testing.T, cursor protocol.MessageID) <-chan subscribed {
	t.Helper()
	req := SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: cursor}
	done := make(chan subscribed, 1)
	go func() {
		sub, err := r.core.Subscribe(context.Background(), req)
		done <- subscribed{sub: sub, err: err}
	}()
	return done
}

type subscribed struct {
	sub *Subscription
	err error
}

// lastStored — курсор клиента, получившего всё записанное.
func (r *deliveryRig) lastStored(t *testing.T) protocol.MessageID {
	t.Helper()
	id, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор обязан читаться")
	return id
}

// received — тела, которые клиент увидит: докачка, затем живое из буфера
// соединения без тех копий, которые подписка уже отдала.
func received(sub *Subscription) []string {
	var out []string
	for _, m := range sub.Backlog {
		out = append(out, m.GetBody())
	}
	for {
		select {
		case m := <-sub.Conn.Out():
			if !sub.Seen(m) {
				out = append(out, m.GetBody())
			}
		default:
			return out
		}
	}
}

// Сообщение, записанное и разосланное, пока подписка читала историю, доходит
// до клиента. Выборка его уже не видит, а рассылка находит соединение в
// реестре — потому что оно встало туда раньше чтения.
func TestSubscriberGetsMessagePublishedWhileHistoryIsRead(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)
	cursor := r.lastStored(t)

	held, release := r.store.gateSince()
	t.Cleanup(release)
	done := r.subscribeAsync(t, cursor)
	<-held
	r.publish(t, `"B"`)
	release()
	got := <-done
	require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
	t.Cleanup(func() { r.core.Unsubscribe(got.sub.Conn) })

	assert.Equalf(t, []string{`"B"`}, received(got.sub),
		"B записан после выборки истории, но обязан дойти до клиента ровно один раз")
}

// Долгое чтение истории не переполняет буфер писателя: живые сообщения,
// пришедшие за это время, копятся в подписке и уходят клиенту следом за
// докачкой, в порядке mid, а соединение остаётся живым (ADR-0005, ADR-0039).
func TestSlowHistoryReadDoesNotOverflowWriterBuffer(t *testing.T) {
	st := &historyStore{}
	h := hub.New(hub.Options{Buffer: 4})
	r := &deliveryRig{core: newCore(t, Options{Store: st, Hub: h}), store: st, refs: deliveryRefs(t)}
	r.publish(t, `"seed"`)
	cursor := r.lastStored(t)

	held, release := r.store.gateSince()
	t.Cleanup(release)
	done := r.subscribeAsync(t, cursor)
	<-held
	var want []string
	for i := range 10 {
		body := `"m` + string(rune('0'+i)) + `"`
		r.publish(t, body)
		want = append(want, body)
	}
	release()
	got := <-done
	require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
	t.Cleanup(func() { r.core.Unsubscribe(got.sub.Conn) })

	assert.Equalf(t, hub.ReasonActive, got.sub.Conn.Reason(),
		"десять сообщений за время чтения истории при буфере в четыре не закрывают соединение")
	assert.Equalf(t, want, received(got.sub), "всё пришедшее за время чтения доходит по разу и по порядку")
	assertAscending(t, got.sub.Backlog)
}

// Сообщение, которое подписка увидела и в истории, и в живом потоке, клиент
// получает один раз: живая копия того, что ушло докачкой, отбрасывается — по
// точному множеству mid докачки. Так же отбрасывается живая копия сообщения
// курсора — оно у клиента уже есть.
func TestMessageInBacklogAndLiveStreamIsSeenOnce(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)
	cursor := r.lastStored(t)

	held, release := r.store.gateStored()
	t.Cleanup(release)
	doneB := r.publishAsync(t, `"B"`)
	<-held

	sub := r.subscribe(t, cursor, map[string]bool{})
	t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })
	require.Lenf(t, sub.Backlog, 1, "B уже в истории — докачка обязана его отдать")
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	r.publish(t, `"C"`)

	assert.Equalf(t, []string{`"B"`, `"C"`}, received(sub), "B — один раз, докачкой; C — живьём")
	assert.Truef(t, sub.Seen(&pb.OutgoingMessage{Id: cursor.Bytes()}),
		"живая копия сообщения курсора у клиента уже есть")
}

// Без курсора отбрасывать нечего: всё живое — новое.
func TestSubscriptionWithoutCursorSeesNothing(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)

	sub := r.subscribe(t, protocol.MessageID{}, map[string]bool{})
	t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

	assert.Falsef(t, sub.Seen(&pb.OutgoingMessage{Id: r.lastStored(t).Bytes()}),
		"без курсора и докачки ни одно живое сообщение не считается отданным")
}

// Отказ чтения истории снимает уже зарегистрированное соединение: клиент
// получает 4011 и переподключится, а в реестре не должно остаться соединения,
// которое никто не читает.
func TestFailedHistoryReadRemovesRegisteredConnection(t *testing.T) {
	store := newFakeStore()
	store.sinceErr = assert.AnError
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)})

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err), "нечитаемая история — 4011")
	assert.Zerof(t, h.Channels(), "отказавшая подписка обязана сняться с реестра")
}

func assertAscending(t *testing.T, msgs []*pb.OutgoingMessage) {
	t.Helper()
	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		require.NoErrorf(t, err, "mid обязан разбираться")
		assert.Truef(t, id.Compare(last) > 0, "докачка идёт по возрастанию mid: %s после %s", id, last)
		last = id
	}
}

// broadcastingStore — история, во время чтения которой расходятся живые
// сообщения: Since синхронно рассылает live через реестр, делает during и
// отдаёт out, не дожидаясь, соберёт ли подписка разосланное. Так выглядит
// запись, разосланная между чтениями двух ключей подписки: SQL-драйверы и
// Redis читают ключи без общей транзакции.
type broadcastingStore struct {
	*fakeStore
	hub    *hub.Hub
	tenant string
	refs   []channel.Ref
	live   []*pb.OutgoingMessage
	out    []*pb.OutgoingMessage
	during func()
}

func (s *broadcastingStore) Since(context.Context, string, []channel.Ref, protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	for _, m := range s.live {
		s.hub.Broadcast(s.tenant, s.refs, m)
	}
	if s.during != nil {
		s.during()
	}
	return s.out, nil
}

// numbered — сообщение с mid номер n от часов теста.
func numbered(t *testing.T, n uint64, body string) *pb.OutgoingMessage {
	t.Helper()
	id, err := protocol.NewMessageID(base, n)
	require.NoErrorf(t, err, "mid обязан собираться")
	return &pb.OutgoingMessage{Id: id.Bytes(), Body: body}
}

func backlogBodies(sub *Subscription) []string {
	out := make([]string, 0, len(sub.Backlog))
	for _, m := range sub.Backlog {
		out = append(out, m.GetBody())
	}
	return out
}

// Сообщение, разосланное во время чтения истории и в выборку не попавшее,
// обязано войти в докачку — и встать в ней по возрастанию mid. Long-polling с
// непустой докачкой отвечает только ею и снимает соединение: оставшееся в
// буфере пропало бы, а курсор клиента ушёл бы за него (m5 > m3). Сбор не
// должен зависеть от того, успела ли его горутина встать в ожидание, —
// пятьдесят прогонов ловят случайный выбор select почти наверняка.
func TestMessageBroadcastDuringHistoryReadJoinsBacklog(t *testing.T) {
	for i := range 50 {
		h := hub.New(hub.Options{})
		store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t),
			live: []*pb.OutgoingMessage{numbered(t, 3, "m3")}, out: []*pb.OutgoingMessage{numbered(t, 5, "m5")}}
		core := newCore(t, Options{Store: store, Hub: h})

		sub, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)})
		require.NoErrorf(t, err, "прогон %d: подписка с курсором обязана проходить", i)

		require.Equalf(t, []string{"m3", "m5"}, backlogBodies(sub),
			"прогон %d: m3, разосланное во время чтения, входит в докачку перед m5 из истории", i)
		core.Unsubscribe(sub.Conn)
	}
}

// Список живых за время чтения ограничен (ADR-0039); упёршись в предел,
// подписка не может ручаться, что докачка без пропусков, — и отказывает
// кодом 4011, а клиент повторит запрос с тем же курсором.
func TestCatchUpBeyondLiveLimitFailsWithLastMessages(t *testing.T) {
	h := hub.New(hub.Options{Buffer: 2000})
	live := make([]*pb.OutgoingMessage, 0, 1001)
	for i := range 1001 {
		live = append(live, numbered(t, uint64(10+i), "живое"))
	}
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t), live: live}
	core := newCore(t, Options{Store: store, Hub: h})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)})

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err),
		"тысяча одно живое сообщение за время чтения истории — отказ 4011, а не докачка с возможной дырой")
	assert.Zerof(t, h.Channels(), "отказавшая подписка обязана сняться с реестра")
}

// Соединение, закрытое переполнением буфера во время чтения истории, могло
// потерять разосланное — докачка без него дырявая, и подписка отказывает
// кодом 4011 (ADR-0005, ADR-0039).
func TestCatchUpWithOverflowedConnectionFailsWithLastMessages(t *testing.T) {
	h := hub.New(hub.Options{Buffer: 1})
	live := make([]*pb.OutgoingMessage, 0, 1002)
	for i := range 1002 {
		live = append(live, numbered(t, uint64(10+i), "живое"))
	}
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t), live: live}
	core := newCore(t, Options{Store: store, Hub: h})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)})

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err),
		"переполнение буфера во время чтения истории — отказ 4011")
}

// Соединение, вытесненное лимитом канала, пока подписка читала историю,
// получает 4029, как и вытесненное после подписки (FR-35): отдавать докачку
// снятому соединению нельзя — то, что разослано после вытеснения, до неё не
// дошло.
func TestCatchUpOfEvictedConnectionFailsWithTooManyConnections(t *testing.T) {
	tight := testLimits()
	tight.MaxConnPerChannel = 1
	tn := tenantWithLimits(t, tight)
	pair := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}
	h := hub.New(hub.Options{})
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: tn.ID, refs: pair}
	store.during = func() { h.Add(tn.ID, pair, 1) }
	core := newCore(t, Options{Store: store, Hub: h})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: pair, Cursor: cursor(t)})

	assert.Equalf(t, protocol.CodeTooManyConnections, codeOf(t, err),
		"вытесненная во время чтения истории подписка получает 4029")
}

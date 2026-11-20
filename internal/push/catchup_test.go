package push

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/hub"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// I2 (ADR-0039): подписка встаёт в реестр раньше, чем читает историю
// (см. Subscribe).

// subscribeAsync — подписка с курсором в своей горутине: чтение истории стоит
// на задвижке, и тест не должен стоять вместе с ним. Запрос собирается в
// горутине теста: require из чужой горутины тест не останавливает.
func (r *deliveryRig) subscribeAsync(t *testing.T, cursor protocol.MessageID) <-chan subscribed {
	t.Helper()
	req := SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: &cursor}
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
	for got := sub.Conn.Take(); got != nil; got = sub.Conn.Take() {
		if m := got.Message; !sub.Seen(m) {
			out = append(out, m.GetBody())
		}
	}
	return out
}

// Сообщение, записанное и разосланное, пока подписка читала историю, доходит
// до клиента. Выборка его уже не видит, а рассылка находит соединение в
// реестре, потому что оно встало туда до чтения (I2).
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
//
// Сборщик — горутина, и его отставание, как и писателя транспорта, ограничено
// буфером соединения: без сборщика буфер в четыре сообщения переполняется на
// пятом при любом планировании. Поэтому публикации идут очередями по размеру
// буфера, и между очередями synctest.Wait дожидается, пока все горутины пузыря
// встанут: сборщик к этому времени забрал разосланное и снова ждёт. Без этого
// тест зависел бы от планировщика: издатель и конвейер передают друг другу
// процессор через runnext, и сборщик может не получить его пять рассылок
// подряд.
func TestSlowHistoryReadDoesNotOverflowWriterBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const buffer = 4
		st := &historyStore{}
		h := hub.New(hub.Options{BufferBytes: buffer * protocol.NewOutgoing(&pb.OutgoingMessage{Body: `"m0"`}).Size()})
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
			if len(want)%buffer == 0 {
				synctest.Wait()
			}
		}
		release()
		got := <-done
		require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
		t.Cleanup(func() { r.core.Unsubscribe(got.sub.Conn) })

		assert.Equalf(t, hub.ReasonActive, got.sub.Conn.Reason(),
			"десять сообщений за время чтения истории при буфере в четыре не закрывают соединение")
		assert.Equalf(t, want, received(got.sub), "всё пришедшее за время чтения доходит по разу и по порядку")
		assertAscending(t, got.sub.Backlog)
	})
}

// Сообщение, которое подписка увидела и в истории, и в живом потоке, клиент
// получает один раз: живая копия того, что ушло докачкой, отбрасывается по
// точному множеству mid докачки. Живая копия сообщения курсора отбрасывается
// так же: оно у клиента уже есть. Подписка встаёт в реестр до начала партии B
// и читает историю, когда B уже в ней, но ещё не разослан; ответа подписки
// нет, пока партию B не разошлют (settle, ADR-0040), и живая копия B приходит
// ей во время сбора.
func TestMessageInBacklogAndLiveStreamIsSeenOnce(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)
	cursor := r.lastStored(t)

	readHeld, releaseRead := r.store.gateRead()
	t.Cleanup(releaseRead)
	pending := r.subscribeAsync(t, cursor)
	<-readHeld
	held, release := r.store.gateStored()
	t.Cleanup(release)
	doneB := r.publishAsync(t, `"B"`)
	<-held

	releaseRead()
	release()
	sub := r.await(t, pending, map[string]bool{})
	t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })
	require.Lenf(t, sub.Backlog, 1, "B уже в истории — докачка обязана отдать его один раз")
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

	sub := r.subscribe(t, nil, map[string]bool{})
	t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

	assert.Falsef(t, sub.Seen(&pb.OutgoingMessage{Id: r.lastStored(t).Bytes()}),
		"без курсора и докачки ни одно живое сообщение не считается отданным")
}

// Нулевой mid — курсор, а не отсутствие курсора: у оригинала любой mid,
// прошедший регулярку ^[0-9]{26}$, запрашивает историю после себя
// (connection.js:53-54), и двадцать шесть нулей запрашивают её с начала.
func TestZeroCursorReadsHistoryFromTheBeginning(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)
	r.publish(t, `"B"`)

	got := map[string]bool{}
	sub := r.subscribe(t, &protocol.MessageID{}, got)
	t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

	assert.Equalf(t, map[string]bool{`"A"`: true, `"B"`: true}, got, "нулевой курсор докачивает всю историю канала")
}

// Отказ чтения истории снимает уже зарегистрированное соединение: клиент
// получает 4011 и переподключится, а в реестре не должно остаться соединения,
// которое никто не читает.
func TestFailedHistoryReadRemovesRegisteredConnection(t *testing.T) {
	store := newFakeStore()
	store.sinceErr = assert.AnError
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Store: store, Hub: h})

	_, err := core.Subscribe(
		t.Context(),
		SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)},
	)

	assert.Equalf(t, protocol.CodeCouldNotGetLastMessages, codeOf(t, err), "нечитаемая история — 4011")
	assert.Zerof(t, h.Channels(), "отказавшая подписка обязана сняться с реестра")
}

func assertAscending(t *testing.T, msgs []*pb.OutgoingMessage) {
	t.Helper()
	var last protocol.MessageID
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		require.NoErrorf(t, err, "mid обязан разбираться")
		assert.Positivef(t, id.Compare(last), "докачка идёт по возрастанию mid: %s после %s", id, last)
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

func (s *broadcastingStore) Since(
	context.Context,
	string,
	[]channel.Ref,
	protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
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
// входит в докачку и встаёт в ней по возрастанию mid. Long-polling с непустой
// докачкой отвечает только ею и снимает соединение: оставшееся в буфере
// пропало бы, а курсор клиента ушёл бы за него (m5 > m3). Сбор не зависит от
// того, успела ли горутина сборщика встать в ожидание; сценарий повторяется
// пятьдесят раз ради случайного выбора select.
func TestMessageBroadcastDuringHistoryReadJoinsBacklog(t *testing.T) {
	for i := range 50 {
		h := hub.New(hub.Options{})
		store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t),
			live: []*pb.OutgoingMessage{numbered(t, 3, "m3")}, out: []*pb.OutgoingMessage{numbered(t, 5, "m5")}}
		core := newCore(t, Options{Store: store, Hub: h})

		sub, err := core.Subscribe(
			t.Context(),
			SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)},
		)
		require.NoErrorf(t, err, "прогон %d: подписка с курсором обязана проходить", i)

		require.Equalf(t, []string{"m3", "m5"}, backlogBodies(sub),
			"прогон %d: m3, разосланное во время чтения, входит в докачку перед m5 из истории", i)
		core.Unsubscribe(sub.Conn)
	}
}

// liveRun — n живых сообщений с mid подряд, начиная с 10: так их и рассылает
// конвейер одного процесса (I1).
func liveRun(t *testing.T, n int) []*pb.OutgoingMessage {
	t.Helper()
	out := make([]*pb.OutgoingMessage, 0, n)
	for i := range n {
		out = append(out, numbered(t, uint64(10+i), fmt.Sprintf("m%d", 10+i)))
	}
	return out
}

func bodiesOf(msgs []*pb.OutgoingMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.GetBody())
	}
	return out
}

// Ровно catchUpLimit живых сообщений за время чтения истории собираются
// целиком, без обрезки и без следа в метриках (ADR-0039).
func TestCatchUpOfExactlyLimitLiveMessagesIsWhole(t *testing.T) {
	h := hub.New(hub.Options{})
	live := liveRun(t, 1000)
	store := &broadcastingStore{
		fakeStore: newFakeStore(),
		hub:       h,
		tenant:    testTenant(t).ID,
		refs:      deliveryRefs(t),
		live:      live,
	}
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})

	sub, err := core.Subscribe(
		t.Context(),
		SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)},
	)
	require.NoErrorf(t, err, "тысяча живых за время чтения истории — обычная подписка")

	assertSameSequence(t, bodiesOf(live), backlogBodies(sub), "ровно на пределе докачка собрана целиком")
	assert.Emptyf(t, spy.truncations(), "ровно на пределе обрезки нет")
}

// Сверх catchUpLimit подписка не отказывает: докачка обрезается по
// собранному префиксу (trim, ADR-0039). Живое приходит в порядке mid (I1), и
// собранное — полный префикс до X, наибольшего собранного mid. История с mid
// больше X из ответа уходит, клиент получит её следующим запросом по курсору
// X; несобранное живое остаётся в буфере соединения. Обрезка видна: warn и
// счётчик.
func TestCatchUpBeyondLimitIsTrimmedToCollectedPrefix(t *testing.T) {
	h := hub.New(hub.Options{})
	live := liveRun(t, 1001)
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t),
		live: live, out: []*pb.OutgoingMessage{numbered(t, 5000, "история после X")}}
	spy := &metricsSpy{}
	sink := &logSink{}
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy, Logger: sink.logger()})

	sub, err := core.Subscribe(
		t.Context(),
		SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)},
	)
	require.NoErrorf(t, err, "тысяча одно живое — не повод отказывать: ответить префиксом есть чем")
	t.Cleanup(func() { core.Unsubscribe(sub.Conn) })

	assertSameSequence(t, bodiesOf(live[:1000]), backlogBodies(sub),
		"докачка — собранный префикс до X; история с mid больше X придёт следующим запросом")
	require.Equalf(t, 1, sub.Conn.Queued(), "тысяча первое живое остаётся в буфере соединения")
	assert.Falsef(t, sub.Seen(sub.Conn.Take().Message), "оставшееся в буфере живое клиенту ещё не отдано")
	assert.Falsef(t, sub.Seen(numbered(t, 5000, "")),
		"история после X исключена из отданного: её живая копия не будет отброшена как повтор")
	assert.Equalf(t, []string{CatchUpLimit}, spy.truncations(), "обрезка по пределу считается")
	assert.Containsf(t, sink.String(), "докачка обрезана", "обрезка оставляет запись в журнале")
}

// Соединение, снятое переполнением буфера во время чтения истории, даёт тот
// же префикс (trim): всё, что попало в буфер до переполнения, собрано, а
// потерянное переполнением имеет mid больше собранного (ADR-0005).
func TestCatchUpWithOverflowedConnectionIsTrimmedToCollectedPrefix(t *testing.T) {
	h := hub.New(hub.Options{BufferBytes: 300})
	live := liveRun(t, 1002)
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: testTenant(t).ID, refs: deliveryRefs(t),
		live: live, out: []*pb.OutgoingMessage{numbered(t, 5000, "история после X")}}
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})

	sub, err := core.Subscribe(
		t.Context(),
		SubscribeRequest{Tenant: testTenant(t), Refs: deliveryRefs(t), Cursor: cursor(t)},
	)
	require.NoErrorf(t, err, "переполнение во время чтения истории — не повод отказывать")

	got := backlogBodies(sub)
	require.NotEmptyf(t, got, "в буфер до переполнения попало хоть одно сообщение")
	assertSameSequence(t, bodiesOf(live[:len(got)]), got, "докачка — непрерывный префикс живого, без истории после X")
	assert.Equalf(t, hub.ReasonOverflow, sub.Conn.Reason(), "соединение снято переполнением")
	assert.Equalf(t, []string{CatchUpOverflow}, spy.truncations(), "обрезка по переполнению считается")
}

// Соединение, вытесненное лимитом канала, пока подписка читала историю,
// получает 4029, как и вытесненное после подписки (FR-35). Докачка снятому
// соединению не отдаётся: разосланное после вытеснения до него не дошло.
func TestCatchUpOfEvictedConnectionFailsWithTooManyConnections(t *testing.T) {
	tight := testLimits()
	tight.MaxConnPerChannel = 1
	tn := tenantWithLimits(t, tight)
	pair := []channel.Ref{{Private: mustID(t, chanPrivate), Public: mustID(t, chanPublic), HasPublic: true}}
	h := hub.New(hub.Options{})
	store := &broadcastingStore{fakeStore: newFakeStore(), hub: h, tenant: tn.ID, refs: pair}
	store.during = func() { h.Add(tn.ID, pair, 1) }
	spy := &metricsSpy{}
	core := newCore(t, Options{Store: store, Hub: h, Metrics: spy})

	_, err := core.Subscribe(t.Context(), SubscribeRequest{Tenant: tn, Refs: pair, Cursor: cursor(t)})

	assert.Equalf(t, protocol.CodeTooManyConnections, codeOf(t, err),
		"вытесненная во время чтения истории подписка получает 4029")
	assert.Equalf(t, []string{CatchUpEvicted}, spy.truncations(), "отказ вытесненной подписке считается")
}

// Соединение, снятое восстановлением шины, пока подписка читала историю,
// докачки не получает: ни выборки, ни живого, собранного из его очереди
// (hub.ReasonResync, ADR-0044). Клиент переподключится со своим курсором, и
// отданным считается только курсор. Пустую докачку считает счётчик обрезок,
// а своей записи журнала у неё нет: о снятии пишет восстановление шины.
func TestCatchUpOfResyncedConnectionGivesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		gate func(*historyStore) (<-chan struct{}, func())
	}{
		// B разослан после выборки и собран из очереди соединения.
		{"B после выборки", (*historyStore).gateSince},
		// B прочитан выборкой и собран из очереди. Выборка снятому
		// соединению не отдаётся: в ней бывает конец партии, начало которой
		// лежит только в собранном (ADR-0044).
		{"B в выборке", (*historyStore).gateRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &historyStore{}
			spy := &metricsSpy{}
			sink := &logSink{}
			r := &deliveryRig{
				core:  newCore(t, Options{Store: st, Metrics: spy, Logger: sink.logger()}),
				store: st,
				refs:  deliveryRefs(t),
			}
			r.publish(t, `"A"`)
			cursor := r.lastStored(t)

			held, release := tc.gate(st)
			t.Cleanup(release)
			done := r.subscribeAsync(t, cursor)
			<-held
			r.publish(t, `"B"`)
			require.Equalf(t, 1, r.core.Hub().Resync(),
				"подписка, читающая историю, обязана сняться восстановлением шины")
			release()
			got := <-done
			require.NoErrorf(t, got.err,
				"снятая восстановлением шины подписка не отказывает: клиент получит свой курсор")
			t.Cleanup(func() { r.core.Unsubscribe(got.sub.Conn) })

			assert.Emptyf(t, backlogBodies(got.sub),
				"соединение снято восстановлением шины — B в докачку не идёт ни из выборки, ни из собранного")
			assert.Equalf(t, []string{CatchUpResync}, spy.truncations(), "пустая докачка снятой подписке считается")
			assert.Truef(t, got.sub.Seen(&pb.OutgoingMessage{Id: cursor.Bytes()}),
				"сообщение курсора у клиента уже есть")
			assert.NotContainsf(t, sink.String(), "докачка обрезана",
				"у снятой восстановлением шины подписки своей записи нет")
		})
	}
}

// Обрезка на настоящем конвейере: за время чтения истории проходит 1005
// публикаций, выборка видит их все (читает после задвижки), сбор упирается в
// catchUpLimit. Докачка — ровно catchUpLimit сообщений, а докачка вместе с
// несобранным из буфера соединения (без отданного) даёт каждое сообщение по
// разу и по порядку, как их увидит WebSocket. Без потерь это держится на I1:
// всё несобранное лежит в буфере и больше X.
func TestTrimmedCatchUpOnRealLineDeliversEverythingOnce(t *testing.T) {
	st := &historyStore{}
	spy := &metricsSpy{}
	h := hub.New(hub.Options{})
	r := &deliveryRig{core: newCore(t, Options{Store: st, Hub: h, Metrics: spy}), store: st, refs: deliveryRefs(t)}
	r.publish(t, `"seed"`)
	cursor := r.lastStored(t)

	held, release := st.gateRead()
	t.Cleanup(release)
	done := r.subscribeAsync(t, cursor)
	<-held
	want := make([]string, 0, 1005)
	for i := range 1005 {
		body := fmt.Sprintf(`"m%04d"`, i)
		r.publish(t, body)
		want = append(want, body)
	}
	release()
	got := <-done
	require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
	t.Cleanup(func() { r.core.Unsubscribe(got.sub.Conn) })

	require.Lenf(t, got.sub.Backlog, 1000, "докачка — ровно предел: тысяча собранных, выборка после X обрезана")
	assertSameSequence(t, want, received(got.sub),
		"докачка и оставшееся в буфере — все тысяча пять сообщений, по разу и по порядку")
	assert.Equalf(t, []string{CatchUpLimit}, spy.truncations(), "обрезка по пределу считается")
}

// Подписка, ушедшая, пока ждала партию конвейера (settle, ADR-0040),
// отказывает кодом 4011, как чтение истории, которое ждёт за ней: уход
// клиента или остановка процесса не сбой сервера. В реестре такой подписки
// нет.
func TestSubscriptionLeavingWhileWaitingForPartitionIsCode4011(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"A"`)
	cursor := r.lastStored(t)

	held, release := r.store.gateCommit()
	t.Cleanup(release)
	doneB := r.publishAsync(t, `"B"`)
	<-held

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := r.core.Subscribe(ctx, SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: &cursor})

	require.ErrorIsf(t, err, ErrLastMessages, "ушедшая во время ожидания партии подписка — код 4011: %v", err)
	code, ok := protocol.CodeOf(err)
	assert.Truef(t, ok && code == protocol.CodeCouldNotGetLastMessages, "код отказа — 4011, получено %d (%t)", code, ok)
	assert.Zerof(t, r.core.Hub().Channels(), "подписка, не дождавшаяся партии, в реестр не встаёт")
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
}

// assertSameSequence сравнивает длинные последовательности тел: длину и первое
// расхождение с соседями. Целиком тысяча строк в сообщении assert.Equal
// утопила бы единственное отличие.
func assertSameSequence(t *testing.T, want, got []string, what string) {
	t.Helper()
	for i := range min(len(want), len(got)) {
		if want[i] != got[i] {
			lo, hi := max(0, i-2), min(len(want), len(got), i+3)
			t.Errorf(
				"%s: первое расхождение на позиции %d из %d: ожидалось %q, получено %q (окрестность: ожидалось %v, получено %v)",
				what,
				i,
				len(want),
				want[i],
				got[i],
				want[lo:hi],
				got[lo:hi],
			)
			return
		}
	}
	if len(want) != len(got) {
		t.Errorf("%s: длина %d вместо %d; первые лишние или недостающие: %v",
			what, len(got), len(want), func() []string {
				if len(got) > len(want) {
					return got[len(want):min(len(got), len(want)+3)]
				}
				return want[len(got):min(len(want), len(got)+3)]
			}())
	}
}

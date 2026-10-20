package push

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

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

// drainingStore — история, чтение которой возвращается только после того, как
// живые сообщения соединения собраны подпиской: выборка отдаёт заданное.
type drainingStore struct {
	*fakeStore
	conn *hub.Conn
	out  []*pb.OutgoingMessage
}

func (s *drainingStore) Since(context.Context, string, []channel.Ref, protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	deadline := time.Now().Add(2 * time.Second)
	for len(s.conn.Out()) > 0 {
		if time.Now().After(deadline) {
			return nil, errors.New("живые сообщения за время чтения истории никто не собрал")
		}
		runtime.Gosched()
	}
	return s.out, nil
}

// Выборка истории обрезается пределами докачки (FR-30), и живое сообщение,
// пришедшее за время чтения, бывает меньше последнего в ней. Клиент берёт
// курсором mid последнего события ответа, поэтому докачка с живыми
// сообщениями обязана идти по возрастанию mid: иначе курсор откатился бы, и
// следующий запрос повторил бы отданное.
func TestCatchUpOrdersLiveMessagesAmongHistory(t *testing.T) {
	h := hub.New(hub.Options{})
	refs := deliveryRefs(t)
	conn := h.Add(testTenant(t).ID, refs, 0)
	mid := func(n uint64) []byte {
		id, err := protocol.NewMessageID(base, n)
		require.NoErrorf(t, err, "mid обязан собираться")
		return id.Bytes()
	}
	store := &drainingStore{fakeStore: newFakeStore(), conn: conn, out: []*pb.OutgoingMessage{{Id: mid(5), Body: "m5"}}}
	core := newCore(t, Options{Store: store, Hub: h})
	h.Broadcast(testTenant(t).ID, refs, &pb.OutgoingMessage{Id: mid(3), Body: "m3"})

	sub := &Subscription{Conn: conn}
	require.NoErrorf(t, core.catchUp(t.Context(), testTenant(t).ID, refs, cursor(t), sub), "докачка обязана собираться")

	assert.Equalf(t, []string{"m3", "m5"}, received(sub), "живое m3 встаёт перед m5 из истории")
}

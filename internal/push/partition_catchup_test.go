package push

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// Партия конвейера видна в истории раньше, чем разослана (ADR-0040), и видна
// выборке подписки не обязательно целиком: sqlite и sqldb читают ключи
// подписки отдельными запросами, без общего снимка. Сообщение партии, которое
// выборка не увидела, приходит соединению рассылкой — и обязано попасть в
// докачку, а не в буфер соединения после ответа: long-polling отвечает
// докачкой и снимает соединение, а курсор клиента уходит за потерянное
// (финальная проверка, Ф-К1, docs/plans/02-audit.md). Подписка поэтому
// дожидается партии, исполняемой в момент возврата выборки, и только тогда
// перестаёт собирать живое.
//
// Тесты идут в пузыре synctest: synctest.Wait дожидается, пока подписка
// продвинется настолько, насколько может без рассылки партии, — и лишь потом
// партию отпускают. Без этого «подписка ответила раньше рассылки» зависело бы
// от планировщика.

// perKeyStore — historyStore, читающий ключи подписки по одному, как sqlite и
// sqldb, с задвижкой между первым и вторым ключом.
type perKeyStore struct {
	*historyStore

	mu      sync.Mutex
	hold    chan struct{}
	entered chan struct{}
}

// gateBetweenKeys задерживает следующее чтение истории после первого ключа
// подписки: всё, что зафиксируется за время задержки, видно в остальных
// ключах и не видно в первом.
func (s *perKeyStore) gateBetweenKeys() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.hold, s.entered = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *perKeyStore) Since(
	_ context.Context,
	_ string,
	refs []channel.Ref,
	cursor protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	s.mu.Lock()
	hold, entered := s.hold, s.entered
	s.hold, s.entered = nil, nil
	s.mu.Unlock()
	var out []*pb.OutgoingMessage
	for i, r := range refs {
		if i == 1 && hold != nil {
			close(entered)
			<-hold
		}
		out = append(out, s.sinceInHistory([]channel.Ref{r}, cursor)...)
	}
	slices.SortFunc(out, func(a, b *pb.OutgoingMessage) int { return bytes.Compare(a.GetId(), b.GetId()) })
	return out, nil
}

// partitionRig — ядро на истории, читающей ключи по одному, и подписка на два
// канала A и B, как у pull.js с личным и общим каналом пользователя.
type partitionRig struct {
	core  *Core
	store *perKeyStore
	refs  []channel.Ref
}

func newPartitionRig(t *testing.T) *partitionRig {
	t.Helper()
	st := &perKeyStore{historyStore: &historyStore{}}
	return &partitionRig{core: newCore(t, Options{Store: st}), store: st,
		refs: []channel.Ref{ref(t, chanPrivate), ref(t, chanOther)}}
}

// seed публикует опорное сообщение и возвращает курсор клиента, получившего
// его.
func (r *partitionRig) seed(t *testing.T) protocol.MessageID {
	t.Helper()
	_, err := r.core.Publish(context.Background(), PublishRequest{Tenant: testTenant(t), Trust: Trusted,
		Batch: batch(incoming(message(`"seed"`, 3600, privateReceiver(t, chanPrivate))))})
	require.NoErrorf(t, err, "опорная публикация обязана приниматься")
	cursor, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор обязан читаться")
	return cursor
}

// subscribeAsync — подписка с курсором в своей горутине.
func (r *partitionRig) subscribeAsync(t *testing.T, cursor protocol.MessageID) <-chan subscribed {
	t.Helper()
	req := SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: &cursor}
	done := make(chan subscribed, 1)
	go func() {
		sub, err := r.core.Subscribe(context.Background(), req)
		done <- subscribed{sub: sub, err: err}
	}()
	return done
}

// publishAsync — батч издателя в своей горутине: конвейер стоит на задвижке
// хранилища, и тест не должен стоять вместе с ним.
func (r *partitionRig) publishAsync(t *testing.T, msgs ...*pb.IncomingMessage) <-chan error {
	t.Helper()
	req := PublishRequest{Tenant: testTenant(t), Trust: Trusted, Batch: batch(incoming(msgs...))}
	done := make(chan error, 1)
	go func() {
		_, err := r.core.Publish(context.Background(), req)
		done <- err
	}()
	return done
}

// crossKeyPartition — подписка прочитала ключ A, затем партия [m → A, n → B]
// легла в историю, затем подписка прочитала ключ B: выборка видит n и не
// видит m. Рассылку партии отпускают, когда подписка продвинулась настолько,
// насколько может без неё.
func (r *partitionRig) crossKeyPartition(t *testing.T) *Subscription {
	t.Helper()
	cursor := r.seed(t)

	between, releaseKeys := r.store.gateBetweenKeys()
	t.Cleanup(releaseKeys)
	done := r.subscribeAsync(t, cursor)
	<-between

	stored, releaseStored := r.store.gateStored()
	t.Cleanup(releaseStored)
	pub := r.publishAsync(t,
		message(`"m"`, 3600, privateReceiver(t, chanPrivate)),
		message(`"n"`, 3600, privateReceiver(t, chanOther)))
	<-stored
	releaseKeys()

	synctest.Wait()
	releaseStored()
	got := <-done
	require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
	require.NoErrorf(t, <-pub, "публикация партии обязана приниматься")
	return got.sub
}

// longPoll — что получит клиент long-polling: непустая докачка уходит ответом
// целиком и соединение снимается (handler_sub.go), следующий опрос — с
// курсором последнего события ответа и читает историю после него.
func (r *partitionRig) longPoll(t *testing.T, sub *Subscription) (bodies []string, next protocol.MessageID) {
	t.Helper()
	r.core.Unsubscribe(sub.Conn)
	require.NotEmptyf(t, sub.Backlog, "в истории после курсора есть сообщения — ответ обязан быть докачкой")
	bodies = bodiesOf(sub.Backlog)
	next, err := protocol.MessageIDFromBytes(sub.Backlog[len(sub.Backlog)-1].GetId())
	require.NoErrorf(t, err, "mid последнего события обязан разбираться")
	return append(bodies, bodiesOf(r.store.sinceInHistory(r.refs, next))...), next
}

// Ф-К1, межключевой вариант: m легло в историю раньше, чем выборка дочитала
// ключ B, и разослано позже, чем она вернулась. На коде до исправления ответ
// long-polling — [n], курсор клиента — mid n > mid m, и m не придёт никогда.
func TestLongPollGetsPartitionSeenAcrossKeysWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newPartitionRig(t)
		sub := r.crossKeyPartition(t)

		bodies, next := r.longPoll(t, sub)
		assert.Equalf(t, []string{`"m"`, `"n"`}, bodies,
			"m записано в историю, но клиент long-polling получил %v и курсор %s: m не придёт ему никогда", bodies, next)
	})
}

// Ф-К1, тот же механизм у WebSocket — не потеря, а инверсия: докачка [n]
// уходит первым кадром, живое m — следом из буфера соединения, и курсор
// сессии pull.js откатывается с n на m. Клиент видит то, что увидит писатель
// WebSocket: докачку, затем живое без уже отданного (ws_writer.go).
func TestWebSocketCursorGetsPartitionSeenAcrossKeysInMidOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newPartitionRig(t)
		sub := r.crossKeyPartition(t)
		t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

		assert.Equalf(t, []string{`"m"`, `"n"`}, received(sub),
			"WebSocket обязан получить партию по возрастанию mid: m (mid меньше) — раньше n из докачки")
	})
}

// Ф-К1 на одном канале и любом драйвере: партия [e (expiry 0), s] видна в
// истории своим s раньше, чем разослано e. Выборка отдаёт [s], а e — живое,
// разосланное соединению, уже стоявшему в реестре, — на коде до исправления
// приходит в буфер после ответа long-polling и выбрасывается вместе с
// соединением: в истории e нет, и не придёт оно никогда.
func TestLongPollGetsEphemeralMessageOfPartitionSeenInHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDeliveryRig(t)
		r.publish(t, `"seed"`)
		cursor := r.lastStored(t)

		read, releaseRead := r.store.gateRead()
		t.Cleanup(releaseRead)
		done := r.subscribeAsync(t, cursor)
		<-read

		stored, releaseStored := r.store.gateStored()
		t.Cleanup(releaseStored)
		pub := make(chan error, 1)
		req := PublishRequest{Tenant: testTenant(t), Trust: Trusted, Batch: batch(incoming(
			message(`"e"`, 0, privateReceiver(t, chanPrivate)),
			message(`"s"`, 3600, privateReceiver(t, chanPrivate))))}
		go func() { pub <- r.send(req) }()
		<-stored
		releaseRead()

		synctest.Wait()
		releaseStored()
		got := <-done
		require.NoErrorf(t, got.err, "подписка с курсором обязана проходить")
		require.NoErrorf(t, <-pub, "публикация партии обязана приниматься")
		r.core.Unsubscribe(got.sub.Conn)

		assert.Equalf(t, []string{`"e"`, `"s"`}, bodiesOf(got.sub.Backlog),
			"e разослано соединению, стоявшему в реестре, и обязано войти в ответ long-polling перед s")
	})
}

// Подписка, ушедшая, пока ждала партию, видимую в своей выборке, — обычный
// уход клиента или остановка процесса: тот же код 4011, что у ожидания партии
// перед регистрацией, и соединения, вставшего в реестр до чтения истории, в
// нём не остаётся.
func TestSubscriptionLeavingWhileWaitingForPartitionSeenInHistoryIsCode4011(t *testing.T) {
	r := newDeliveryRig(t)
	r.publish(t, `"seed"`)
	cursor := r.lastStored(t)

	read, releaseRead := r.store.gateRead()
	t.Cleanup(releaseRead)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan subscribed, 1)
	req := SubscribeRequest{Tenant: testTenant(t), Refs: r.refs, Cursor: &cursor}
	go func() {
		sub, err := r.core.Subscribe(ctx, req)
		done <- subscribed{sub: sub, err: err}
	}()
	<-read

	stored, releaseStored := r.store.gateStored()
	t.Cleanup(releaseStored)
	pub := r.publishAsync(t, `"B"`)
	<-stored
	cancel()
	releaseRead()
	got := <-done

	require.ErrorIsf(t, got.err, ErrLastMessages, "ушедшая во время ожидания партии подписка — код 4011: %v", got.err)
	code, ok := protocol.CodeOf(got.err)
	assert.Truef(t, ok && code == protocol.CodeCouldNotGetLastMessages, "код отказа — 4011, получено %d (%t)", code, ok)
	assert.Zerof(t, r.core.Hub().Channels(), "подписка, не дождавшаяся партии, снимается с реестра")
	releaseStored()
	require.NoErrorf(t, <-pub, "публикация B обязана приниматься")
}

// Последний mid каналов — курсор, который long-polling без курсора отдаёт по
// таймауту, — читается так же, как докачка: дожидаясь партии, видимой в
// чтении. К возврату LastID её сообщения уже в очереди соединения, стоящего в
// реестре, и опрос отдаёт их, а не курсор за ними (Ф-В7).
func TestLastIDWaitsForPartitionSeenInRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDeliveryRig(t)
		r.publish(t, `"seed"`)
		sub, err := r.core.Subscribe(context.Background(), SubscribeRequest{Tenant: testTenant(t), Refs: r.refs})
		require.NoErrorf(t, err, "подписка без курсора обязана проходить")
		t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

		stored, release := r.store.gateStored()
		t.Cleanup(release)
		pub := r.publishAsync(t, `"m"`)
		<-stored
		type read struct {
			id  protocol.MessageID
			err error
		}
		// Арендатор резолвится в горутине теста: require внутри testTenant
		// из чужой горутины тест не останавливает (FailNow).
		tn := testTenant(t)
		done := make(chan read, 1)
		go func() {
			id, err := r.core.LastID(context.Background(), tn, r.refs)
			done <- read{id, err}
		}()

		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("LastID вернул %s, не дождавшись партии с m: в очереди соединения %d", got.id, sub.Conn.Queued())
		default:
		}
		release()
		got := <-done
		require.NoErrorf(t, got.err, "чтение последнего mid обязано проходить")
		require.NoErrorf(t, <-pub, "публикация m обязана приниматься")
		assert.Equalf(t, []string{`"m"`}, received(sub),
			"к возврату LastID сообщение, видимое в нём (%s), уже в очереди соединения", got.id)
	})
}

// Чтение, не дождавшееся партии (клиент ушёл, процесс останавливается), — тем
// же кодом 4011, что у отказа чтения, но прочитанный mid возвращается вместе с
// отказом: на остановке транспорт отдаёт его, а не пустой курсор.
func TestLastIDLeavingWhileWaitingForPartitionIsCode4011(t *testing.T) {
	r := newDeliveryRig(t)
	stored, release := r.store.gateStored()
	t.Cleanup(release)
	pub := r.publishAsync(t, `"m"`)
	<-stored

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id, err := r.core.LastID(ctx, testTenant(t), r.refs)

	code, ok := protocol.CodeOf(err)
	assert.Truef(
		t,
		ok && code == protocol.CodeCouldNotGetLastMessages,
		"код отказа — 4011, получено %d (%t): %v",
		code,
		ok,
		err,
	)
	read, rerr := r.store.LastID(context.Background(), testTenant(t).ID, r.refs)
	require.NoError(t, rerr)
	assert.Equalf(t, read, id, "вместе с отказом ожидания возвращается прочитанный mid")
	release()
	require.NoErrorf(t, <-pub, "публикация m обязана приниматься")
}

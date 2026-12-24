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

// synctest.Wait устраняет зависимость порядка от планировщика.

type perKeyStore struct {
	*historyStore

	mu      sync.Mutex
	hold    chan struct{}
	entered chan struct{}
}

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

func (r *partitionRig) seed(t *testing.T) protocol.MessageID {
	t.Helper()
	_, err := r.core.Publish(context.Background(), PublishRequest{Tenant: testTenant(t), Trust: Trusted,
		Batch: batch(incoming(message(`"seed"`, 3600, privateReceiver(t, chanPrivate))))})
	require.NoErrorf(t, err, "опорная публикация обязана приниматься")
	cursor, err := r.core.LastID(context.Background(), testTenant(t), r.refs)
	require.NoErrorf(t, err, "курсор обязан читаться")
	return cursor
}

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

// Между чтением A и B партия записывает m в A и n в B.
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

func (r *partitionRig) longPoll(t *testing.T, sub *Subscription) (bodies []string, next protocol.MessageID) {
	t.Helper()
	r.core.Unsubscribe(sub.Conn)
	require.NotEmptyf(t, sub.Backlog, "в истории после курсора есть сообщения — ответ обязан быть докачкой")
	bodies = bodiesOf(sub.Backlog)
	next, err := protocol.MessageIDFromBytes(sub.Backlog[len(sub.Backlog)-1].GetId())
	require.NoErrorf(t, err, "mid последнего события обязан разбираться")
	return append(bodies, bodiesOf(r.store.sinceInHistory(r.refs, next))...), next
}

func TestLongPollGetsPartitionSeenAcrossKeysWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newPartitionRig(t)
		sub := r.crossKeyPartition(t)

		bodies, next := r.longPoll(t, sub)
		assert.Equalf(t, []string{`"m"`, `"n"`}, bodies,
			"m записано в историю, но клиент long-polling получил %v и курсор %s: m не придёт ему никогда", bodies, next)
	})
}

func TestWebSocketCursorGetsPartitionSeenAcrossKeysInMidOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newPartitionRig(t)
		sub := r.crossKeyPartition(t)
		t.Cleanup(func() { r.core.Unsubscribe(sub.Conn) })

		assert.Equalf(t, []string{`"m"`, `"n"`}, received(sub),
			"WebSocket обязан получить партию по возрастанию mid: m (mid меньше) — раньше n из докачки")
	})
}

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
		// testTenant вызывает require, поэтому вызываем его в горутине теста.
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

package transport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/memory"
	"bsetup-push/internal/backend/sqlite"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type hookStore struct {
	push.Store
	mu         sync.Mutex
	holdCommit chan struct{}
	commitHeld chan struct{}
	holdStored chan struct{}
	storedHeld chan struct{}
	holdSince  chan struct{}
	sinceHeld  chan struct{}
	holdRead   chan struct{}
	readHeld   chan struct{}
	committed  atomic.Int64

	lastRefs []channel.Ref
	lastRead chan struct{}
}

func (s *hookStore) watchLastID() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRead = make(chan struct{})
	return s.lastRead
}

// gateStored задерживает следующую фиксацию после записи, но до рассылки.
func (s *hookStore) gateStored() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdStored, s.storedHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateSince задерживает следующее чтение после выборки.
func (s *hookStore) gateSince() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdSince, s.sinceHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateRead задерживает следующее чтение до выборки.
func (s *hookStore) gateRead() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdRead, s.readHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *hookStore) Since(
	ctx context.Context,
	tenant string,
	rcpt []channel.Ref,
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
	msgs, err := s.Store.Since(ctx, tenant, rcpt, cursor)
	s.mu.Lock()
	hold, entered = s.holdSince, s.sinceHeld
	s.holdSince, s.sinceHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return msgs, err
}

func (s *hookStore) LastID(ctx context.Context, tenant string, rcpt []channel.Ref) (protocol.MessageID, error) {
	s.mu.Lock()
	s.lastRefs = slices.Clone(rcpt)
	s.mu.Unlock()
	id, err := s.Store.LastID(ctx, tenant, rcpt)
	s.mu.Lock()
	read := s.lastRead
	s.lastRead = nil
	s.mu.Unlock()
	if read != nil {
		close(read)
	}
	return id, err
}

func (s *hookStore) lastIDRefs() []channel.Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRefs
}

func newHookStore(l config.Limits) *hookStore {
	return &hookStore{Store: memory.NewStore(memory.StoreOptions{
		MessageTTL: l.MessageTTL.Duration(), ChannelTTL: l.ChannelTTL.Duration(),
	})}
}

// gateCommit задерживает следующую фиксацию до записи.
func (s *hookStore) gateCommit() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdCommit, s.commitHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *hookStore) Commit(ctx context.Context, tenant string, drafts []push.Draft) ([]protocol.MessageID, error) {
	s.mu.Lock()
	hold, entered := s.holdCommit, s.commitHeld
	s.holdCommit, s.commitHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	ids, err := s.Store.Commit(ctx, tenant, drafts)
	s.committed.Add(1)
	s.mu.Lock()
	hold, entered = s.holdStored, s.storedHeld
	s.holdStored, s.storedHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return ids, err
}

func (s *hookStore) waitCommitted(t *testing.T, before int64) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return s.committed.Load() > before }, 2*time.Second, time.Millisecond,
		"фиксация партии обязана состояться")
}

// publishAsync возвращает ошибку для проверки в горутине теста: require здесь нельзя.
func (h *harness) publishAsync(t *testing.T, hexChannel, body string) <-chan error {
	t.Helper()
	req := h.publishRequest(t, hexChannel, body)
	done := make(chan error, 1)
	go func() {
		_, err := h.core.Publish(context.Background(), req)
		done <- err
	}()
	return done
}

// Подписка ждёт удерживаемую партию; ожидание регистрации ограничено (ADR-0040).
func giveRegistration(registered func() bool) {
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
		if registered() {
			return
		}
		runtime.Gosched()
	}
}

func hookHarness(t *testing.T) (*harness, *hookStore) {
	t.Helper()
	var st *hookStore
	h := newFullHarness(t, func(o *tuning) {
		o.PollTimeout = 300 * time.Millisecond
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	return h, st
}

func TestLongPollGetsMessageWhoseWriteIsPending(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+seed.String())
	h.publishFast(t, chanPrivate, `"A"`)
	got := frames(t, <-done)
	require.NotEmptyf(t, got, "живое A обязано прийти")
	received := bodies(got)
	cursor := got[len(got)-1].MID

	held, release := st.gateCommit()
	t.Cleanup(release)
	before := st.committed.Load()
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	channels := h.core.Hub().Channels()
	target := subscribeTargetRaw(channelID(t, chanPrivate), "mid="+cursor.String())
	pending := make(chan *http.Response, 1)
	go func() { pending <- h.do(get(t, target)) }()
	done = pending
	giveRegistration(func() bool { return h.core.Hub().Channels() > channels })
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	st.waitCommitted(t, before)

	h.publishFast(t, chanPrivate, `"C"`)
	got = frames(t, <-done)
	require.NotEmptyf(t, got, "переподключившийся клиент обязан получить ответ с данными")
	received = append(received, bodies(got)...)
	cursor = got[len(got)-1].MID

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+cursor.String())))
	received = append(received, bodies(frames(t, resp))...)

	stored := h.catchUp(t, chanPrivate, seed)
	assert.Equalf(t, stored, received, "клиент обязан получить всё, что лежит в истории после его курсора")
}

// Таймер отпускает A: при упорядоченной доставке B не обгонит его (ADR-0039).
func TestLongPollGetsMessageWithSmallerMidBroadcastLater(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+seed.String())

	held, release := st.gateCommit()
	t.Cleanup(release)
	doneA := h.publishAsync(t, chanPrivate, `"A"`)
	<-held
	before := st.committed.Load()
	time.AfterFunc(100*time.Millisecond, release)
	h.publishFast(t, chanPrivate, `"B"`)

	got := frames(t, <-done)
	require.NotEmptyf(t, got, "хотя бы одно из A и B обязано прийти живьём")
	received := bodies(got)
	cursor := got[len(got)-1].MID

	require.NoErrorf(t, <-doneA, "публикация A обязана приниматься")
	st.waitCommitted(t, before+1)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+cursor.String())))
	received = append(received, bodies(frames(t, resp))...)

	stored := h.catchUp(t, chanPrivate, seed)
	assert.ElementsMatchf(t, stored, received, "клиент обязан получить и A, и B")
}

func TestWebSocketGetsMessageWhoseWriteIsPending(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateCommit()
	t.Cleanup(release)
	before := st.committed.Load()
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	giveRegistration(func() bool { return h.core.Hub().Channels() > 0 })
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	st.waitCommitted(t, before)

	h.publishFast(t, chanPrivate, `"C"`)
	var received []string
	for !slices.Contains(received, `"C"`) {
		_, data, err := read(t, c)
		require.NoErrorf(t, err, "живое C обязано дойти до WebSocket-клиента; получено: %v", received)
		fs, err := protocol.DecodeLegacy(string(data))
		require.NoErrorf(t, err, "кадр WebSocket обязан быть легаси-потоком")
		received = append(received, bodies(fs)...)
	}

	stored := h.catchUp(t, chanPrivate, seed)
	assert.Equalf(t, stored, received, "WebSocket-клиент обязан получить B — докачкой или живьём")
}

// Проверка стохастическая: окно гонки возникает не в каждом раунде.
func TestLongPollLosesNothingUnderConcurrentPublishers(t *testing.T) {
	for _, storeName := range []string{"memory", "sqlite"} {
		t.Run(storeName, func(t *testing.T) {
			h := newFullHarness(t, func(o *tuning) {
				o.PollTimeout = 50 * time.Millisecond
				if storeName == "sqlite" {
					st, err := sqlite.NewStore(t.Context(), filepath.Join(t.TempDir(), "push.db"), sqlite.Options{
						MessageTTL: o.Limits.MessageTTL.Duration(), ChannelTTL: o.Limits.ChannelTTL.Duration(),
					})
					require.NoErrorf(t, err, "хранилище sqlite обязано открываться")
					t.Cleanup(func() { _ = st.Close() })
					o.Store = st
				}
				o.Core = newCore(o)
			})

			const rounds, publishers, perPublisher = 10, 4, 20
			var lost []string
			for r := range rounds {
				lost = append(lost, longPollRound(t, h, fmt.Sprintf("dd%030d", r), publishers, perPublisher)...)
			}
			assert.Emptyf(t, lost, "клиент long-polling потерял %d из %d сохранённых сообщений, первые: %v",
				len(lost), rounds*publishers*perPublisher, lost[:min(len(lost), 10)])
		})
	}
}

func longPollRound(t *testing.T, h *harness, hexCh string, publishers, perPublisher int) []string {
	t.Helper()
	cursor := h.publish(t, hexCh, `"seed"`, 3600).String()

	received := map[string]int{}
	stop := make(chan struct{})
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		idle := 0
		for {
			resp := h.do(get(t, subscribeTarget(t, hexCh, "mid="+cursor)))
			if resp.StatusCode == http.StatusOK {
				// body вызывает require, который нельзя использовать из горутины опроса.
				raw, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					t.Errorf("тело ответа опроса не читается: %v", err)
					return
				}
				fs, err := protocol.DecodeLegacy(string(raw))
				if err != nil {
					t.Errorf("ответ опроса не разбирается: %v", err)
					return
				}
				for _, f := range fs {
					received[f.Text]++
				}
				if len(fs) > 0 {
					cursor = fs[len(fs)-1].MID.String()
				}
				idle = 0
				continue
			}
			_ = resp.Body.Close()
			select {
			case <-stop:
				idle++
				if idle >= 2 {
					return
				}
			default:
			}
		}
	}()

	var wg sync.WaitGroup
	for p := range publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perPublisher {
				req := post(t, publishTarget(hexCh), fmt.Sprintf(`"p%d-%d"`, p, i))
				req.Header.Set("Message-Expiry", "3600")
				_ = h.do(req).Body.Close()
				// Разный темп издателей повышает вероятность попадания в окна гонки.
				time.Sleep(time.Duration((p*7+i*3)%5) * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-clientDone

	var lost []string
	for p := range publishers {
		for i := range perPublisher {
			if b := fmt.Sprintf(`"p%d-%d"`, p, i); received[b] == 0 {
				lost = append(lost, b)
			}
		}
	}
	return lost
}

package transport

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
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

// Доставка без потерь глазами настоящих транспортов: клиент long-polling и
// WebSocket по правилам pull.js обязан получить всё, что легло в историю после
// его курсора (FR-14). Аудит перед 1.0.0 (docs/plans/02-audit.md, П4-01 и
// П4-02, блокер Б1) нашёл два окна, где сохранённое сообщение пропадает
// молча; тесты ниже утверждают правильное поведение и падают на коде до шага
// 20. Ядро-уровня близнецы этих случаев — internal/push/delivery_test.go.

// hookStore — memory.Store с задвижками: следующую выдачу mid можно задержать
// после выдачи, следующую запись — до записи.
type hookStore struct {
	push.Store
	mu         sync.Mutex
	holdNext   chan struct{}
	nextHeld   chan struct{}
	holdAppend chan struct{}
	appendHeld chan struct{}
	holdStored chan struct{}
	storedHeld chan struct{}
	holdSince  chan struct{}
	sinceHeld  chan struct{}
	appended   atomic.Int64

	// lastRefs — каналы последнего вызова LastID.
	lastRefs []channel.Ref
}

// gateStored задерживает следующую запись после того, как она легла в
// историю: докачка её видит, а рассылки ещё не было.
func (s *hookStore) gateStored() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdStored, s.storedHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

// gateSince задерживает следующее чтение истории после выборки.
func (s *hookStore) gateSince() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdSince, s.sinceHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *hookStore) Since(ctx context.Context, tenant string, rcpt []channel.Ref, cursor protocol.MessageID) ([]*pb.OutgoingMessage, error) {
	msgs, err := s.Store.Since(ctx, tenant, rcpt, cursor)
	s.mu.Lock()
	hold, entered := s.holdSince, s.sinceHeld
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
	return s.Store.LastID(ctx, tenant, rcpt)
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

func (s *hookStore) gateNextID() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdNext, s.nextHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *hookStore) gateAppend() (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hold, entered := make(chan struct{}), make(chan struct{})
	s.holdAppend, s.appendHeld = hold, entered
	return entered, sync.OnceFunc(func() { close(hold) })
}

func (s *hookStore) NextID(ctx context.Context, tenant string) (protocol.MessageID, error) {
	id, err := s.Store.NextID(ctx, tenant)
	s.mu.Lock()
	hold, entered := s.holdNext, s.nextHeld
	s.holdNext, s.nextHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return id, err
}

func (s *hookStore) Append(ctx context.Context, tenant string, msg *pb.OutgoingMessage, rcpt []channel.Ref) error {
	s.mu.Lock()
	hold, entered := s.holdAppend, s.appendHeld
	s.holdAppend, s.appendHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	err := s.Store.Append(ctx, tenant, msg, rcpt)
	s.appended.Add(1)
	s.mu.Lock()
	hold, entered = s.holdStored, s.storedHeld
	s.holdStored, s.storedHeld = nil, nil
	s.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	return err
}

// waitAppended дожидается записи, начатой после отметки before.
func (s *hookStore) waitAppended(t *testing.T, before int64) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return s.appended.Load() > before }, 2*time.Second, time.Millisecond,
		"отложенная запись в хранилище обязана состояться")
}

// publishAsync публикует в своей горутине: издатель может стоять на задвижке
// хранилища, и тест не должен стоять вместе с ним. Запрос собирается, а исход
// проверяется в горутине теста: require из чужой горутины тест не
// останавливает (FailNow обязан звать тот, кто его запустил).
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

// П4-01: клиент long-polling переподключается, пока запись B ещё не легла в
// историю. Рассылка B его не застала, докачка — тоже, а следующее живое C
// сдвигает курсор за B.
func TestLongPollGetsMessageWhoseWriteIsPending(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+seed.String())
	h.publishFast(t, chanPrivate, `"A"`)
	got := frames(t, <-done)
	require.NotEmptyf(t, got, "живое A обязано прийти")
	received := bodies(got)
	cursor := got[len(got)-1].MID

	held, release := st.gateAppend()
	t.Cleanup(release)
	before := st.appended.Load()
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	done = h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+cursor.String())
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	st.waitAppended(t, before)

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

// П4-02: два издателя, A получил mid₁ раньше B (mid₂), но разослан позже.
// Long-polling отвечает одним B, курсор становится mid₂, A пролетает мимо
// реестра, и докачка с mid₂ его уже не вернёт. Задвижка A снимается по
// таймеру: при упорядоченной доставке B не может обогнать A, и тест не должен
// ждать вечно ни в одном из двух устройств доставки.
func TestLongPollGetsMessageWithSmallerMidBroadcastLater(t *testing.T) {
	h, st := hookHarness(t)
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	done := h.subscriberRaw(t, channelID(t, chanPrivate), "mid="+seed.String())

	held, release := st.gateNextID()
	t.Cleanup(release)
	doneA := h.publishAsync(t, chanPrivate, `"A"`)
	<-held
	before := st.appended.Load()
	time.AfterFunc(100*time.Millisecond, release)
	h.publishFast(t, chanPrivate, `"B"`)

	got := frames(t, <-done)
	require.NotEmptyf(t, got, "хотя бы одно из A и B обязано прийти живьём")
	received := bodies(got)
	cursor := got[len(got)-1].MID

	require.NoErrorf(t, <-doneA, "публикация A обязана приниматься")
	st.waitAppended(t, before+1)

	resp := h.do(get(t, subscribeTarget(t, chanPrivate, "mid="+cursor.String())))
	received = append(received, bodies(frames(t, resp))...)

	stored := h.catchUp(t, chanPrivate, seed)
	assert.ElementsMatchf(t, stored, received, "клиент обязан получить и A, и B")
}

// П4-01 для WebSocket: подключение с курсором, пока запись B отложена.
// Подписчик читает до живого C: всё, что лежит в истории после курсора, к
// этому моменту обязано прийти — докачкой или живьём.
func TestWebSocketGetsMessageWhoseWriteIsPending(t *testing.T) {
	var st *hookStore
	h := newWSHarness(t, func(o *tuning) {
		st = newHookStore(o.Limits)
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)

	held, release := st.gateAppend()
	t.Cleanup(release)
	before := st.appended.Load()
	doneB := h.publishAsync(t, chanPrivate, `"B"`)
	<-held

	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	h.awaitSubscribed(t, 1)
	release()
	require.NoErrorf(t, <-doneB, "публикация B обязана приниматься")
	st.waitAppended(t, before)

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

// Сквозная проверка без задвижек: конкурентные издатели POST /pub/ (как
// PHP-воркеры) и клиент long-polling по правилу pull.js — курсор равен mid
// последнего события ответа. Стохастическая: окна П4-01 и П4-02 ловятся не в
// каждом раунде, поэтому раундов десять.
func TestLongPollLosesNothingUnderConcurrentPublishers(t *testing.T) {
	for _, storeName := range []string{"memory", "sqlite"} {
		t.Run(storeName, func(t *testing.T) {
			h := newFullHarness(t, func(o *tuning) {
				o.PollTimeout = 200 * time.Millisecond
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

// longPollRound — один раунд: опорное сообщение даёт курсор, издатели
// публикуют, клиент опрашивает, пока издатели не закончат и два опроса подряд
// не вернутся пустыми. Возвращает тела, которые до клиента не дошли.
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
				fs, err := protocol.DecodeLegacy(body(t, resp))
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
				// Разный темп издателей — как у воркеров PHP разной загрузки:
				// без него публикации шли бы пачками, и окна совпадали бы реже.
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

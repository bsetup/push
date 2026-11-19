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

// Доставка без потерь на настоящих транспортах: клиент long-polling и
// WebSocket по правилам pull.js получает всё, что легло в историю после его
// курсора (FR-14). Окна «запись отложена» и «разослан позже следующего», в
// которых сохранённое сообщение пропадало бы, закрывает конвейер арендатора:
// запись до рассылки и рассылка в порядке mid (ADR-0039). Близнецы этих
// случаев на уровне ядра — internal/push/delivery_test.go.

// hookStore — memory.Store с задвижками: следующий Commit можно задержать до
// записи партии в историю и после неё, следующее чтение Since — до выборки и
// после неё.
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

	// lastRefs — каналы последнего вызова LastID.
	lastRefs []channel.Ref
	// lastRead закрывается, когда следующий вызов LastID прочитал историю.
	lastRead chan struct{}
}

// watchLastID — сигнал, что следующий вызов LastID прочитал историю.
func (s *hookStore) watchLastID() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRead = make(chan struct{})
	return s.lastRead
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

// gateRead задерживает следующее чтение истории до выборки: всё, что
// зафиксируется за время задержки, в неё попадёт.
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

// gateCommit задерживает следующую фиксацию до того, как партия легла в
// историю.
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

// waitCommitted дожидается фиксации, начатой после отметки before.
func (s *hookStore) waitCommitted(t *testing.T, before int64) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return s.committed.Load() > before }, 2*time.Second, time.Millisecond,
		"фиксация партии обязана состояться")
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

// giveRegistration ждёт, пока подписка с курсором встанет в реестр, но
// ограниченное время. Подписка, не ждущая партии, встаёт сразу; подписка,
// ждущая партию, которую тест держит на задвижке, не встанет, пока партию не
// отпустят (ADR-0040), и ожидание кончается по сроку.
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

// Окно «запись отложена»: клиент long-polling переподключается, пока запись B
// ещё не легла в историю. Если рассылка B его не застаёт и докачка тоже,
// следующее живое C сдвигает курсор за B, и B теряется. Клиент получает всё,
// что лежит в истории после его курсора.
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

// Окно «разослан позже следующего»: два издателя, A получил mid₁ раньше B
// (mid₂), но рассылается позже. Если B обгоняет A, long-polling отвечает
// одним B, курсор становится mid₂, A пролетает мимо реестра, и докачка с mid₂
// его не вернёт. Клиент получает и A, и B. Задвижка A снимается по таймеру:
// при упорядоченной доставке (ADR-0039) B не может обогнать A, и тест не ждёт
// вечно.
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

// Окно «запись отложена» для WebSocket: подключение с курсором, пока запись B
// отложена. Подписчик читает до живого C, и всё, что лежит в истории после
// курсора, к этому моменту приходит докачкой или живьём.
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

// Сквозная проверка без задвижек на хранилищах memory и sqlite: конкурентные
// издатели POST /pub/ (как PHP-воркеры) и клиент long-polling по правилу
// pull.js, у которого курсор равен mid последнего события ответа. Проверка
// стохастическая: оба окна ловятся не в каждом раунде, поэтому раундов десять.
//
// Таймаут опроса PollTimeout — 50 мс: он нужен только хвосту раунда, двум
// пустым опросам после издателей, а пока издатели работают, опрос завершают
// живые сообщения. Больший таймаут только удлиняет ожидание пустых опросов.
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
				// Тело — без хелпера body: его require вне горутины теста
				// не останавливает тест.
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

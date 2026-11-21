package redis

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Цикл чтения шины на подставном источнике (source) — без сервера Redis.
// Ветки, которые на живом Redis видны только за тегом backends
// (bus_resume_test.go), проверяются и здесь: мутанты драйвера make mutate
// гоняет без тега.

// Позиция, пропавшая из потока при живой связи — ключ стёрт или вытеснен,
// поток обрезан за неё, — разрыв: Broken, затем Resync от нового якоря, и
// только потом живые конверты. Записи за пропавшей позицией не отдаются: их
// непрерывность не доказана (ADR-0080, п. 8).
func TestStreamLostPositionWithoutBreakIsResync(t *testing.T) {
	b := newOfflineBus(t, BusOptions{})
	lost, fresh := anchorAt("1-0"), anchorAt("3-0")
	behind := envelopeAt(t, "2-0", "host-a-1-a", "за пропавшей позицией")
	live := envelopeAt(t, "4-0", "host-a-1-a", "живой")
	src := &scripted{
		anchors: []position{positionOf(fresh)},
		pages: func(from string, _ int) []goredis.XMessage {
			switch from {
			case lost.ID:
				return []goredis.XMessage{behind}
			case fresh.ID:
				return []goredis.XMessage{fresh, live}
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := make(chan push.Envelope, streamBuffer)
	go b.run(ctx, src, positionOf(lost), nil, stream)

	assert.Truef(t, nextOf(t, stream).Broken, "пропавшая позиция — разрыв: первой идёт отметка Broken")
	env := nextOf(t, stream)
	assert.Truef(t, env.Resync, "непрерывность не доказана: за Broken идёт Resync, а не %+v", env)
	assert.Equalf(t, "живой", nextOf(t, stream).Message.GetBody(),
		"после Resync — записи за новым якорем; запись за пропавшей позицией не отдаётся")
}

// Пропущенное больше одной страницы дочитывается целиком: каждая следующая
// страница — от последней записи предыдущей. Пачка Resumed несёт всё по
// порядку, позиция — последняя запись.
func TestStreamResumeReadsEveryPage(t *testing.T) {
	b := newOfflineBus(t, BusOptions{})
	const total = 2*readCount + 50
	entries := []goredis.XMessage{anchorAt("1-0")}
	want := make([]string, 0, total)
	for i := 1; i <= total; i++ {
		entries = append(entries, envelopeAt(t, fmt.Sprintf("1-%d", i), "host-a-1-a", strconv.Itoa(i)))
		want = append(want, strconv.Itoa(i))
	}
	index := make(map[string]int, len(entries))
	for i, m := range entries {
		index[m.ID] = i
	}
	src := &scripted{
		anchors: []position{positionOf(anchorAt("9-0"))},
		pages: func(from string, _ int) []goredis.XMessage {
			i, ok := index[from]
			if !ok {
				return nil
			}
			return entries[i:min(i+readCount+1, len(entries))]
		},
	}
	stream := make(chan push.Envelope, 1)

	pos, err := b.resume(t.Context(), src, positionOf(entries[0]), stream)

	require.NoErrorf(t, err, "дочитывание цельного потока обязано пройти")
	env := nextOf(t, stream)
	require.Truef(t, env.Resumed, "поток цел: ждали Resumed, пришло Resync=%v Broken=%v", env.Resync, env.Broken)
	assert.Equalf(t, want, bodies(env.Missed), "пачка — все %d пропущенных конвертов по порядку", total)
	assert.Equalf(t, positionOf(entries[total]), pos, "позиция после дочитывания — последняя запись потока")
}

// Порог обрезки следует за последним ответом Redis, а не за наибольшим:
// поток, потерянный при часах Redis, отстающих от прежних ID больше срока
// хранения, иначе резался бы порогом выше всех своих ID (ADR-0080, п. 8).
func TestStreamTrimFollowsLatestRedisClock(t *testing.T) {
	b := newOfflineBus(t, BusOptions{Retention: time.Minute})

	b.advance("1785240000000-0")
	b.advance("1785230000000-3")

	assert.Equalf(t, "1785229940000", trimBelow(b.last.Load(), b.retention),
		"порог — часы последнего ответа Redis минус срок хранения, а не прежний наибольший ID")
}

// scripted — подставной источник чтения: страницы по сценарию — по началу
// страницы и номеру вызова с этим началом, — якоря и ответы ожидания по
// очереди; кончились ответы ожидания — ждёт отмены контекста. Пустое начало
// он отвергает, как Redis (TestStreamRangeFromEmptyIDIsRefused, backends).
// Страниц он отдаёт не больше pageBudget: цикл, застрявший на одной позиции,
// получает отказ чтения, а не крутится до таймаута прогона.
type scripted struct {
	pages func(from string, call int) []goredis.XMessage

	mu      sync.Mutex
	anchors []position
	waits   []error
	calls   map[string]int
	served  int
}

const pageBudget = 1000

func (s *scripted) page(_ context.Context, from string) ([]goredis.XMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if from == "" {
		return nil, errors.New("ERR Invalid stream ID specified as stream command argument")
	}
	if s.served++; s.served > pageBudget {
		return nil, fmt.Errorf("страниц больше %d: чтение застряло на позиции %s", pageBudget, from)
	}
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	call := s.calls[from]
	s.calls[from]++
	return s.pages(from, call), nil
}

func (s *scripted) wait(ctx context.Context, _ string) error {
	s.mu.Lock()
	if len(s.waits) > 0 {
		err := s.waits[0]
		s.waits = s.waits[1:]
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (s *scripted) anchor(context.Context) (position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.anchors) == 0 {
		return position{}, errors.New("якорей в сценарии больше нет")
	}
	pos := s.anchors[0]
	s.anchors = s.anchors[1:]
	return pos, nil
}

// newOfflineBus — шина процесса streamOwn без сервера: адрес не отвечает, а
// тест ходит в поток подставным источником.
func newOfflineBus(t *testing.T, o BusOptions) *Bus {
	t.Helper()
	o.DSN, o.Origin, o.ReconnectDelay = "redis://127.0.0.1:1/0", streamOwn, time.Millisecond
	o.Logger = slog.New(slog.DiscardHandler)
	b, err := NewBus(o)
	require.NoErrorf(t, err, "шина обязана собираться без сети")
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// nextOf ждёт элемент потока не дольше пяти секунд.
func nextOf(t *testing.T, stream <-chan push.Envelope) push.Envelope {
	t.Helper()
	select {
	case env, ok := <-stream:
		require.Truef(t, ok, "поток закрылся раньше ожидаемого элемента")
		return env
	case <-time.After(5 * time.Second):
		t.Fatal("за пять секунд в потоке ничего не появилось")
		return push.Envelope{}
	}
}

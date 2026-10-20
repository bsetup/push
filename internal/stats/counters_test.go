package stats

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixedClock — часы случая. Сброс суточных счётчиков иначе проверялся бы
// ожиданием местной полуночи.
type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// noon — полдень местного времени: от него до полуночи ещё далеко, и случай,
// не проверяющий сброс, о границе суток не думает.
func noon() time.Time { return time.Date(2026, time.August, 10, 12, 0, 0, 0, time.Local) }

func newTestCounters(now func() time.Time) *Counters {
	return NewCounters(CountersOptions{Now: now})
}

// Суточные счётчики запросов ключуются именем команды — тем же, что у
// оригинала: incrementRequest(command) в application.js:341 и явные
// «serverStats»/«channelStats» на маршрутах routing.js:63,157.
func TestRequestsCountedByCommandName(t *testing.T) {
	c := newTestCounters(noon)

	c.Request("channelStats")
	c.Request("channelStats")
	c.Request("serverStats")

	daily := c.Daily()
	require.Equalf(t, map[string]int64{"channelStats": 2, "serverStats": 1}, daily.Requests,
		"счётчик запросов обязан вести отдельную запись на команду")
	require.Emptyf(t, daily.Messages, "запрос не является сообщением и в messages попадать не должен")
}

// Тип сообщения, не прошедший шаблон оригинала ^[a-zA-Z0-9_*-]{1,32}$,
// группируется под ключом «unknown» (statistics.js:34-40, docs/compatibility.md §9.2).
func TestMessageTypeOutsidePatternBecomesUnknown(t *testing.T) {
	cases := []struct {
		name string
		kind string
		key  string
	}{
		{name: "обычный тип", kind: "im_message", key: "im_message"},
		{name: "звёздочка и дефис допустимы", kind: "im-*", key: "im-*"},
		{name: "ровно 32 символа", kind: strings.Repeat("a", 32), key: strings.Repeat("a", 32)},
		{name: "пустой тип", kind: "", key: "unknown"},
		{name: "33 символа", kind: strings.Repeat("a", 33), key: "unknown"},
		{name: "пробел внутри", kind: "im message", key: "unknown"},
		{name: "точка внутри", kind: "im.message", key: "unknown"},
		{name: "не-ASCII", kind: "сообщение", key: "unknown"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestCounters(noon)
			c.Message(tc.kind)
			require.Equalf(t, map[string]int64{tc.key: 1}, c.Daily().Messages,
				"тип %q обязан лечь в ключ %q", tc.kind, tc.key)
		})
	}
}

// Число ключей суточного счётчика сообщений ограничено: тип сообщения задаёт
// клиент, и на коде до шага 23 сто тысяч разных типов — сто тысяч ключей в
// памяти процесса до местной полуночи (П3-05). Предел выбирает шаг 23; здесь
// утверждается только то, что он есть и далеко не равен числу типов.
func TestDailyMessageTypesAreBounded(t *testing.T) {
	c := newTestCounters(noon)

	const kinds = 100_000
	for i := range kinds {
		c.Message(fmt.Sprintf("t%d", i))
	}

	assert.LessOrEqualf(t, len(c.Daily().Messages), kinds/10,
		"%d разных типов сообщений не должны давать столько же ключей суточного счётчика", kinds)
}

// Сверх предела типов новый тип считается под «unknown» — тем же ключом, что и
// тип вне шаблона, — а уже заведённые типы считаются дальше: портал с десятком
// настоящих типов предела не замечает, а клиент, перебирающий типы, не растит
// карту без конца (П3-05, ADR-0045).
func TestTypesBeyondLimitAreCountedAsUnknown(t *testing.T) {
	c := newTestCounters(noon)
	c.Message("im_message")
	for i := range maxDailyTypes {
		c.Message(fmt.Sprintf("t%d", i))
	}
	c.Message("im_message")
	c.Message("ещё_один")

	daily := c.Daily().Messages
	assert.LessOrEqualf(t, len(daily), maxDailyTypes+1, "ключей не больше предела и «unknown»")
	assert.EqualValuesf(t, 2, daily["im_message"], "заведённый тип считается и после предела")
	assert.Positivef(t, daily[unknownMessageType], "новый тип сверх предела — под «unknown»")
	assert.NotContainsf(t, daily, "ещё_один", "новый тип сверх предела ключом не заводится")
}

// Суточные счётчики сбрасываются в местную полночь и только они: живые
// gauge-значения суткам не подчиняются (statistics.js:24-31).
func TestDailyCountersResetAtLocalMidnight(t *testing.T) {
	clock := &fixedClock{now: time.Date(2026, time.August, 10, 23, 59, 59, 0, time.Local)}
	c := newTestCounters(clock.Now)

	c.Request("channelStats")
	c.Message("im_message")
	c.WebSocketOpened()

	clock.set(time.Date(2026, time.August, 11, 0, 0, 0, 0, time.Local))

	daily := c.Daily()
	require.Emptyf(t, daily.Requests, "суточные запросы обязаны обнулиться в полночь")
	require.Emptyf(t, daily.Messages, "суточные сообщения обязаны обнулиться в полночь")

	ws, _ := c.Connections()
	require.Equalf(t, 1, ws, "живое соединение полночь не закрывает")

	c.Request("serverStats")
	require.Equalf(t, map[string]int64{"serverStats": 1}, c.Daily().Requests,
		"после сброса счёт обязан идти с нуля, а не продолжать вчерашний")
}

// Сброс происходит на записи так же, как на чтении: иначе первая же команда
// новых суток продолжила бы вчерашний счёт до ближайшего /server-stat/.
func TestDailyResetHappensOnWriteToo(t *testing.T) {
	clock := &fixedClock{now: time.Date(2026, time.August, 10, 23, 59, 59, 0, time.Local)}
	c := newTestCounters(clock.Now)
	c.Request("channelStats")

	clock.set(time.Date(2026, time.August, 11, 0, 0, 1, 0, time.Local))
	c.Request("channelStats")

	require.Equalf(t, map[string]int64{"channelStats": 1}, c.Daily().Requests,
		"первая команда новых суток обязана начать счёт заново")
}

// websockets и pollings — не суточные счётчики, а живые значения: они растут на
// подключении и убывают на отключении (statistics.js:59-66).
func TestConnectionGaugesCountEachTransportApart(t *testing.T) {
	c := newTestCounters(noon)

	c.WebSocketOpened()
	c.WebSocketOpened()
	c.PollingOpened()
	c.PollingOpened()
	c.PollingOpened()
	c.WebSocketClosed()
	c.PollingClosed()

	ws, poll := c.Connections()
	require.Equalf(t, 1, ws, "из двух WebSocket-соединений одно закрыто")
	require.Equalf(t, 2, poll, "из трёх опросов один закрыт")
}

// Выдача суточных счётчиков обязана быть копией: запись /server-stat/
// собирается в одной горутине, а счётчики растут в остальных, и общая карта
// была бы гонкой, а не выдачей.
func TestDailyReturnsCopy(t *testing.T) {
	c := newTestCounters(noon)
	c.Request("channelStats")

	daily := c.Daily()
	daily.Requests["channelStats"] = 100
	daily.Requests["подделка"] = 1

	require.Equalf(t, map[string]int64{"channelStats": 1}, c.Daily().Requests,
		"правка выданной карты не должна доходить до счётчиков")
}

// Счётчики ведут все горутины процесса разом: транспорт считает соединения,
// ядро — сообщения, а выдачу собирает третья (NFR-02).
func TestCountersSurviveConcurrentUse(t *testing.T) {
	c := newTestCounters(noon)

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				c.Request("channelStats")
				c.Message("im_message")
				c.WebSocketOpened()
				c.PollingOpened()
				c.WebSocketClosed()
				c.PollingClosed()
				c.Daily()
				c.Connections()
			}
		}()
	}
	wg.Wait()

	require.Equalf(t, map[string]int64{"channelStats": workers * 100}, c.Daily().Requests,
		"ни одного инкремента не должно потеряться")
	ws, poll := c.Connections()
	require.Equalf(t, 0, ws, "все WebSocket-соединения закрыты")
	require.Equalf(t, 0, poll, "все опросы закрыты")
}

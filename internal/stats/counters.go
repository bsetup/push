// Package stats — счётчики процесса и запись, которую он публикует о себе в
// реестре присутствия: то, из чего собирается ответ GET /server-stat/
// (docs/compatibility.md §9.2). Счётчики ведут транспорт и ядро, а запись
// собирает и публикует лайфсайкл процесса; сам пакет ни того, ни другого не
// знает — ему передают функции и порт.
package stats

import (
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"bsetup-push/internal/push"
)

// messageTypePattern — шаблон допустимого типа сообщения, дословно из
// оригинала (statistics.js:11). Тип, не прошедший его, считается как
// «unknown»: ключами карты становятся значения из тела публикации, и без
// ограничения счётчик рос бы произвольными строками портала.
var messageTypePattern = regexp.MustCompile(`^[a-zA-Z0-9_*-]{1,32}$`)

// unknownMessageType — ключ, под который сходятся все типы вне шаблона,
// включая незаполненный (docs/compatibility.md §9.2, подтверждено стендом).
const unknownMessageType = "unknown"

// maxDailyTypes — сколько разных типов сообщений суточный счётчик заводит
// ключами. Тип приходит из тела публикации, и шаблон его не ограничивает
// числом: клиент, перебирающий типы, растил бы карту и выдачу /server-stat/
// без конца (П3-05). Тип сверх предела считается под «unknown» — тем же
// ключом, что и тип вне шаблона; настоящих типов у портала — десятки
// (ADR-0045).
const maxDailyTypes = 1000

// CountersOptions — параметры счётчиков. Часы вынесены полем по той же причине,
// что и у драйверов: сброс на границе суток иначе проверялся бы ожиданием
// местной полуночи.
type CountersOptions struct {
	Now func() time.Time
}

// Counters — счётчики одного процесса. Два разных по природе набора:
//
//   - websockets и pollings — живые значения, растут на подключении и убывают
//     на отключении; суткам не подчиняются;
//   - requests и messages — суточные, сбрасываются в местную полночь.
//
// Разделение унаследовано от оригинала (statistics.js) и видно в выдаче: первые
// два лежат в записи полями, вторые два — внутри daily.
type Counters struct {
	now func() time.Time

	websockets atomic.Int64
	pollings   atomic.Int64

	mu       sync.Mutex
	resetAt  time.Time
	requests map[string]int64
	messages map[string]int64
}

func NewCounters(o CountersOptions) *Counters {
	c := &Counters{
		now:      o.Now,
		requests: map[string]int64{},
		messages: map[string]int64{},
	}
	if c.now == nil {
		c.now = time.Now
	}
	c.resetAt = midnightAfter(c.now())
	return c
}

// Request считает команду по её имени: incomingMessages, channelStats,
// serverStats — те же ключи, что у оригинала (application.js:341, routing.js:63,157).
func (c *Counters) Request(command string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.rollover()
	c.requests[command]++
}

// Message считает публикуемое сообщение по полю IncomingMessage.type.
func (c *Counters) Message(kind string) {
	if !messageTypePattern.MatchString(kind) {
		kind = unknownMessageType
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.rollover()
	if _, known := c.messages[kind]; !known && len(c.messages) >= maxDailyTypes {
		kind = unknownMessageType
	}
	c.messages[kind]++
}

// WebSocketOpened и остальные три — учёт живых соединений по транспортам.
// Считает их транспорт, а не реестр соединений: транспорт у соединения знает
// только он, и протаскивать этот признак через ядро в hub пришлось бы ради
// единственного счётчика.
func (c *Counters) WebSocketOpened() { c.websockets.Add(1) }
func (c *Counters) WebSocketClosed() { c.websockets.Add(-1) }
func (c *Counters) PollingOpened()   { c.pollings.Add(1) }
func (c *Counters) PollingClosed()   { c.pollings.Add(-1) }

// Connections — живые соединения по транспортам на этот момент.
func (c *Counters) Connections() (websockets, pollings int) {
	return int(c.websockets.Load()), int(c.pollings.Load())
}

// Daily отдаёт суточные счётчики копией: запись процесса собирается в одной
// горутине, а счётчики растут во всех остальных, и общая карта была бы гонкой,
// а не выдачей.
func (c *Counters) Daily() push.DailyStats {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.rollover()
	return push.DailyStats{
		Requests: copyCounts(c.requests),
		Messages: copyCounts(c.messages),
	}
}

// rollover обнуляет суточные счётчики, если местные сутки сменились. Проверка
// стоит и на записи, и на чтении — так же, как tryResetCounters оригинала
// (statistics.js:24-31): иначе первая команда новых суток продолжила бы
// вчерашний счёт до ближайшего чтения /server-stat/. Вызывается под c.mu.
func (c *Counters) rollover() {
	now := c.now()
	if now.Before(c.resetAt) {
		return
	}
	c.resetAt = midnightAfter(now)
	c.requests = map[string]int64{}
	c.messages = map[string]int64{}
}

// midnightAfter — ближайшая местная полночь после t. Часовой пояс — процесса, а
// не UTC: у оригинала это setHours(0,0,0,0) плюс сутки, то есть тоже местное
// время (statistics.js:15-21).
func midnightAfter(t time.Time) time.Time {
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return day.AddDate(0, 0, 1)
}

func copyCounts(src map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

package push

import "time"

// Значения метки op у гистограммы задержек хранилища — по операции порта Store.
// Строки повторяют константы internal/stats: импортировать их оттуда нельзя —
// stats импортирует push (push.ProcessStats), и общий пакет замкнул бы цикл.
// Совпадение множеств проверяет тест проводки в internal/app, а contract-именем
// служит docs/deployment.md §8.1.
const (
	StoreOpNextID = "next_id"
	StoreOpAppend = "append"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

// Значения метки result у счётчика публикаций — по исходу сообщения в
// конвейере арендатора (ADR-0039). Первые три — исход до рассылки или без неё,
// последние два — рассылка состоялась, а история под вопросом.
const (
	// PublishOK — записано (или эфемерно) и разослано.
	PublishOK = "ok"
	// PublishError — хранилище не выдало mid: сообщение потеряно.
	PublishError = "error"
	// PublishOverflow — очередь арендатора полна: отвергнуто до выдачи mid.
	PublishOverflow = "overflow"
	// PublishUnstored — mid выдан, запись отказала: разослано только живым.
	PublishUnstored = "unstored"
	// PublishUnknown — mid выдан, а запись не уложилась в срок или драйвер
	// упал с паникой после выдачи: исход неизвестен.
	PublishUnknown = "unknown"
)

// Значения метки reason у счётчика обрезок докачки (ADR-0039): живое за время
// чтения истории собрано не целиком — по пределу списка, по переполнению
// буфера соединения или потому, что соединение вытеснено лимитом канала.
const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
)

// Значения метки driver у счётчика отказов драйверов — по портам.
const (
	DriverStore    = "store"
	DriverBus      = "bus"
	DriverPresence = "presence"
)

// Операции портов Bus и Presence в метке op. Наружу они не нужны: за пределами
// ядра эти порты никто не дёргает.
const (
	busOpPublish     = "publish"
	busOpSubscribe   = "subscribe"
	presenceOpTouch  = "touch"
	presenceOpOnline = "online"
)

// Metrics — наблюдаемость ядра глазами ядра: исход публикации, число доставок,
// задержки хранилища и отказы драйверов. Интерфейс объявлен здесь, у
// потребителя (NFR-08); ведёт метрики internal/stats.
//
// Отказ драйвера и исход публикации — разные события и разные счётчики:
// отказ записи — это и отказ драйвера, и публикация с исходом «unstored», а
// тревога «публикации не проходят» по одному счётчику отказов поднялась бы
// там, где живые подписчики получили всё.
type Metrics interface {
	// Published считает сообщение арендатора по исходу — одно из значений
	// Publish*. Арендатор здесь уместен, в отличие от записи /server-stat/:
	// метрика — наша поверхность, и размерность в ней ничей разбор не ломает
	// (ADR-0026).
	Published(tenant, result string)

	// Delivered считает доставки локальным подписчикам — по числу соединений,
	// до которых сообщение дошло.
	Delivered(tenant string, n int)

	// CatchUpTruncated считает докачки, у которых живое за время чтения
	// истории собрано не целиком, по причине — одному из значений CatchUp*:
	// подписка ответила префиксом (limit, overflow) или отказала вытесненной
	// (evicted) (ADR-0039).
	CatchUpTruncated(reason string)

	// PublishQueue — сколько сообщений в очереди конвейера арендатора, считая
	// исполняемую группу (ADR-0039): по ней видно, как близко переполнение.
	PublishQueue(tenant string, messages int)

	// StoreOp записывает задержку операции хранилища.
	StoreOp(op string, d time.Duration)

	// DriverFailed считает отказ драйвера в названной операции.
	DriverFailed(driver, op string)
}

// nopMetrics — метрики, которых нет. Ядро собирают и без них: в тестах
// доменных правил наблюдаемость лишняя, а разыменование nil на горячем пути
// публикации стоило бы дороже пустого вызова.
type nopMetrics struct{}

func (nopMetrics) Published(string, string)      {}
func (nopMetrics) Delivered(string, int)         {}
func (nopMetrics) PublishQueue(string, int)      {}
func (nopMetrics) CatchUpTruncated(string)       {}
func (nopMetrics) StoreOp(string, time.Duration) {}
func (nopMetrics) DriverFailed(string, string)   {}

// observeStore записывает задержку операции хранилища и её отказ. Один вызов на
// оба события намеренно: замер без учёта отказов показывал бы недоступное
// хранилище как быстрое — отказ приходит быстрее ответа.
func (c *Core) observeStore(op string, start time.Time, err error) {
	c.metrics.StoreOp(op, time.Since(start))
	if err != nil {
		c.metrics.DriverFailed(DriverStore, op)
	}
}

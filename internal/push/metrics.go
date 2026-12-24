package push

import "time"

// Значения метки op у гистограммы задержек хранилища — по операции порта Store.
// Строки повторяют константы internal/stats: импортировать их оттуда нельзя,
// stats импортирует push (push.ProcessStats), и обратный импорт замкнул бы
// цикл. Совпадение множеств проверяет тест проводки в internal/app, а
// значения метки для эксплуатанта перечислены в site/content/docs/deployment/monitoring.md.
const (
	StoreOpCommit = "commit"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

// Значения метки result у счётчика публикаций — по исходу сообщения в
// конвейере арендатора (ADR-0039, ADR-0040).
const (
	// PublishOK — зафиксировано (или эфемерно) и разослано.
	PublishOK = "ok"
	// PublishError — сообщение не получило mid: партия отказала определённо,
	// и повтор по одному не помог или был остановлен. Потеряно.
	PublishError = "error"
	// PublishOverflow — очередь арендатора полна: отвергнуто до выдачи mid.
	PublishOverflow = "overflow"
	// PublishUnknown — исход фиксации неизвестен (срок, потерянный ответ,
	// паника внутри Commit) или рассылка зафиксированного упала с паникой:
	// в истории сообщение может быть, живым подписчикам оно не разослано.
	PublishUnknown = "unknown"
)

// Значения метки reason у счётчика обрезок докачки (ADR-0039): живое за время
// чтения истории собрано не целиком — по пределу списка, по переполнению
// буфера соединения или потому, что соединение вытеснено лимитом канала либо
// снято восстановлением шины или разрывом номеров её конвертов (ADR-0044,
// ADR-0080).
const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
	CatchUpResync   = "resync"
)

// Значения метки reason у счётчика конвертов, не отправленных на шину
// (courier.go, courier_retry.go, ADR-0080): очередь отправителя полна,
// публикация пачки упала с паникой, драйвер отверг пачку как неотправляемую
// (ErrUnsendable) или остановка не дождалась шины. Номер такого конверта
// израсходован, и приёмник увидит разрыв на следующем конверте арендатора.
const (
	BusUnsentOverflow = "overflow"
	BusUnsentPanic    = "panic"
	BusUnsentRefused  = "refused"
	BusUnsentShutdown = "shutdown"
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
	busOpPublish        = "publish"
	busOpSubscribe      = "subscribe"
	presenceOpTouch     = "touch"
	presenceOpOnline    = "online"
	presenceOpProcesses = "processes"
)

// Metrics — события ядра для метрик: исход публикации, число доставок,
// задержки хранилища и отказы драйверов. Интерфейс объявлен здесь, у
// потребителя (NFR-08); реализует его internal/stats.
//
// Отказ драйвера и исход публикации — разные события и разные счётчики:
// отказ партии, повторённой по одному, — это отказ драйвера, а сообщения её
// при этом получают каждое свой исход, и тревога «публикации не проходят» по
// одному счётчику отказов поднялась бы там, где подписчики получили всё.
type Metrics interface {
	// Published считает сообщение арендатора по исходу — одно из значений
	// Publish*. Разбивка по порталам живёт в метриках: запись в реестре
	// процессов описывает процесс и арендаторов не касается.
	Published(tenant, result string)

	// UntrustedOverflow считает сообщение недоверенного издателя, отвергнутое
	// квотой очереди арендатора (ADR-0054). Published считает то же сообщение
	// исходом overflow, как и отказ полной очереди, и по нему одному панель не
	// отличит «браузеры упёрлись в свою половину» от «очередь забита целиком».
	UntrustedOverflow(tenant string)

	// Delivered считает доставки локальным подписчикам — по числу соединений,
	// до которых сообщение дошло.
	Delivered(tenant string, n int)

	// CatchUpTruncated считает докачки, у которых живое за время чтения
	// истории собрано не целиком, по причине — одному из значений CatchUp*:
	// подписка ответила префиксом (limit, overflow), отказала вытесненной
	// (evicted) или не отдала докачки соединению, снятому восстановлением
	// шины или разрывом номеров её конвертов (resync) (ADR-0039, ADR-0044,
	// ADR-0080).
	CatchUpTruncated(reason string)

	// PublishQueue — сколько сообщений в очереди конвейера арендатора, считая
	// исполняемую группу (ADR-0039): по ней видно, как близко переполнение.
	PublishQueue(tenant string, messages int)

	// BusQueue — сколько конвертов в очереди отправителя в шину арендатора,
	// считая отправляемую пачку (ADR-0053): отставание шины видно раньше, чем
	// очередь переполнится и конверты начнут теряться.
	BusQueue(tenant string, envelopes int)

	// BusRetried считает повтор отказавшей пачки отправителем в шину — каждую
	// попытку сверх первой (courier_retry.go, ADR-0080). Сам отказ пачки
	// считает DriverFailed, один раз на пачку.
	BusRetried()

	// BusUnsent считает конверты, не отправленные на шину, по причине — одному
	// из значений BusUnsent*: остальные инстансы их не получат.
	BusUnsent(reason string, envelopes int)

	// BusDuplicate считает конверт шины, отброшенный повтором: номер не
	// больше последнего у пары (издатель, арендатор) (sequence.go, ADR-0080).
	BusDuplicate()

	// BusSequenceGap считает разрыв номеров конвертов шины: издатель потерял
	// конверты арендатора, и соединения арендатора сняты (sequence.go).
	BusSequenceGap()

	// StoreOp записывает задержку операции хранилища.
	StoreOp(op string, d time.Duration)

	// DriverFailed считает отказ драйвера в названной операции.
	DriverFailed(driver, op string)
}

// nopMetrics — метрики, которых нет. Ядро собирают и без них: в тестах
// доменных правил наблюдаемость лишняя, а вызов через nil-интерфейс
// паниковал бы.
type nopMetrics struct{}

func (nopMetrics) Published(string, string)      {}
func (nopMetrics) UntrustedOverflow(string)      {}
func (nopMetrics) Delivered(string, int)         {}
func (nopMetrics) PublishQueue(string, int)      {}
func (nopMetrics) BusQueue(string, int)          {}
func (nopMetrics) BusRetried()                   {}
func (nopMetrics) BusUnsent(string, int)         {}
func (nopMetrics) BusDuplicate()                 {}
func (nopMetrics) BusSequenceGap()               {}
func (nopMetrics) CatchUpTruncated(string)       {}
func (nopMetrics) StoreOp(string, time.Duration) {}
func (nopMetrics) DriverFailed(string, string)   {}

// observeStore записывает задержку операции хранилища и её отказ. Оба события
// пишет один вызов: замер без учёта отказов показывал бы недоступное
// хранилище как быстрое, ведь отказ приходит быстрее ответа.
func (c *Core) observeStore(op string, start time.Time, err error) {
	c.metrics.StoreOp(op, time.Since(start))
	if err != nil {
		c.metrics.DriverFailed(DriverStore, op)
	}
}

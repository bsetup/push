package stats

import "time"

// События ядра и реестра соединений: исходы публикаций, очередь конвейера,
// докачка, доставки, задержки хранилища, переполнение буфера писателя. Метки
// и имена серий — docs/deployment.md §8.1.

// Значения метки op у bsetup_push_store_op_duration_seconds — по операции
// порта Store (docs/architecture.md §3).
const (
	StoreOpCommit = "commit"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

// Значения метки result у bsetup_push_publish_total — исход сообщения в
// конвейере арендатора (ADR-0039, ADR-0040): ok — зафиксировано (или
// эфемерно) и разослано; error — сообщение не получило mid, потеряно;
// overflow — очередь арендатора полна, отказ до выдачи mid; unknown — исход
// фиксации неизвестен или рассылка зафиксированного упала с паникой: в
// истории сообщение может быть, живым подписчикам оно не разослано.
const (
	PublishOK       = "ok"
	PublishError    = "error"
	PublishOverflow = "overflow"
	PublishUnknown  = "unknown"
)

// Значения метки reason у bsetup_push_catchup_truncated_total — почему живое
// за время чтения истории собрано не целиком (ADR-0039): предел списка,
// переполнение буфера соединения, вытеснение лимитом канала.
const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
)

// Published считает сообщение арендатора по исходу — одно из значений
// Publish*: остальное к моменту публикации уже проверено
// (docs/architecture.md §7.1). Размерность tenant допустима именно в метрике:
// множество арендаторов задано конфигурацией и невелико, а разбор /server-stat/
// она не задевает вовсе (ADR-0026).
func (m *Metrics) Published(tenant, result string) {
	m.published.WithLabelValues(tenant, result).Inc()
}

// UntrustedOverflow считает сообщение недоверенного издателя, отвергнутое
// квотой очереди арендатора — половиной её предела (ADR-0054). Published
// считает то же сообщение исходом overflow: publish_total видит все отказы,
// эта серия — только отказы квоты, и разность — отказы порталу при полной
// очереди (СК-191). Метки result у publish_total ради этого не прибавилось:
// панели по overflow видят прежнее.
func (m *Metrics) UntrustedOverflow(tenant string) {
	m.untrustedOverflow.WithLabelValues(tenant).Inc()
}

// PublishQueue — сколько сообщений в очереди конвейера арендатора, считая
// исполняемую группу: предел — 10 000 (ADR-0039), и приближение к нему —
// хранилище не успевает за потоком публикаций.
func (m *Metrics) PublishQueue(tenant string, messages int) {
	m.publishQueue.WithLabelValues(tenant).Set(float64(messages))
}

// BusQueue — сколько конвертов в очереди отправителя в шину арендатора, считая
// отправляемую пачку: предел — 10 000 (ADR-0039), и рост — шина не успевает за
// потоком публикаций; дальше конверты теряются (ADR-0053).
func (m *Metrics) BusQueue(tenant string, envelopes int) {
	m.busQueue.WithLabelValues(tenant).Set(float64(envelopes))
}

// CatchUpTruncated считает докачку, у которой живое за время чтения истории
// собрано не целиком: подписка ответила префиксом или отказала вытесненной.
func (m *Metrics) CatchUpTruncated(reason string) {
	m.catchUpTrim.WithLabelValues(reason).Inc()
}

// Delivered считает доставки локальным подписчикам — по числу соединений, а не
// сообщений: одно сообщение уходит стольким, сколько висит на его каналах.
func (m *Metrics) Delivered(tenant string, n int) {
	if n <= 0 {
		return
	}
	m.delivered.WithLabelValues(tenant).Add(float64(n))
}

// StoreOp записывает задержку операции хранилища.
func (m *Metrics) StoreOp(op string, d time.Duration) {
	m.storeOp.WithLabelValues(op).Observe(d.Seconds())
}

// WriterOverflow считает соединения, закрытые переполнением буфера писателя
// (ADR-0005).
func (m *Metrics) WriterOverflow() { m.overflow.Inc() }

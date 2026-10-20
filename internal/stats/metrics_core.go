package stats

import "time"

// События ядра и реестра соединений: исходы публикаций, очередь конвейера,
// докачка, доставки, задержки хранилища, переполнение буфера писателя. Метки
// и имена серий — docs/deployment.md §8.1.

// Значения метки op у bsetup_push_store_op_duration_seconds — по операции
// порта Store (docs/architecture.md §3).
const (
	StoreOpNextID = "next_id"
	StoreOpAppend = "append"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

// Значения метки result у bsetup_push_publish_total — исход сообщения в
// конвейере арендатора (ADR-0039): ok — записано (или эфемерно) и разослано;
// error — хранилище не выдало mid; overflow — очередь арендатора полна, отказ
// до выдачи mid; unstored — mid выдан, запись отказала, разослано только живым;
// unknown — mid выдан, а запись не уложилась в срок или драйвер упал с паникой
// после выдачи, исход неизвестен.
const (
	PublishOK       = "ok"
	PublishError    = "error"
	PublishOverflow = "overflow"
	PublishUnstored = "unstored"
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

// PublishQueue — сколько сообщений в очереди конвейера арендатора, считая
// исполняемую группу: предел — 10 000 (ADR-0039), и приближение к нему —
// хранилище не успевает за потоком публикаций.
func (m *Metrics) PublishQueue(tenant string, messages int) {
	m.publishQueue.WithLabelValues(tenant).Set(float64(messages))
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

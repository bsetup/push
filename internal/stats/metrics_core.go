package stats

import "time"

// События ядра и реестра соединений: исходы публикаций, очередь конвейера,
// докачка, доставки, задержки хранилища, переполнение буфера писателя. Метки
// и имена серий — site/content/docs/deployment/monitoring.md.

// Значения метки op у bsetup_push_store_op_duration_seconds — по операции
// порта Store (site/content/docs/architecture/state.md §3).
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
// переполнение буфера соединения, вытеснение лимитом канала, снятие
// восстановлением шины или разрывом номеров её конвертов (ADR-0044,
// ADR-0080).
const (
	CatchUpLimit    = "limit"
	CatchUpOverflow = "overflow"
	CatchUpEvicted  = "evicted"
	CatchUpResync   = "resync"
)

// Published считает сообщение арендатора по исходу в конвейере — одному из
// значений Publish*. Публикации доверенного маршрута, отвергнутые прикладным
// кодом до очереди (site/content/docs/architecture/delivery.md §7.1), считает PublicationRefused.
// Метка tenant допустима: множество арендаторов задаёт оператор, и с запросами
// оно не растёт (ADR-0067).
func (m *Metrics) Published(tenant, result string) {
	m.published.WithLabelValues(tenant, result).Inc()
}

// UntrustedOverflow считает сообщение недоверенного издателя, отвергнутое
// квотой очереди арендатора — половиной её предела (ADR-0054). Published
// считает то же сообщение исходом overflow: publish_total видит все отказы
// очереди, эта серия — только отказы квоты, и разность — отказы порталу при
// полной очереди. Серия отдельная, а не значение метки result: overflow в
// publish_total остаётся суммой всех отказов очереди.
func (m *Metrics) UntrustedOverflow(tenant string) {
	m.untrustedOverflow.WithLabelValues(tenant).Inc()
}

// PublishQueue — сколько сообщений в очереди конвейера арендатора, считая
// исполняемую группу. Предел очереди — push.defaultQueueMessages (ADR-0039);
// приближение к нему значит, что хранилище не успевает за потоком публикаций.
func (m *Metrics) PublishQueue(tenant string, messages int) {
	m.publishQueue.WithLabelValues(tenant).Set(float64(messages))
}

// BusQueue — сколько конвертов в очереди отправителя в шину арендатора, считая
// отправляемую пачку. Предел очереди — push.defaultBusQueueMessages
// (ADR-0039); рост значит, что шина не успевает за потоком публикаций, а
// дальше конверты теряются (ADR-0053).
func (m *Metrics) BusQueue(tenant string, envelopes int) {
	m.busQueue.WithLabelValues(tenant).Set(float64(envelopes))
}

// CatchUpTruncated считает докачку, у которой живое за время чтения истории
// собрано не целиком: подписка ответила обрезанной докачкой, при вытеснении
// (CatchUpEvicted) — отказом 4029, а при снятии восстановлением шины или
// разрывом номеров (CatchUpResync) — пустой докачкой.
func (m *Metrics) CatchUpTruncated(reason string) {
	m.catchUpTrim.WithLabelValues(reason).Inc()
}

// Delivered считает доставки локальным подписчикам по числу соединений: одно
// сообщение уходит стольким, сколько их висит на его каналах.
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

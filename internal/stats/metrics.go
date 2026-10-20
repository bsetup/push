package stats

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Метрики процесса живут здесь же, где суточные счётчики, но общего с ними не
// имеют ничего: те принадлежат внешнему контракту /server-stat/ и сбрасываются
// в местную полночь, эти — эксплуатации и суток не знают вовсе (ADR-0026).
// Общий у них только пакет: и то и другое — наблюдаемость процесса.
//
// Имена и метки серий зафиксированы в docs/deployment.md §8.1 — их читают
// дашборды и правила тревог, поэтому переименование серии равносильно смене
// контракта с эксплуатантом, а не правке кода.

// Значения метки transport у bsetup_push_connections. Строки, а не типы:
// метка уходит в выдачу как есть, и второе представление ей не нужно.
const (
	TransportWebSocket = "websocket"
	TransportPolling   = "longpoll"
)

// Значения метки op у bsetup_push_store_op_duration_seconds — по операции
// порта Store (docs/architecture.md §3).
const (
	StoreOpNextID = "next_id"
	StoreOpAppend = "append"
	StoreOpSince  = "since"
	StoreOpLastID = "last_id"
)

// Значения метки driver: три порта и источник арендаторов. Последний портом не
// является, но отказывает так же молча, как и они (NFR-13).
const (
	DriverStore    = "store"
	DriverBus      = "bus"
	DriverPresence = "presence"
	DriverTenants  = "tenants"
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

// storeOpBuckets — границы гистограммы задержек хранилища. Половина
// миллисекунды снизу и удвоение вверх: операции memory и sqlite укладываются в
// сотни микросекунд, а redis и SQL по сети — в единицы миллисекунд, и обе
// области обязаны иметь разрешение. Умолчание клиента (DefBuckets, от 5 мс)
// сложило бы всё быстрое в первую корзину.
var storeOpBuckets = prometheus.ExponentialBuckets(0.0005, 2, 12)

// Metrics — реестр метрик процесса и точки их учёта. Тип экспортирует по методу
// на событие, а не сами коллекторы: потребители объявляют под эти методы свои
// узкие интерфейсы (NFR-08), и ни один из них не импортирует клиент Prometheus.
type Metrics struct {
	registry *prometheus.Registry

	connections   *prometheus.GaugeVec
	published     *prometheus.CounterVec
	publishQueue  *prometheus.GaugeVec
	catchUpTrim   *prometheus.CounterVec
	delivered     *prometheus.CounterVec
	storeOp       *prometheus.HistogramVec
	overflow      prometheus.Counter
	busBreaks     prometheus.Counter
	driverUp      *prometheus.GaugeVec
	driverErrors  *prometheus.CounterVec
	tenantReject  *prometheus.CounterVec
	protocolV5    prometheus.Counter
	targetReject  prometheus.Counter
	websocketErrs *prometheus.CounterVec
}

// NewMetrics собирает реестр процесса. Реестр собственный, а не
// prometheus.DefaultRegisterer: глобальный реестр молча собирает всё, что
// зарегистрировала любая зависимость, и состав выдачи переставал бы быть
// решением этого пакета.
func NewMetrics() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		connections: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bsetup_push_connections",
			Help: "Текущие соединения по транспортам.",
		}, []string{"transport"}),
		published: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_publish_total",
			Help: "Публикации по арендатору и результату.",
		}, []string{"tenant", "result"}),
		publishQueue: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bsetup_push_publish_queue_messages",
			Help: "Сообщений в очереди конвейера публикаций арендатора, считая исполняемую группу (ADR-0039).",
		}, []string{"tenant"}),
		catchUpTrim: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_catchup_truncated_total",
			Help: "Докачки, у которых живое за время чтения истории собрано не целиком, по причине (ADR-0039).",
		}, []string{"reason"}),
		delivered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_delivered_total",
			Help: "Сообщений доставлено локальным подписчикам, по арендатору.",
		}, []string{"tenant"}),
		storeOp: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "bsetup_push_store_op_duration_seconds",
			Help:    "Задержка операций хранилища.",
			Buckets: storeOpBuckets,
		}, []string{"op"}),
		overflow: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_writer_buffer_overflow_total",
			Help: "Соединений закрыто из-за переполнения буфера писателя (ADR-0005).",
		}),
		busBreaks: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_bus_disconnect_total",
			Help: "Разрывы межинстансной шины.",
		}),
		driverUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bsetup_push_driver_up",
			Help: "Доступность драйвера порта по последней проверке.",
		}, []string{"driver"}),
		driverErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_driver_errors_total",
			Help: "Отказы драйверов по операциям.",
		}, []string{"driver", "op"}),
		tenantReject: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_tenant_rejected_total",
			Help: "Отказы резолюции арендатора по коду.",
		}, []string{"code"}),
		protocolV5: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_protocol_v5_rejected_total",
			Help: "Отклонённые запросы с признаками протокола v5 (ADR-0011).",
		}),
		targetReject: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_request_target_rejected_total",
			Help: "Запросы, отвергнутые за неканонический request-target (ADR-0033).",
		}),
		websocketErrs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_websocket_errors_total",
			Help: "Отказы WebSocket-соединений по операциям.",
		}, []string{"op"}),
	}

	m.registry.MustRegister(
		m.connections, m.published, m.publishQueue, m.catchUpTrim, m.delivered, m.storeOp, m.overflow,
		m.busBreaks, m.driverUp, m.driverErrors, m.tenantReject, m.protocolV5,
		m.targetReject, m.websocketErrs,
		// Горутины, память и файловые дескрипторы процесса. Свой реестр их не
		// отдаёт, пока коллекторы не заведены явно, а держателю десяти тысяч
		// соединений (NFR-23) они нужнее прикладных счётчиков.
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m.declareKnownLabels()
	return m
}

// declareKnownLabels заводит нулями серии, метки которых известны заранее.
// Серия, появляющаяся только с первым событием, ломает тревоги: rate() по
// отсутствующей серии не считается вовсе, и «ошибок не было» становится
// неотличимо от «сервер не отвечает».
func (m *Metrics) declareKnownLabels() {
	for _, transport := range []string{TransportWebSocket, TransportPolling} {
		m.connections.WithLabelValues(transport)
	}
	// Метки арендатора здесь нет: список арендаторов приходит из конфигурации и
	// базы, а метрики собираются раньше него — серии заводятся первой публикацией
	// портала.
	for _, driver := range []string{DriverStore, DriverBus, DriverPresence} {
		m.driverUp.WithLabelValues(driver)
	}
	for _, reason := range []string{CatchUpLimit, CatchUpOverflow, CatchUpEvicted} {
		m.catchUpTrim.WithLabelValues(reason)
	}
	m.overflow.Add(0)
	m.busBreaks.Add(0)
	m.protocolV5.Add(0)
	m.targetReject.Add(0)
}

// Handler — обработчик /metrics. Реестр наружу не отдаётся: единственное, что с
// ним делает процесс, — это отдаёт его содержимое по HTTP.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

// ConnectionOpened и ConnectionClosed ведут живые соединения по транспортам.
func (m *Metrics) ConnectionOpened(transport string) { m.connections.WithLabelValues(transport).Inc() }
func (m *Metrics) ConnectionClosed(transport string) { m.connections.WithLabelValues(transport).Dec() }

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

// BusDisconnected считает разрывы шины: у драйвера это шов OnDisconnect,
// вызываемый на каждой потере подписки (docs/architecture.md §9).
func (m *Metrics) BusDisconnected() { m.busBreaks.Inc() }

// DriverUp отмечает доступность драйвера по последней проверке. Это состояние,
// а не событие: восстановившийся драйвер обязан снова стать доступным.
func (m *Metrics) DriverUp(driver string, up bool) {
	value := 0.0
	if up {
		value = 1
	}
	m.driverUp.WithLabelValues(driver).Set(value)
}

// DriverFailed считает отказ драйвера в названной операции. Здесь сходится всё,
// что до шага 13 оставалось только записью в логе (NFR-13).
func (m *Metrics) DriverFailed(driver, op string) {
	m.driverErrors.WithLabelValues(driver, op).Inc()
}

// TenantRejected считает отказы резолюции арендатора — 4025 и 4036 (FR-45).
func (m *Metrics) TenantRejected(code int) {
	m.tenantReject.WithLabelValues(strconv.Itoa(code)).Inc()
}

// ProtocolV5Rejected считает запросы, отклонённые по признакам пятой версии
// протокола (ADR-0011).
func (m *Metrics) ProtocolV5Rejected() { m.protocolV5.Inc() }

// TargetRejected считает запросы, отвергнутые роутером за неканонический
// request-target (ADR-0033).
func (m *Metrics) TargetRejected() { m.targetReject.Inc() }

// WebSocketFailed считает отказы WebSocket-соединения по операциям: апгрейд,
// запись кадра, отправка кадра закрытия, сборка ответа.
func (m *Metrics) WebSocketFailed(op string) { m.websocketErrs.WithLabelValues(op).Inc() }

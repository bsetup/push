package stats

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"bsetup-push/internal/push"
)

// Метрики с записью процесса (process.go) делят пакет, но не назначение:
// запись описывает процесс другим процессам и inspect, а метрики — поверхность
// эксплуатации, в том числе с разбивкой по арендаторам.
//
// Имена и метки серий зафиксированы в site/content/docs/deployment/monitoring.md: их читают
// дашборды и правила тревог, и переименование серии меняет контракт с
// эксплуатантом.
//
// Значения меток лежат рядом с событиями, которые их несут: ядра — в
// metrics_core.go, у отправителя в шину — в metrics_courier.go, транспорта и
// драйверов — в metrics_edge.go.

// storeOpBuckets — границы гистограммы задержек хранилища: удвоение от
// половины миллисекунды. Локальные драйверы (memory, sqlite) отвечают за доли
// миллисекунды, сетевые (redis, SQL) — за миллисекунды, и разрешение нужно в
// обеих областях. Умолчание клиента (DefBuckets) начинается с 5 мс и сложило
// бы быстрые операции в первую корзину.
var storeOpBuckets = prometheus.ExponentialBuckets(0.0005, 2, 12)

// Metrics — реестр метрик процесса и точки их учёта. Тип отдаёт метод на
// событие: потребители объявляют под эти методы свои узкие интерфейсы
// (docs/development/style.md §4) и клиент Prometheus не импортируют.
type Metrics struct {
	registry *prometheus.Registry

	connections       *prometheus.GaugeVec
	published         *prometheus.CounterVec
	untrustedOverflow *prometheus.CounterVec
	publishQueue      *prometheus.GaugeVec
	busQueue          *prometheus.GaugeVec
	catchUpTrim       *prometheus.CounterVec
	delivered         *prometheus.CounterVec
	storeOp           *prometheus.HistogramVec
	overflow          prometheus.Counter
	busBreaks         prometheus.Counter
	busDups           prometheus.Counter
	busGaps           prometheus.Counter
	busRetries        prometheus.Counter
	busUnsent         *prometheus.CounterVec
	driverUp          *prometheus.GaugeVec
	driverErrors      *prometheus.CounterVec
	tenantReject      *prometheus.CounterVec
	protocolV5        prometheus.Counter
	targetReject      prometheus.Counter
	prefixUnknown     prometheus.Counter
	unparsable        *prometheus.CounterVec
	websocketErrs     *prometheus.CounterVec
	pubRefused        *prometheus.CounterVec
	pubAuthRefused    *prometheus.CounterVec
	inputReject       *prometheus.CounterVec
	evicted           prometheus.Counter
	pongSkipped       prometheus.Counter
	connRefused       *prometheus.CounterVec
	rateLimited       *prometheus.CounterVec
	serverErrors      *prometheus.CounterVec
	configReloads     *prometheus.CounterVec
	tlsReloads        *prometheus.CounterVec
	tlsNotAfter       *prometheus.GaugeVec
}

// NewMetrics собирает реестр процесса. Реестр собственный, а не
// prometheus.DefaultRegisterer: глобальный реестр собирает всё, что
// зарегистрировала любая зависимость, и состав выдачи перестал бы быть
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
		untrustedOverflow: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_publish_untrusted_overflow_total",
			Help: "Сообщения недоверенных издателей (/rest/, кадр WebSocket), отвергнутые квотой очереди арендатора — " +
				"половиной её предела (ADR-0054); они же — в bsetup_push_publish_total{result=\"overflow\"}.",
		}, []string{"tenant"}),
		publishQueue: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bsetup_push_publish_queue_messages",
			Help: "Сообщений в очереди конвейера публикаций арендатора, считая исполняемую группу (ADR-0039).",
		}, []string{"tenant"}),
		busQueue: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "bsetup_push_bus_queue_messages",
			Help: "Конвертов в очереди отправителя в шину арендатора, считая отправляемую пачку (ADR-0053).",
		}, []string{"tenant"}),
		catchUpTrim: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_catchup_truncated_total",
			Help: "Докачки, у которых живое за время чтения истории собрано не целиком, по причине (ADR-0039, ADR-0044).",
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
			Help: "Отказы определения арендатора по коду.",
		}, []string{"code"}),
		protocolV5: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_protocol_v5_rejected_total",
			Help: "Отклонённые запросы с признаками протокола v5 (ADR-0011).",
		}),
		targetReject: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_request_target_rejected_total",
			Help: "Запросы, отвергнутые за неканонический request-target (ADR-0033).",
		}),
		prefixUnknown: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_tenant_prefix_unknown_total",
			Help: "Запросы с префиксом пути, похожим на id арендатора, которого нет, при остатке-маршруте: 404 (ADR-0078).",
		}),
		unparsable: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_request_unparsable_total",
			Help: "Запросы, которых не разобрал бы разборщик HTTP Node: метод, request-target, CONNECT.",
		}, []string{"reason"}),
		websocketErrs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_websocket_errors_total",
			Help: "Отказы WebSocket-соединений по операциям.",
		}, []string{"op"}),
		pubRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_publish_rejected_total",
			Help: "Публикации доверенного маршрута pub, отвергнутые прикладным кодом, по арендатору и коду.",
		}, []string{"tenant", "code"}),
		pubAuthRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_publish_auth_refused_total",
			Help: "Публикации маршрута pub, не доказавшие права публиковать в найденного арендатора (4026), " +
				"по арендатору и причине (ADR-0075).",
		}, []string{"tenant", "reason"}),
		inputReject: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_client_input_rejected_total",
			Help: "Вход клиента, отвергнутый с прореженной записью в журнале, по причине.",
		}, []string{"reason"}),
		evicted: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_connections_evicted_total",
			Help: "Соединений вытеснено лимитом max_conn_per_channel (4029).",
		}),
		pongSkipped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bsetup_push_websocket_pongs_skipped_total",
			Help: "Незапрошенные pong WebSocket, пришедшие раньше срока продления меток присутствия (ADR-0055).",
		}),
		connRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_connections_refused_total",
			Help: "Подписки, отвергнутые пределом одновременных соединений (4029), по пределу: процесс или адрес (ADR-0056).",
		}, []string{"limit"}),
		rateLimited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_rate_limited_total",
			Help: "Запросы и кадры команд WebSocket, отвергнутые ограничителем частоты (4029), по классу маршрута: pub или sub (ADR-0018).",
		}, []string{"class"}),
		serverErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bsetup_push_http_server_errors_total",
			Help: "Записи журнала ошибок HTTP-сервера net/http по виду: TLS-рукопожатие, паника обработчика, приём соединения, прочие.",
		}, []string{"kind"}),
		busDups:       newBusDuplicates(),
		busGaps:       newBusSequenceGaps(),
		busRetries:    newBusRetries(),
		busUnsent:     newBusUnsent(),
		configReloads: newConfigReloads(),
		tlsReloads:    newTLSReloads(),
		tlsNotAfter:   newTLSNotAfter(),
	}

	m.registry.MustRegister(
		m.connections, m.published, m.untrustedOverflow, m.publishQueue, m.busQueue, m.catchUpTrim, m.delivered, m.storeOp,
		m.overflow, m.busBreaks, m.busDups, m.busGaps, m.busRetries, m.busUnsent, m.driverUp, m.driverErrors,
		m.tenantReject, m.protocolV5, m.targetReject, m.prefixUnknown, m.unparsable, m.websocketErrs, m.pubRefused,
		m.pubAuthRefused, m.inputReject, m.evicted, m.pongSkipped, m.connRefused, m.rateLimited, m.serverErrors,
		m.configReloads, m.tlsReloads, m.tlsNotAfter,
		// Горутины, память и файловые дескрипторы процесса. Свой реестр их не
		// отдаёт, пока коллекторы не заведены явно, а процессу с десятью
		// тысячами соединений (NFR-23) эти показатели нужны.
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m.declareKnownLabels()
	return m
}

// declareKnownLabels заводит нулями серии, метки которых известны заранее.
// Серия, появляющаяся только с первым событием, ломает тревоги: rate() по
// отсутствующей серии не считается, и «ошибок не было» неотличимо от
// «процесс не отвечает».
func (m *Metrics) declareKnownLabels() {
	for _, transport := range []string{TransportWebSocket, TransportPolling} {
		m.connections.WithLabelValues(transport)
	}
	// Серий с меткой арендатора здесь нет: список арендаторов приходит из
	// конфигурации и базы, а метрики создаются до его загрузки, и такие серии
	// заводятся первой публикацией портала.
	for _, driver := range []string{DriverStore, DriverBus, DriverPresence} {
		m.driverUp.WithLabelValues(driver)
	}
	for _, reason := range []string{CatchUpLimit, CatchUpOverflow, CatchUpEvicted, CatchUpResync} {
		m.catchUpTrim.WithLabelValues(reason)
	}
	m.overflow.Add(0)
	m.busBreaks.Add(0)
	m.busDups.Add(0)
	m.busGaps.Add(0)
	m.busRetries.Add(0)
	for _, reason := range []string{BusUnsentOverflow, BusUnsentPanic, BusUnsentRefused, BusUnsentShutdown} {
		m.busUnsent.WithLabelValues(reason)
	}
	m.protocolV5.Add(0)
	m.targetReject.Add(0)
	m.prefixUnknown.Add(0)
	for _, reason := range []string{UnparsableMethod, UnparsableTarget, UnparsableConnect} {
		m.unparsable.WithLabelValues(reason)
	}
	for _, reason := range []string{
		InputTextFrame, InputNoPublicChannel, InputCursor, InputBodyTooLarge, InputBodyTimeout, InputPprofForbidden,
	} {
		m.inputReject.WithLabelValues(reason)
	}
	m.evicted.Add(0)
	m.pongSkipped.Add(0)
	for _, limit := range []string{LimitProcess, LimitAddr} {
		m.connRefused.WithLabelValues(limit)
	}
	for _, class := range []push.RateClass{push.RatePub, push.RateSub} {
		m.rateLimited.WithLabelValues(class.String())
	}
	for _, kind := range []string{ServerErrorTLSHandshake, ServerErrorPanic, ServerErrorAccept, ServerErrorOther} {
		m.serverErrors.WithLabelValues(kind)
	}
	for _, result := range []string{ReloadApplied, ReloadRefused} {
		m.configReloads.WithLabelValues(result)
		m.tlsReloads.WithLabelValues(result)
	}
}

// Handler — обработчик /metrics над собственным реестром процесса. Сам реестр
// наружу не отдаётся: снаружи виден только его вывод по HTTP.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

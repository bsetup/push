package stats

import "strconv"

// События транспорта и драйверов: живые соединения, отказы запросов на входе,
// отказы WebSocket, доступность и отказы драйверов портов, разрывы шины.

// Значения метки transport у bsetup_push_connections. Строки, а не типы:
// метка уходит в выдачу как есть, и второе представление ей не нужно.
const (
	TransportWebSocket = "websocket"
	TransportPolling   = "longpoll"
)

// Значения метки reason у bsetup_push_request_unparsable_total: метод, которого
// не принял бы разборщик Node, байт вне ASCII в request-target, CONNECT.
const (
	UnparsableMethod  = "method"
	UnparsableTarget  = "target"
	UnparsableConnect = "connect"
)

// Значения метки reason у bsetup_push_client_input_rejected_total: вход
// клиента, отвергнутый с прореженной записью в журнале, — кадр вне
// binaryMode, /rest/ без публичного канала (4012), неразобранный курсор mid,
// тело больше max_payload (413), тело, не дочитанное в срок (408), и запрос к
// pprof с адреса вне observability.pprof_allow (403).
const (
	InputTextFrame       = "text_frame"
	InputNoPublicChannel = "no_public_channel"
	InputCursor          = "cursor"
	InputBodyTooLarge    = "body_too_large"
	InputBodyTimeout     = "body_timeout"
	InputPprofForbidden  = "pprof_forbidden"
)

// Значения метки limit у bsetup_push_connections_refused_total: какой предел
// соединений подписки отверг подключение — процесса или адреса клиента
// (ADR-0056).
const (
	LimitProcess = "process"
	LimitAddr    = "addr"
)

// Значения метки driver: три порта и источник арендаторов. Последний портом не
// является, но отказывает так же молча, как и они (NFR-13).
const (
	DriverStore    = "store"
	DriverBus      = "bus"
	DriverPresence = "presence"
	DriverTenants  = "tenants"
)

// ConnectionOpened и ConnectionClosed ведут живые соединения по транспортам.
func (m *Metrics) ConnectionOpened(transport string) { m.connections.WithLabelValues(transport).Inc() }
func (m *Metrics) ConnectionClosed(transport string) { m.connections.WithLabelValues(transport).Dec() }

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
// что иначе оставалось бы только записью в логе (NFR-13).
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

// TenantPrefixUnknown считает запросы с префиксом пути, похожим на id
// арендатора, которого нет в снимке, при остатке-маршруте (ADR-0078).
func (m *Metrics) TenantPrefixUnknown() { m.prefixUnknown.Inc() }

// RequestUnparsable считает запросы, отвергнутые сторожем разборщика: их Node
// не принял бы вовсе (docs/compatibility.md §1.2).
func (m *Metrics) RequestUnparsable(reason string) { m.unparsable.WithLabelValues(reason).Inc() }

// PublicationRefused считает публикации доверенного маршрута pub, отвергнутые
// прикладным кодом: PHP код ответа не читает, и потеря сообщения портала видна
// только здесь и в журнале (NFR-13).
func (m *Metrics) PublicationRefused(tenant string, code int) {
	m.pubRefused.WithLabelValues(tenant, strconv.Itoa(code)).Inc()
}

// PublishAuthRefused считает публикации маршрута pub, не доказавшие права
// публиковать в найденного арендатора (4026): портал код ответа не читает, и
// потерянную публикацию видно только здесь и в журнале (ADR-0075). Причина —
// значение tenant.RefusalReason, набор закрыт.
func (m *Metrics) PublishAuthRefused(tenant, reason string) {
	m.pubAuthRefused.WithLabelValues(tenant, reason).Inc()
}

// ClientInputRejected считает вход клиента, отвергнутый с прореженной записью
// в журнале: запись — одна на окно, а событие — каждое (NFR-13, NFR-14).
func (m *Metrics) ClientInputRejected(reason string) { m.inputReject.WithLabelValues(reason).Inc() }

// ConnectionEvicted считает соединения, вытесненные лимитом
// max_conn_per_channel (FR-35): запись об этом прореживается по арендатору.
func (m *Metrics) ConnectionEvicted() { m.evicted.Inc() }

// PongSkipped считает незапрошенные pong WebSocket, не продлившие метки
// присутствия: пришли раньше срока продления (ADR-0055).
func (m *Metrics) PongSkipped() { m.pongSkipped.Inc() }

// ConnectionRefused считает подписки, отвергнутые пределом соединений
// процесса или адреса клиента (ADR-0056): запись об этом прореживается по
// пределу, а счётчик видит каждый отказ.
func (m *Metrics) ConnectionRefused(limit string) { m.connRefused.WithLabelValues(limit).Inc() }

// RateLimited считает запросы и кадры команд WebSocket, отвергнутые
// ограничителем частоты, по классу маршрута — строке push.RateClass: запись об
// этом прореживается, а счётчик видит каждый отказ (ADR-0018, ADR-0058).
func (m *Metrics) RateLimited(class string) { m.rateLimited.WithLabelValues(class).Inc() }

// WebSocketFailed считает отказы WebSocket-соединения по операциям: апгрейд,
// запись кадра, отправка кадра закрытия, сборка ответа.
func (m *Metrics) WebSocketFailed(op string) { m.websocketErrs.WithLabelValues(op).Inc() }

// Значения метки kind у bsetup_push_http_server_errors_total: запись журнала
// ошибок самой net/http, а не обработчика, — оборванное или чужое
// TLS-рукопожатие (сканер, клиент открытым текстом), паника обработчика, отказ
// приёма соединения (кончились дескрипторы) и прочие.
const (
	ServerErrorTLSHandshake = "tls_handshake"
	ServerErrorPanic        = "panic"
	ServerErrorAccept       = "accept"
	ServerErrorOther        = "other"
)

// HTTPServerFailed считает записи журнала ошибок HTTP-сервера (ErrorLog
// net/http) по виду: запись прореживается, а счётчик видит каждую.
func (m *Metrics) HTTPServerFailed(kind string) { m.serverErrors.WithLabelValues(kind).Inc() }

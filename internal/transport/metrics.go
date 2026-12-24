package transport

// Значения метки transport у метрики живых соединений. Строки повторяют
// константы internal/stats: импортировать их оттуда нельзя, stats импортирует
// push, а транспорт не должен зависеть от статистики ради двух литералов.
// Совпадение множеств проверяет TestMetricLabelValuesAgreeAcrossPackages в
// internal/app; метка описана в site/content/docs/deployment/monitoring.md.
const (
	TransportWebSocket = "websocket"
	TransportPolling   = "longpoll"
)

// Значения метки op у счётчика отказов WebSocket. Стадии соединения, на которых
// отказ виден только процессу: клиенту на них либо уже ответила библиотека, либо
// отвечать некому.
const (
	wsOpUpgrade = "upgrade"
	wsOpWrite   = "write"
	wsOpClose   = "close"
	wsOpEncode  = "encode"
	wsOpTooBig  = "too_big"
)

// Значения метки reason ряда bsetup_push_client_input_rejected_total
// (site/content/docs/deployment/monitoring.md): вход клиента отвергнут без кода в ответе или без
// ответа. Запись о таком отказе прореживается, и каждое событие видно только
// в счётчике. Строки повторяют константы internal/stats, совпадение держит
// TestMetricLabelValuesAgreeAcrossPackages.
const (
	// InputTextFrame — кадр клиента вне binaryMode: не обрабатывается.
	InputTextFrame = "text_frame"
	// InputNoPublicChannel — /rest/ без публичного канала соединения (4012).
	InputNoPublicChannel = "no_public_channel"
	// InputCursor — курсор mid не разобран: подписка обслуживается без него.
	InputCursor = "cursor"
	// InputBodyTooLarge — тело запроса больше max_payload: 413.
	InputBodyTooLarge = "body_too_large"
	// InputBodyTimeout — тело не дочитано за read_body_timeout: 408.
	InputBodyTimeout = "body_timeout"
)

// Metrics — наблюдаемость транспорта глазами транспорта. Отдельный интерфейс от
// Counters, хотя часть событий у них общая: Counters ведут запись процесса во
// внутреннем реестре, которую читают другие процессы и inspect, а Metrics —
// эксплуатационные ряды, и склеенные в один интерфейс они означали бы, что
// правка одного потребителя тянет за собой второго. Объявлен здесь, у
// потребителя (NFR-08).
type Metrics interface {
	// ConnectionOpened и ConnectionClosed ведут живые соединения по
	// транспортам: TransportWebSocket или TransportPolling.
	ConnectionOpened(transport string)
	ConnectionClosed(transport string)

	// TenantRejected считает отказ определения арендатора по коду — 4025 или
	// 4036 (FR-45).
	TenantRejected(code int)

	// ProtocolV5Rejected считает запрос, отклонённый по признакам пятой версии
	// протокола (ADR-0011).
	ProtocolV5Rejected()

	// TargetRejected считает запрос, отвергнутый роутером за неканонический
	// request-target (ADR-0033).
	TargetRejected()

	// TenantPrefixUnknown считает запрос с префиксом пути, похожим на id
	// арендатора, которого нет в снимке, при остатке, нашедшем бы маршрут
	// (ADR-0078): ответ ему обычный, 404, и опечатка в адресе портала иначе
	// молчала бы.
	TenantPrefixUnknown()

	// RequestUnparsable считает запрос, которого не разобрал бы Node, с
	// причиной: UnparsableMethod, UnparsableTarget или UnparsableConnect.
	RequestUnparsable(reason string)

	// WebSocketFailed считает отказ соединения на названной стадии.
	WebSocketFailed(op string)

	// PublicationRefused считает публикацию доверенного маршрута pub,
	// отвергнутую прикладным кодом (4010, 4013–4021): у портала это потеря
	// сообщения, о которой PHP не узнает (NFR-13).
	PublicationRefused(tenant string, code int)

	// PublishAuthRefused считает публикацию маршрута pub, не доказавшую права
	// публиковать в найденного арендатора (4026), по арендатору и причине —
	// значению tenant.RefusalReason (ADR-0075).
	PublishAuthRefused(tenant, reason string)

	// ClientInputRejected считает вход клиента, отвергнутый с прореженной
	// записью в журнале, по причине — одному из значений Input*.
	ClientInputRejected(reason string)

	// PongSkipped считает pong WebSocket, не продливший метки присутствия:
	// незапрошенный и раньше срока продления (ADR-0055). Это не отказ: RFC
	// 6455 такие pong допускает, поэтому записи в журнале нет.
	PongSkipped()

	// ConnectionRefused считает подписку, отвергнутую пределом соединений
	// (4029), по пределу — LimitProcess или LimitAddr (ADR-0056).
	ConnectionRefused(limit string)

	// RateLimited считает запрос или кадр команды WebSocket, отвергнутый
	// ограничителем частоты (4029), по классу маршрута — "pub" или "sub",
	// строке push.RateClass (ADR-0018, ADR-0058).
	RateLimited(class string)
}

// nopMetrics — метрики на случай, когда их нет: транспорт собирается и без
// них, а вызов через nil-интерфейс паниковал бы.
type nopMetrics struct{}

func (nopMetrics) ConnectionOpened(string)           {}
func (nopMetrics) ConnectionClosed(string)           {}
func (nopMetrics) TenantRejected(int)                {}
func (nopMetrics) ProtocolV5Rejected()               {}
func (nopMetrics) TargetRejected()                   {}
func (nopMetrics) TenantPrefixUnknown()              {}
func (nopMetrics) RequestUnparsable(string)          {}
func (nopMetrics) WebSocketFailed(string)            {}
func (nopMetrics) PublicationRefused(string, int)    {}
func (nopMetrics) PublishAuthRefused(string, string) {}
func (nopMetrics) ClientInputRejected(string)        {}
func (nopMetrics) PongSkipped()                      {}
func (nopMetrics) ConnectionRefused(string)          {}
func (nopMetrics) RateLimited(string)                {}

package stats

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scrape снимает метрики так же, как Prometheus: через обработчик, который
// процесс вешает на /metrics. Контракт — выдача /metrics; внутреннее состояние
// коллекторов тест не читает.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equalf(t, http.StatusOK, rec.Code, "снятие метрик обязано отвечать 200, получено %d", rec.Code)
	return rec.Body.String()
}

// Выдача /metrics несёт категории NFR-16 (соединения по транспортам, публикации
// и доставки, задержки операций хранилища, переполнения буферов писателей,
// разрывы шины, отказы драйверов) и серии отказов, у которых иначе был бы
// только лог (NFR-13).
func TestMetricsCoverEveryCategoryOfNFR16(t *testing.T) {
	m := NewMetrics()

	m.ConnectionOpened(TransportWebSocket)
	m.ConnectionOpened(TransportPolling)
	m.ConnectionClosed(TransportPolling)
	for _, result := range []string{PublishOK, PublishError, PublishOverflow, PublishUnknown} {
		m.Published("portal-a", result)
	}
	m.UntrustedOverflow("portal-a")
	m.Delivered("portal-a", 3)
	m.PublishQueue("portal-a", 7)
	m.BusQueue("portal-a", 5)
	m.CatchUpTruncated(CatchUpLimit)
	m.StoreOp(StoreOpCommit, 5*time.Millisecond)
	m.WriterOverflow()
	m.BusDisconnected()
	m.BusDuplicate()
	m.BusSequenceGap()
	m.BusRetried()
	m.BusUnsent(BusUnsentShutdown, 3)
	m.DriverUp(DriverStore, true)
	m.DriverUp(DriverBus, false)
	m.DriverFailed(DriverPresence, "touch")
	m.TenantRejected(4036)
	m.ProtocolV5Rejected()
	m.TargetRejected()
	m.TenantPrefixUnknown()
	m.RequestUnparsable(UnparsableConnect)
	m.WebSocketFailed("upgrade")
	m.PublicationRefused("portal-a", 4016)
	m.PublishAuthRefused("portal-a", "wrong_password")
	m.ClientInputRejected(InputCursor)
	m.ConnectionEvicted()
	m.PongSkipped()
	m.ConnectionRefused(LimitAddr)
	m.RateLimited("sub")
	m.ConfigReloaded(ReloadRefused)
	m.TLSReloaded(ReloadRefused)
	m.TLSCertNotAfter("0.0.0.0:443", time.Unix(1800000000, 0))
	m.HTTPServerFailed(ServerErrorTLSHandshake)

	body := scrape(t, m)

	for _, want := range []string{
		`bsetup_push_connections{transport="websocket"} 1`,
		`bsetup_push_connections{transport="longpoll"} 0`,
		`bsetup_push_publish_total{result="ok",tenant="portal-a"} 1`,
		`bsetup_push_publish_total{result="error",tenant="portal-a"} 1`,
		`bsetup_push_publish_total{result="overflow",tenant="portal-a"} 1`,
		`bsetup_push_publish_total{result="unknown",tenant="portal-a"} 1`,
		// Отказ квоты недоверенных ядро считает двумя сериями (ADR-0054): overflow
		// выше — от Published, эта — от UntrustedOverflow и overflow не меняет.
		`bsetup_push_publish_untrusted_overflow_total{tenant="portal-a"} 1`,
		`bsetup_push_delivered_total{tenant="portal-a"} 3`,
		`bsetup_push_publish_queue_messages{tenant="portal-a"} 7`,
		`bsetup_push_bus_queue_messages{tenant="portal-a"} 5`,
		`bsetup_push_catchup_truncated_total{reason="limit"} 1`,
		`bsetup_push_catchup_truncated_total{reason="overflow"} 0`,
		`bsetup_push_store_op_duration_seconds_count{op="commit"} 1`,
		`bsetup_push_writer_buffer_overflow_total 1`,
		`bsetup_push_bus_disconnect_total 1`,
		`bsetup_push_bus_duplicates_total 1`,
		`bsetup_push_bus_sequence_gaps_total 1`,
		`bsetup_push_bus_publish_retries_total 1`,
		`bsetup_push_bus_unsent_total{reason="shutdown"} 3`,
		`bsetup_push_bus_unsent_total{reason="overflow"} 0`,
		`bsetup_push_driver_up{driver="store"} 1`,
		`bsetup_push_driver_up{driver="bus"} 0`,
		`bsetup_push_driver_errors_total{driver="presence",op="touch"} 1`,
		`bsetup_push_tenant_rejected_total{code="4036"} 1`,
		`bsetup_push_protocol_v5_rejected_total 1`,
		`bsetup_push_request_target_rejected_total 1`,
		`bsetup_push_tenant_prefix_unknown_total 1`,
		`bsetup_push_request_unparsable_total{reason="connect"} 1`,
		`bsetup_push_request_unparsable_total{reason="method"} 0`,
		`bsetup_push_websocket_errors_total{op="upgrade"} 1`,
		`bsetup_push_publish_rejected_total{code="4016",tenant="portal-a"} 1`,
		`bsetup_push_publish_auth_refused_total{reason="wrong_password",tenant="portal-a"} 1`,
		`bsetup_push_client_input_rejected_total{reason="cursor"} 1`,
		`bsetup_push_client_input_rejected_total{reason="text_frame"} 0`,
		`bsetup_push_connections_evicted_total 1`,
		`bsetup_push_websocket_pongs_skipped_total 1`,
		`bsetup_push_connections_refused_total{limit="addr"} 1`,
		`bsetup_push_connections_refused_total{limit="process"} 0`,
		`bsetup_push_rate_limited_total{class="sub"} 1`,
		`bsetup_push_rate_limited_total{class="pub"} 0`,
		`bsetup_push_http_server_errors_total{kind="tls_handshake"} 1`,
		`bsetup_push_http_server_errors_total{kind="panic"} 0`,
		`bsetup_push_config_reloads_total{result="refused"} 1`,
		`bsetup_push_config_reloads_total{result="applied"} 0`,
		`bsetup_push_tls_reloads_total{result="refused"} 1`,
		`bsetup_push_tls_reloads_total{result="applied"} 0`,
		`bsetup_push_tls_cert_not_after_seconds{listener="0.0.0.0:443"} 1.8e+09`,
	} {
		assert.Containsf(t, body, want, "выдача /metrics обязана содержать серию %q, получено:\n%s", want, body)
	}
}

// Серия, появляющаяся только после первого события, ломает тревоги: rate() по
// отсутствующей серии не считается, и «ошибок не было» неотличимо от «серии
// нет». Метки, известные заранее, заводятся при сборке нулями.
func TestMetricsDeclareKnownLabelsBeforeFirstEvent(t *testing.T) {
	body := scrape(t, NewMetrics())

	for _, want := range []string{
		`bsetup_push_connections{transport="websocket"} 0`,
		`bsetup_push_connections{transport="longpoll"} 0`,
		`bsetup_push_writer_buffer_overflow_total 0`,
		`bsetup_push_bus_disconnect_total 0`,
		`bsetup_push_bus_duplicates_total 0`,
		`bsetup_push_bus_sequence_gaps_total 0`,
		`bsetup_push_bus_publish_retries_total 0`,
		`bsetup_push_bus_unsent_total{reason="overflow"} 0`,
		`bsetup_push_bus_unsent_total{reason="panic"} 0`,
		`bsetup_push_bus_unsent_total{reason="refused"} 0`,
		`bsetup_push_bus_unsent_total{reason="shutdown"} 0`,
		`bsetup_push_protocol_v5_rejected_total 0`,
		`bsetup_push_request_target_rejected_total 0`,
		`bsetup_push_tenant_prefix_unknown_total 0`,
		`bsetup_push_request_unparsable_total{reason="method"} 0`,
		`bsetup_push_request_unparsable_total{reason="target"} 0`,
		`bsetup_push_request_unparsable_total{reason="connect"} 0`,
		`bsetup_push_driver_up{driver="store"} 0`,
		`bsetup_push_driver_up{driver="bus"} 0`,
		`bsetup_push_driver_up{driver="presence"} 0`,
		`bsetup_push_catchup_truncated_total{reason="limit"} 0`,
		`bsetup_push_catchup_truncated_total{reason="overflow"} 0`,
		`bsetup_push_catchup_truncated_total{reason="evicted"} 0`,
		`bsetup_push_catchup_truncated_total{reason="resync"} 0`,
		`bsetup_push_client_input_rejected_total{reason="text_frame"} 0`,
		`bsetup_push_client_input_rejected_total{reason="no_public_channel"} 0`,
		`bsetup_push_client_input_rejected_total{reason="cursor"} 0`,
		`bsetup_push_client_input_rejected_total{reason="body_too_large"} 0`,
		`bsetup_push_client_input_rejected_total{reason="body_timeout"} 0`,
		`bsetup_push_client_input_rejected_total{reason="pprof_forbidden"} 0`,
		`bsetup_push_connections_evicted_total 0`,
		`bsetup_push_websocket_pongs_skipped_total 0`,
		`bsetup_push_connections_refused_total{limit="process"} 0`,
		`bsetup_push_connections_refused_total{limit="addr"} 0`,
		`bsetup_push_rate_limited_total{class="pub"} 0`,
		`bsetup_push_rate_limited_total{class="sub"} 0`,
		`bsetup_push_http_server_errors_total{kind="tls_handshake"} 0`,
		`bsetup_push_http_server_errors_total{kind="panic"} 0`,
		`bsetup_push_http_server_errors_total{kind="accept"} 0`,
		`bsetup_push_http_server_errors_total{kind="other"} 0`,
		`bsetup_push_config_reloads_total{result="applied"} 0`,
		`bsetup_push_config_reloads_total{result="refused"} 0`,
		`bsetup_push_tls_reloads_total{result="applied"} 0`,
		`bsetup_push_tls_reloads_total{result="refused"} 0`,
	} {
		assert.Containsf(t, body, want, "серия %q обязана существовать до первого события, получено:\n%s", want, body)
	}
}

// driver_up отражает последнюю проверку: восстановившийся драйвер снова
// считается доступным.
func TestMetricsDriverUpFollowsLastProbe(t *testing.T) {
	m := NewMetrics()

	m.DriverUp(DriverStore, false)
	m.DriverUp(DriverStore, true)

	assert.Containsf(t, scrape(t, m), `bsetup_push_driver_up{driver="store"} 1`,
		"восстановившийся драйвер обязан снова считаться доступным")
}

// Закрытие соединения уменьшает connections: метрика показывает живые
// соединения, а не число подключений за всё время работы процесса.
func TestMetricsConnectionsFallOnClose(t *testing.T) {
	m := NewMetrics()

	m.ConnectionOpened(TransportWebSocket)
	m.ConnectionOpened(TransportWebSocket)
	m.ConnectionClosed(TransportWebSocket)

	assert.Containsf(t, scrape(t, m), `bsetup_push_connections{transport="websocket"} 1`,
		"закрытое соединение обязано уходить из счёта живых")
}

// Выдача несёт метрики процесса, горутины и память: держателю десяти тысяч
// соединений (NFR-23) они нужнее прикладных счётчиков, а собственный реестр
// Prometheus их не отдаёт, пока коллекторы не заведены явно.
func TestMetricsExposeRuntimeCollectors(t *testing.T) {
	body := scrape(t, NewMetrics())

	assert.Containsf(t, body, "go_goroutines", "выдача обязана нести число горутин процесса")
	assert.Containsf(t, body, "go_memstats_alloc_bytes", "выдача обязана нести память процесса")
}

package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
)

// Значение метки метрики выписано дважды: в stats, где метрики живут, и в push
// или transport, где происходит событие. Общий источник констант замкнул бы
// импорт в цикл, потому что stats импортирует push (docs/development/style.md §4).
// Разъезд значений виден только на дашборде, где серия раздваивается, поэтому
// его ловит тест в единственном пакете, который видит все три.
func TestMetricLabelValuesAgreeAcrossPackages(t *testing.T) {
	assert.Equalf(t, stats.TransportWebSocket, transport.TransportWebSocket,
		"метка транспорта websocket обязана совпадать в stats и transport")
	assert.Equalf(t, stats.TransportPolling, transport.TransportPolling,
		"метка транспорта longpoll обязана совпадать в stats и transport")
	for _, pair := range []struct{ inStats, inTransport string }{
		{stats.UnparsableMethod, transport.UnparsableMethod},
		{stats.UnparsableTarget, transport.UnparsableTarget},
		{stats.UnparsableConnect, transport.UnparsableConnect},
		{stats.InputTextFrame, transport.InputTextFrame},
		{stats.InputNoPublicChannel, transport.InputNoPublicChannel},
		{stats.InputCursor, transport.InputCursor},
		{stats.InputBodyTooLarge, transport.InputBodyTooLarge},
		{stats.InputBodyTimeout, transport.InputBodyTimeout},
		{stats.LimitProcess, transport.LimitProcess},
		{stats.LimitAddr, transport.LimitAddr},
	} {
		assert.Equalf(t, pair.inStats, pair.inTransport,
			"метка %q обязана совпадать в stats и transport", pair.inStats)
	}

	for _, pair := range []struct{ inStats, inPush string }{
		{stats.StoreOpCommit, push.StoreOpCommit},
		{stats.StoreOpSince, push.StoreOpSince},
		{stats.StoreOpLastID, push.StoreOpLastID},
		{stats.DriverStore, push.DriverStore},
		{stats.DriverBus, push.DriverBus},
		{stats.DriverPresence, push.DriverPresence},
		{stats.PublishOK, push.PublishOK},
		{stats.PublishError, push.PublishError},
		{stats.PublishOverflow, push.PublishOverflow},
		{stats.PublishUnknown, push.PublishUnknown},
		{stats.CatchUpLimit, push.CatchUpLimit},
		{stats.CatchUpOverflow, push.CatchUpOverflow},
		{stats.CatchUpEvicted, push.CatchUpEvicted},
		{stats.CatchUpResync, push.CatchUpResync},
		{stats.BusUnsentOverflow, push.BusUnsentOverflow},
		{stats.BusUnsentPanic, push.BusUnsentPanic},
		{stats.BusUnsentRefused, push.BusUnsentRefused},
		{stats.BusUnsentShutdown, push.BusUnsentShutdown},
	} {
		assert.Equalf(t, pair.inStats, pair.inPush,
			"метка %q обязана совпадать в stats и push", pair.inStats)
	}
}

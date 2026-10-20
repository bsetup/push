package app

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"bsetup-push/internal/push"
	"bsetup-push/internal/stats"
	"bsetup-push/internal/transport"
)

// Значения меток метрик выписаны трижды — в stats, где метрики живут, и в push
// и transport, где события происходят. Иначе нельзя: stats импортирует push, и
// общий источник констант замкнул бы импорт в цикл (NFR-08). Разъезд этих строк
// виден только на дашборде — серия просто раздваивается, — поэтому его ловит
// тест здесь, в единственном пакете, который видит все три.
func TestMetricLabelValuesAgreeAcrossPackages(t *testing.T) {
	assert.Equalf(t, stats.TransportWebSocket, transport.TransportWebSocket,
		"метка транспорта websocket обязана совпадать в stats и transport")
	assert.Equalf(t, stats.TransportPolling, transport.TransportPolling,
		"метка транспорта longpoll обязана совпадать в stats и transport")

	for _, pair := range []struct{ inStats, inPush string }{
		{stats.StoreOpNextID, push.StoreOpNextID},
		{stats.StoreOpAppend, push.StoreOpAppend},
		{stats.StoreOpSince, push.StoreOpSince},
		{stats.StoreOpLastID, push.StoreOpLastID},
		{stats.DriverStore, push.DriverStore},
		{stats.DriverBus, push.DriverBus},
		{stats.DriverPresence, push.DriverPresence},
		{stats.PublishOK, push.PublishOK},
		{stats.PublishError, push.PublishError},
		{stats.PublishOverflow, push.PublishOverflow},
		{stats.PublishUnstored, push.PublishUnstored},
		{stats.PublishUnknown, push.PublishUnknown},
		{stats.CatchUpLimit, push.CatchUpLimit},
		{stats.CatchUpOverflow, push.CatchUpOverflow},
		{stats.CatchUpEvicted, push.CatchUpEvicted},
	} {
		assert.Equalf(t, pair.inStats, pair.inPush,
			"метка %q обязана совпадать в stats и push", pair.inStats)
	}
}

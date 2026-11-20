package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// limits.max_connections доходит от конфигурации до транспорта (ADR-0056):
// WebSocket занимает единственное место процесса, и опрос того же процесса
// получает 4029 → HTTP 429 сразу, не дожидаясь срока long-polling
// (transport.defaultPollTimeout); отказ считает метрика процесса.
func TestRunAppliesConnectionLimitFromConfig(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Limits.MaxConnections = 1
	cfg.Server.ShutdownDelay = config.Duration(0)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")
	conn := dialSubscriber(t, out, address)

	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		"http://"+address+"/bitrix/sub/?CHANNEL_ID="+parkedChannel,
		nil,
	)
	require.NoErrorf(t, err, "запрос опроса обязан собираться")
	resp, err := testClient(t).Do(req)
	require.NoErrorf(t, err, "опрос сверх предела обязан получить ответ сразу, а не парковаться")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equalf(t, http.StatusTooManyRequests, resp.StatusCode, "единственное место занято WebSocket — 4029 → HTTP 429")
	assert.Equalf(t, "4029: Too many connections", string(body), "тело отказа — «<код>: <текст>» дословно")
	metrics := observabilityAddress(t, out)
	assert.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections_refused_total{limit="process"} 1`)
	}, 3*time.Second, 5*time.Millisecond, "отказ обязан считаться метрикой процесса")

	_ = conn.CloseNow()
	cancel()
	require.NoError(t, waitDone(t, done))
}

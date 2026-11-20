package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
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

// limits.online_ttl доходит от конфигурации до транспорта (ADR-0079): ping
// идёт раз в online_ttl, когда тот короче transport.defaultPingInterval. Срок
// задан в собранной конфигурации мимо валидатора: с его границей
// config.MinOnlineTTL первого ping пришлось бы ждать десятки секунд.
func TestRunPingsWebSocketEveryOnlineTTL(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Limits.OnlineTTL = config.Duration(200 * time.Millisecond)
	cfg.Server.ShutdownDelay = config.Duration(0)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	address, _ := logRecord(t, out.String(), "слушатель поднят")["address"].(string)
	require.NotEmptyf(t, address, "запись о слушателе обязана нести фактический адрес")

	var pings atomic.Int32
	conn, resp, err := websocket.Dial(t.Context(), "ws://"+address+"/bitrix/subws/?CHANNEL_ID="+parkedChannel,
		&websocket.DialOptions{OnPingReceived: func(context.Context, []byte) bool {
			pings.Add(1)
			return true
		}})
	require.NoErrorf(t, err, "апгрейд обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	// Ping клиент библиотеки разбирает только в цикле чтения.
	go func() {
		for {
			if _, _, err := conn.Read(t.Context()); err != nil {
				return
			}
		}
	}()

	require.Eventuallyf(t, func() bool { return pings.Load() >= 2 }, 3*time.Second, 5*time.Millisecond,
		"при online_ttl = %s ping обязан идти раз в online_ttl, а не раз в две минуты", cfg.Limits.OnlineTTL)

	_ = conn.CloseNow()
	cancel()
	require.NoError(t, waitDone(t, done))
}

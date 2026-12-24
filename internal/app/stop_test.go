package app

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
	"bsetup-push/internal/push"
)

func routeAddress(t *testing.T, out *syncBuffer, route string) string {
	t.Helper()
	for _, rec := range logRecords(t, out.String(), "слушатель поднят") {
		for _, r := range stringsOf(rec["routes"]) {
			if r == route {
				address, _ := rec["address"].(string)
				return address
			}
		}
	}
	t.Fatalf("в журнале нет слушателя с маршрутом %q: %s", route, out.String())
	return ""
}

// Условия Eventually исполняются вне горутины теста и не делают утверждений.
func metricsText(address string) string {
	resp, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// Ответ 101 предшествует регистрации; остановка без ожидания гоняется с ней.
func dialSubscriber(t *testing.T, out *syncBuffer, address string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.Dial(t.Context(), "ws://"+address+"/bitrix/subws/?CHANNEL_ID="+parkedChannel, nil)
	require.NoErrorf(t, err, "апгрейд обязан проходить")
	require.Equalf(t, http.StatusSwitchingProtocols, resp.StatusCode, "апгрейд отвечает 101")
	t.Cleanup(func() { _ = conn.CloseNow() })

	metrics := observabilityAddress(t, out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections{transport="websocket"} 1`)
	}, 3*time.Second, 5*time.Millisecond, "подписка обязана встать в реестр")
	return conn
}

func TestPublishListenerStaysOpenThroughShutdownDelay(t *testing.T) {
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Listeners = append(cfg.Listeners, config.Listener{Address: "127.0.0.1:0", Routes: []string{config.RoutePub}})
	cfg.Server.ShutdownDelay = config.Duration(time.Second)

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	sub := routeAddress(t, out, config.RouteSub)
	pub := routeAddress(t, out, config.RoutePub)
	conn := dialSubscriber(t, out, sub)

	cancel()

	readCtx, stopRead := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopRead()
	_, frame, err := conn.Read(readCtx)
	require.NoErrorf(t, err, "предупреждение обязано прийти")
	require.Containsf(t, string(frame), "SERVER_RESTART", "первым приходит предупреждение, получено %q", string(frame))

	require.Eventuallyf(t, func() bool {
		resp, dialErr := http.Get("http://" + sub + "/bitrix/sub/")
		if dialErr != nil {
			return true
		}
		_ = resp.Body.Close()
		return false
	}, time.Second, 10*time.Millisecond, "слушатель подписки закрывается первым делом")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+pub+"/bitrix/pub/?CHANNEL_ID=aa000000000000000000000000000001", strings.NewReader(`{"n":"в паузе"}`))
	require.NoErrorf(t, err, "запрос публикации обязан собираться")
	resp, err := testClient(t).Do(req)
	require.NoErrorf(t, err, "публикация в паузе остановки обязана быть принята, а не упереться в закрытый порт")
	require.NoError(t, resp.Body.Close())
	assert.Equalf(t, http.StatusOK, resp.StatusCode, "публикация в паузе подтверждается как обычно")

	_, frame, err = conn.Read(readCtx)
	require.NoErrorf(t, err, "сообщение, опубликованное в паузе, обязано дойти до подписчика")
	assert.Containsf(t, string(frame), "в паузе", "до закрытия приходит сообщение паузы, получено %q", string(frame))

	_, _, err = conn.Read(readCtx)
	assert.Equalf(t, websocket.StatusGoingAway, websocket.CloseStatus(err), "после паузы — 1001: %v", err)
	require.NoError(t, waitDone(t, done))
}

// Общий файл SQLite позволяет прочитать реестр после завершения Run.
func TestShutdownRemovesProcessRecord(t *testing.T) {
	presencePath := filepath.Join(t.TempDir(), "presence.db")
	cfg := runConfig(t, "127.0.0.1:0")
	cfg.Presence = config.Driver{Name: config.DriverSQL, DSN: presencePath,
		OpTimeout: config.Duration(5 * time.Second), MaxOpenConns: 4}

	out := &syncBuffer{}
	done, cancel := startRun(cfg, nil, out)
	defer cancel()
	waitStarted(t, out)
	uid, _ := logRecord(t, out.String(), "процесс запущен")["uid"].(string)
	require.NotEmptyf(t, uid, "запись о запуске называет uid процесса")

	pr := openPresence(t, presencePath)
	before, err := pr.Processes(t.Context())
	require.NoErrorf(t, err, "реестр процессов обязан читаться")
	require.Containsf(t, uids(before), uid, "работающий процесс обязан быть в реестре")

	cancel()
	require.NoError(t, waitDone(t, done))

	after, err := pr.Processes(t.Context())
	require.NoErrorf(t, err, "реестр процессов обязан читаться и после остановки")
	assert.NotContainsf(t, uids(after), uid,
		"штатно остановленный процесс обязан уйти из реестра сразу, а не через online_ttl, лог: %s", out.String())
}

func uids(list []push.ProcessStats) []string {
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, p.UID)
	}
	return out
}

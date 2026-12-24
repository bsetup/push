package app

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Новый портал — новый файл в tenants.d и SIGHUP: процесс начинает его
// обслуживать без перезапуска (FR-57).
func TestHangupAddsTenantWithoutRestart(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	require.Equalf(t, http.StatusBadRequest, p.publish("client-c"), "до перечитывания портал c неизвестен")
	p.write("tenants.d/c.toml", portalFile("c"))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, http.StatusOK, p.publish("client-c"), "портал из нового файла обслуживается тем же процессом")
	assert.Equalf(t, []string{"c"}, stringsOf(rec["added"]), "запись называет добавленного арендатора")
	assert.NotContainsf(t, p.out.String(), "остановка начата", "процесс не перезапускался: %s", p.out.String())
}

// Удалённый файл и enabled = false снимают арендаторов с обслуживания по
// SIGHUP; запись называет по id удалённого и изменённого.
func TestHangupRemovesAndDisablesTenant(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain, "tenants.d/a.toml", portalFile("a"),
		"tenants.d/b.toml", portalFile("b"), "tenants.d/c.toml", portalFile("c"))
	p.remove("tenants.d/c.toml")
	p.write("tenants.d/b.toml", portalFile("b")+"enabled = false\n")

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, http.StatusBadRequest, p.publish("client-c"), "удалённый арендатор получает 4036")
	assert.Equalf(t, http.StatusBadRequest, p.publish("client-b"), "выключенный арендатор получает 4036")
	assert.Equalf(t, http.StatusOK, p.publish("client-a"), "нетронутый арендатор обслуживается")
	assert.Equalf(t, []string{"c"}, stringsOf(rec["removed"]), "запись называет удалённого")
	assert.Equalf(t, []string{"b"}, stringsOf(rec["changed"]), "запись называет изменённого")
}

// Битый файл перечитывание отвергает целиком (ADR-0070, п. 7): действуют
// прежние арендаторы, а отказ виден записью error и счётчиком, потому что
// systemctl reload вернулся раньше и о нём не скажет (NFR-13).
func TestHangupWithBrokenFileKeepsTenantsAndCountsRefusal(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	p.write("tenants.d/b.toml", "[[tenant]\nid = \"b\"\n")

	rec := p.hangup()

	require.Equalf(t, reloadRefused, rec["msg"], "битый файл обязан отвергать перечитывание: %v", rec)
	assert.Equalf(t, "ERROR", rec["level"], "отказ перечитывания — запись error")
	assert.Containsf(t, rec["error"], "tenants.d/b.toml", "отказ называет битый файл: %v", rec)
	assert.Equalf(t, http.StatusOK, p.publish("client-b"), "арендатор битого файла обслуживается по прежнему набору")
	assert.Containsf(t, p.metric(), `bsetup_push_config_reloads_total{result="refused"} 1`, "отказ считается")
}

// Правка вне арендаторов перечитыванием не применяется (ADR-0070, п. 6):
// предупреждение называет разделы, которым нужен перезапуск. Арендаторы при
// этом применяются.
func TestHangupWarnsAboutSectionsNeedingRestart(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain, "tenants.d/a.toml", portalFile("a"),
		"tenants.d/b.toml", portalFile("b"))
	p.write("config.toml", strings.Replace(reloadMain, `level = "info"`, `level = "debug"`, 1)+
		"[limits]\nmax_payload = 2048\n", "tenants.d/c.toml", portalFile("c"))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "арендаторы обязаны применяться: %v", rec)
	warned := p.records(restartRequired)
	require.Lenf(t, warned, 1, "предупреждение «нужен перезапуск» обязано прийти, журнал: %s", p.out.String())
	assert.Equalf(t, []string{"limits", "log"}, stringsOf(warned[0]["sections"]), "предупреждение называет разделы")
	assert.Equalf(t, http.StatusOK, p.publish("client-c"), "арендаторы того же набора применены")
}

// SIGHUP во время остановки конфигурацию не перечитывает и процесс не убивает:
// остаётся запись warn (ADR-0070, п. 9).
func TestHangupDuringShutdownIsIgnored(t *testing.T) {
	main := strings.Replace(reloadMain, `shutdown_delay = "200ms"`, `shutdown_delay = "1s"`, 1)
	p := startReloadable(t, nil, "config.toml", main,
		"tenants.d/default.toml", "[[tenant]]\nid = \"default\"\nkey = \"k\"\n")
	// Подписчик держит паузу shutdown_delay: без него остановка закончилась
	// бы раньше, чем дошёл сигнал.
	dialSubscriber(t, p.out, routeAddress(t, p.out, config.RouteSub))
	p.cancel()
	require.Eventuallyf(t, func() bool { return strings.Contains(p.out.String(), "остановка начата") },
		3*time.Second, 5*time.Millisecond, "остановка обязана начаться")
	loads := p.loads.Load()

	p.hangups <- syscall.SIGHUP

	require.Eventuallyf(t, func() bool {
		return strings.Contains(p.out.String(), "SIGHUP во время остановки: конфигурация не перечитывается")
	}, 3*time.Second, 5*time.Millisecond, "SIGHUP во время остановки обязан оставить запись")
	assert.Equalf(t, loads, p.loads.Load(), "конфигурация во время остановки не загружается")
	require.NoErrorf(t, p.stop(), "остановка обязана завершиться штатно")
}

// Живая WebSocket-сессия удалённого арендатора доживает до переподключения с
// тем арендатором, с которым подключилась (ADR-0070, п. 11): перечитывание
// соединений не рвёт. Новое подключение видит новый набор сразу и получает
// отказ. Живую сессию находит остановка и предупреждает её SERVER_RESTART.
// После удаления остаются двое арендаторов: единственный обслуживал бы любой
// clientId (site/content/docs/compatibility/requests.md §4.4).
func TestLiveSessionOfRemovedTenantStaysUntilReconnect(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain, "tenants.d/a.toml", portalFile("a"),
		"tenants.d/b.toml", portalFile("b"), "tenants.d/c.toml", portalFile("c"))
	sub := routeAddress(t, p.out, config.RouteSub)
	url := "ws://" + sub + "/bitrix/subws/?CHANNEL_ID=" + parkedChannel + "&clientId=client-a"
	conn, _, err := websocket.Dial(t.Context(), url, nil)
	require.NoErrorf(t, err, "подписка арендатора a обязана подключаться")
	t.Cleanup(func() { _ = conn.CloseNow() })
	metrics := observabilityAddress(t, p.out)
	require.Eventuallyf(t, func() bool {
		return strings.Contains(metricsText(metrics), `bsetup_push_connections{transport="websocket"} 1`)
	}, 3*time.Second, 5*time.Millisecond, "подписка обязана встать в реестр")
	p.remove("tenants.d/a.toml")

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	again, resp, err := websocket.Dial(t.Context(), url, nil)
	if again != nil {
		_ = again.CloseNow()
	}
	require.Errorf(t, err, "новое подключение удалённого арендатора обязано отвергаться")
	assert.Equalf(t, http.StatusBadRequest, resp.StatusCode, "отказ — 4036 до апгрейда")
	p.cancel()
	readCtx, cancelRead := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRead()
	_, frame, err := conn.Read(readCtx)
	require.NoErrorf(t, err, "живая сессия удалённого арендатора обязана дожить до остановки")
	assert.Containsf(t, string(frame), "SERVER_RESTART", "живую сессию находит остановка, получено %q", string(frame))
}

// SIGHUP, пришедший во время старта, ждёт в буфере перехвата (см.
// catchHangups) и обрабатывается после старта: процесс, ещё не обслуживающий,
// конфигурацию не перечитывает. Тест проверяет момент самой загрузки, а не
// запись об итоге: запись пишется, когда перечитывание уже кончилось, и шла
// бы после «процесс запущен», даже начнись оно раньше слушателей. Запись
// «процесс запущен» придерживается, пока не начнётся загрузка или не выйдет
// срок: начнись перечитывание до неё, загрузка застала бы журнал без неё.
func TestStartupHangupIsHandledAfterStart(t *testing.T) {
	p := newReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	loaded := make(chan struct{})
	var startedFirst atomic.Bool
	p.onLoad = func(n int32) {
		if n == 2 {
			startedFirst.Store(strings.Contains(p.out.String(), "процесс запущен"))
			close(loaded)
		}
	}
	p.beforeWrite = func(record []byte) {
		if strings.Contains(string(record), "процесс запущен") {
			select {
			case <-loaded:
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	p.hangups <- syscall.SIGHUP

	p.start()

	select {
	case <-loaded:
	case <-time.After(3 * time.Second):
		t.Fatalf("SIGHUP старта обязан обработаться, журнал: %s", p.out.String())
	}
	assert.Truef(t, startedFirst.Load(), "загрузка по SIGHUP старта начинается, когда процесс уже запущен")
}

// Смена одного ключа — тоже изменение арендатора: запись называет его, хотя
// сам ключ в неё не попадает (NFR-22).
func TestHangupReportsKeyOnlyChange(t *testing.T) {
	p := startReloadable(t, nil, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"), "tenants.d/b.toml", portalFile("b"))
	p.write("tenants.d/b.toml", strings.Replace(portalFile("b"), `key = "k"`, `key = "сменённый-ключ"`, 1))

	rec := p.hangup()

	require.Equalf(t, reloadApplied, rec["msg"], "перечитывание обязано примениться: %v", rec)
	assert.Equalf(t, []string{"b"}, stringsOf(rec["changed"]), "арендатор со сменённым ключом — изменён")
	assert.NotContainsf(t, p.out.String(), "сменённый-ключ", "ключа в журнале нет")
}

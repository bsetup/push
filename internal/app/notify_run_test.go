package app

import (
	"bytes"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Уведомления systemd работающего процесса (NFR-31, ADR-0071) проверяются
// через Run: NOTIFY_SOCKET приходит в окружении процесса (Reload.Environ), как
// его даёт cmd/bsetup-pushd, а сокет «systemd» — notifySink.

// Уведомления, которые тесты сверяют дословно.
const (
	readyCleared   = "READY=1\nSTATUS="
	reloadingState = "RELOADING=1\nSTATUS=перечитывание конфигурации"
	refusedStatus  = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы; причина — в журнале"

	pairRefusedStatus = "пара TLS не перечитана, действует прежняя; причина — в журнале"
	bothRefusedStatus = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы; " +
		"пара TLS не перечитана, действует прежняя; причина — в журнале"
)

// notifiedReloadable — процесс с сокетом уведомлений sink в окружении и одним
// арендатором a, не запущенный.
func notifiedReloadable(t *testing.T, sink *notifySink) *reloadable {
	t.Helper()
	return newReloadable(t, []string{"NOTIFY_SOCKET=" + sink.addr}, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"))
}

// awaitNotified ждёт, пока до sink дойдёт n уведомлений с префиксом prefix.
func awaitNotified(t *testing.T, sink *notifySink, prefix string, n int) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return sink.count(prefix) >= n }, 3*time.Second, 5*time.Millisecond,
		"до systemd обязано дойти %d уведомлений %q, дошли: %q", n, prefix, sink.messages())
}

// READY=1 — обещание systemd, что процесс обслуживает: по нему возвращаются
// systemctl start и перезапуск при апгрейде пакета. Он уходит после записи
// «процесс запущен», когда слушатели обслуживают (ADR-0071, п. 4).
func TestRunNotifiesReadyOnlyAfterListenersAccept(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)
	var early atomic.Bool
	p.beforeWrite = func(record []byte) {
		if bytes.Contains(record, []byte("процесс запущен")) && sink.count("READY=1") > 0 {
			early.Store(true)
		}
	}

	p.start()

	awaitNotified(t, sink, "READY=1", 1)
	assert.Falsef(t, early.Load(), "READY=1 дошёл раньше записи «процесс запущен»")
	assert.Equalf(t, http.StatusOK, p.publish("client-a"), "по READY=1 слушатель публикации обслуживает")
}

// Пока открываются хранилище и арендаторы, срок старта продлевается на
// каждом шаге, а строка Status называет шаг; конец шага продлевает срок ещё
// раз и убирает строку — остаток старта не висит с названием прошедшего шага.
func TestRunExtendsStartTimeoutWhileOpeningBackends(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)

	p.start()

	awaitNotified(t, sink, "READY=1", 1)
	assert.Equalf(t, []string{
		"STATUS=открытие хранилища, шины и присутствия\nEXTEND_TIMEOUT_USEC=30000000",
		"STATUS=\nEXTEND_TIMEOUT_USEC=30000000",
		"STATUS=загрузка арендаторов\nEXTEND_TIMEOUT_USEC=30000000",
		"STATUS=\nEXTEND_TIMEOUT_USEC=30000000",
		readyCleared,
	}, sink.messages(), "до готовности — продление срока на каждом долгом шаге старта")
}

// SIGHUP, пришедший во время старта, ждёт его конца (ADR-0070, п. 9), и его
// RELOADING=1 приходит в systemd после первого READY=1 (ADR-0071, п. 4): юнит,
// ещё не готовый, не уходит в reloading.
func TestRunNotifiesReadyBeforeFirstReload(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)
	p.hangups <- syscall.SIGHUP

	p.start()

	awaitNotified(t, sink, "READY=1", 2)
	got := sink.messages()
	require.GreaterOrEqualf(t, len(got), 3, "уведомлений слишком мало: %q", got)
	assert.Equalf(t, []string{readyCleared, reloadingState, readyCleared}, got[len(got)-3:],
		"готовность старта — раньше перечитывания по SIGHUP старта")
}

// STOPPING=1 уходит в начале остановки, до записи «остановка начата» и
// рассылки SERVER_RESTART (ADR-0071, п. 6): юнит deactivating, пока процесс
// выдерживает паузу и ждёт начатые запросы. После него процесс не шлёт systemd
// уведомлений: STOPPING=1 — последнее.
func TestRunNotifiesStoppingAtShutdownStart(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)
	var first atomic.Bool
	p.beforeWrite = func(record []byte) {
		if bytes.Contains(record, []byte("остановка начата")) {
			first.Store(sink.count("STOPPING=1") == 1)
		}
	}
	p.start()

	require.NoErrorf(t, p.stop(), "плановая остановка — без ошибки")

	assert.Truef(t, first.Load(), "STOPPING=1 обязан дойти до записи «остановка начата»: %q", sink.messages())
	got := sink.messages()
	assert.Equalf(t, "STOPPING=1\nSTATUS=остановка", got[len(got)-1], "STOPPING=1 — последнее уведомление: %q", got)
}

// Перечитывание по SIGHUP обрамляют RELOADING=1 и READY=1 при любом итоге
// (ADR-0071, п. 5). Отказ оставляет строку Status, которую видит всякий, кто
// вызвал systemctl status, поэтому в ней нет текста отказа и ключей (NFR-22);
// применённое перечитывание строку убирает.
func TestReloadNotifiesReloadingThenReady(t *testing.T) {
	const secret = "ключ-портала-c-не-для-status"
	cases := []struct {
		name    string
		file    string
		outcome string
		status  string
	}{
		{"применённое убирает Status", portalFile("c"), reloadApplied, ""},
		{"отвергнутое оставляет Status без текста отказа и ключа",
			"[[tenant]\nid = \"c\"\nkey = \"" + secret + "\"\n", reloadRefused, refusedStatus},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sink := newNotifySink(t)
			p := notifiedReloadable(t, sink)
			p.start()
			awaitNotified(t, sink, "READY=1", 1) // готовность старта — до отсчёта
			p.write("tenants.d/c.toml", c.file)
			before := len(sink.messages())

			rec := p.hangup()

			require.Equalf(t, c.outcome, rec["msg"], "итог перечитывания: %v", rec)
			awaitNotified(t, sink, "READY=1", 2)
			got := sink.messages()[before:]
			assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + c.status}, got,
				"перечитывание — между RELOADING=1 и READY=1")
			assert.NotContainsf(t, strings.Join(got, "\n"), secret, "ключ арендатора в Status не попадает (NFR-22)")
		})
	}
}

// Паника перечитывания — отказ, а не падение (ADR-0070, п. 10), и READY=1
// уходит и после неё: иначе юнит оставался бы reloading, пока systemd не
// оборвёт его по сроку.
func TestPanickedReloadStillNotifiesReady(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)
	p.onLoad = func(n int32) {
		if n == 2 { // первая загрузка — старт, вторая — SIGHUP
			panic("загрузчик упал на правленом файле")
		}
	}
	p.start()
	awaitNotified(t, sink, "READY=1", 1) // готовность старта — до отсчёта
	before := len(sink.messages())

	p.hangups <- syscall.SIGHUP

	awaitNotified(t, sink, "READY=1", 2)
	assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + refusedStatus}, sink.messages()[before:],
		"паника перечитывания — тот же отказ для systemd")
}

// Строка Status называет и пару TLS: отказ пары systemctl status показывает
// своим текстом, отказ пары и арендаторов — обоими (ADR-0071, ADR-0077).
func TestReloadStatusNamesRefusedTLSPair(t *testing.T) {
	cases := []struct {
		name    string
		files   []string
		outcome string
		status  string
	}{
		{"битая пара", []string{"tls/cert.pem", "не PEM"}, reloadApplied, pairRefusedStatus},
		{"битая пара и битый файл арендаторов",
			[]string{"tls/cert.pem", "не PEM", "tenants.d/a.toml", "[[tenant]\n"}, reloadRefused, bothRefusedStatus},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sink := newNotifySink(t)
			p := newTLSReloadable(t, []string{"NOTIFY_SOCKET=" + sink.addr}, issuePair(t, 1),
				"tenants.d/a.toml", portalFile("a"))
			p.start()
			awaitNotified(t, sink, "READY=1", 1) // готовность старта — до отсчёта
			p.write(c.files...)
			before := len(sink.messages())

			rec := p.hangup()

			require.Equalf(t, c.outcome, rec["msg"], "итог перечитывания арендаторов: %v", rec)
			// Путь пары не менялся, хотя набор не собрался: отказ пары — error,
			// а не «нужен перезапуск».
			assert.Lenf(t, p.records(pairRefused), 1, "битая пара — запись error, журнал: %s", p.out.String())
			awaitNotified(t, sink, "READY=1", 2)
			assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + c.status}, sink.messages()[before:],
				"Status называет то, что не перечитано")
		})
	}
}

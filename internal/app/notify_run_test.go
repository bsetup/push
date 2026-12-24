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

const (
	readyCleared   = "READY=1\nSTATUS="
	reloadingState = "RELOADING=1\nSTATUS=перечитывание конфигурации"
	refusedStatus  = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы; причина — в журнале"

	pairRefusedStatus = "пара TLS не перечитана, действует прежняя; причина — в журнале"
	bothRefusedStatus = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы; " +
		"пара TLS не перечитана, действует прежняя; причина — в журнале"
)

func notifiedReloadable(t *testing.T, sink *notifySink) *reloadable {
	t.Helper()
	return newReloadable(t, []string{"NOTIFY_SOCKET=" + sink.addr}, "config.toml", reloadMain,
		"tenants.d/a.toml", portalFile("a"))
}

func awaitNotified(t *testing.T, sink *notifySink, prefix string, n int) {
	t.Helper()
	require.Eventuallyf(t, func() bool { return sink.count(prefix) >= n }, 3*time.Second, 5*time.Millisecond,
		"до systemd обязано дойти %d уведомлений %q, дошли: %q", n, prefix, sink.messages())
}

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
			awaitNotified(t, sink, "READY=1", 1)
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

func TestPanickedReloadStillNotifiesReady(t *testing.T) {
	sink := newNotifySink(t)
	p := notifiedReloadable(t, sink)
	p.onLoad = func(n int32) {
		if n == 2 {
			panic("загрузчик упал на правленом файле")
		}
	}
	p.start()
	awaitNotified(t, sink, "READY=1", 1)
	before := len(sink.messages())

	p.hangups <- syscall.SIGHUP

	awaitNotified(t, sink, "READY=1", 2)
	assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + refusedStatus}, sink.messages()[before:],
		"паника перечитывания — тот же отказ для systemd")
}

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
			awaitNotified(t, sink, "READY=1", 1)
			p.write(c.files...)
			before := len(sink.messages())

			rec := p.hangup()

			require.Equalf(t, c.outcome, rec["msg"], "итог перечитывания арендаторов: %v", rec)
			assert.Lenf(t, p.records(pairRefused), 1, "битая пара — запись error, журнал: %s", p.out.String())
			awaitNotified(t, sink, "READY=1", 2)
			assert.Equalf(t, []string{reloadingState, "READY=1\nSTATUS=" + c.status}, sink.messages()[before:],
				"Status называет то, что не перечитано")
		})
	}
}

package app

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Уведомления systemd (NFR-31, ADR-0071) проверяются своим сокетом в роли
// systemd: notifySink принимает датаграммы так же, как сокет NOTIFY_SOCKET.

// notifySink — сокет «systemd» теста.
type notifySink struct {
	addr string
	conn net.PacketConn

	mu  sync.Mutex
	got []string
}

// listenNotify слушает датаграммы на адресе addr: путь или «@имя».
func listenNotify(t *testing.T, addr string) *notifySink {
	t.Helper()
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(t.Context(), "unixgram", addr)
	require.NoErrorf(t, err, "сокет уведомлений %s обязан слушать", addr)
	t.Cleanup(func() { _ = conn.Close() })
	return &notifySink{addr: addr, conn: conn}
}

// newNotifySink — сокет «systemd» в коротком временном каталоге.
func newNotifySink(t *testing.T) *notifySink {
	t.Helper()
	return listenNotify(t, filepath.Join(socketDir(t), "notify"))
}

// socketDir — короткий временный каталог под сокет: путь сокета Unix на macOS
// не длиннее 104 байт, а t.TempDir() с именем теста его превышает.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ntf") //nolint:usetesting // t.TempDir() длиннее предела пути сокета macOS
	require.NoErrorf(t, err, "временный каталог сокета создаётся")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// messages — датаграммы, дошедшие до сокета к этому вызову, по порядку.
// Отправка в сокет Unix кладёт датаграмму в очередь до возврата, поэтому
// отправленное до вызова читается без ожидания. Срок чтения один на вызов:
// продление по таймеру шлёт чаще, и срок на каждую датаграмму не истекал бы
// никогда.
func (s *notifySink) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := make([]byte, 4096)
	if err := s.conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		return slices.Clone(s.got)
	}
	for {
		n, _, err := s.conn.ReadFrom(buf)
		if err != nil {
			break
		}
		s.got = append(s.got, string(buf[:n]))
	}
	return slices.Clone(s.got)
}

// count — сколько дошедших датаграмм начинается с prefix.
func (s *notifySink) count(prefix string) int {
	n := 0
	for _, m := range s.messages() {
		if strings.HasPrefix(m, prefix) {
			n++
		}
	}
	return n
}

// notifierFor — notifier с адресом сокета addr и журналом в out.
func notifierFor(addr string, out *syncBuffer) *notifier {
	return newNotifier(func(name string) string {
		if name == "NOTIFY_SOCKET" {
			return addr
		}
		return ""
	}, slog.New(slog.NewJSONHandler(out, nil)))
}

// Без NOTIFY_SOCKET — Docker, тесты, запуск руками — уведомлять некого: ни
// отправки, ни записи об её отказе.
func TestNotifyWithoutSocketDoesNothing(t *testing.T) {
	out := &syncBuffer{}

	notifierFor("", out).ready("")

	assert.Emptyf(t, out.String(), "без сокета уведомлений журнал молчит")
}

// Без NOTIFY_SOCKET долгий шаг старта исполняется как есть, и его отказ
// доходит до вызывающего.
func TestExtendWhileWithoutSocketJustRunsTheStep(t *testing.T) {
	out := &syncBuffer{}
	failed := errors.New("хранилище не открылось")

	err := notifierFor("", out).extendWhile(t.Context(), statusOpeningPorts, func() error { return failed })

	require.ErrorIsf(t, err, failed, "отказ долгого шага обязан дойти до вызывающего: %v", err)
	assert.Emptyf(t, out.String(), "без сокета уведомлений журнал молчит")
}

func TestNotifySendsDatagramToPathSocket(t *testing.T) {
	sink := newNotifySink(t)

	notifierFor(sink.addr, &syncBuffer{}).ready("")

	assert.Equalf(t, []string{"READY=1\nSTATUS="}, sink.messages(),
		"READY=1 обязан дойти одной датаграммой со сброшенной строкой Status")
}

// Абстрактный сокет («@» в NOTIFY_SOCKET) systemd даёт в контейнерах и
// вложенных менеджерах; ведущий «@» Go на Linux переводит в NUL сам.
func TestNotifyReachesAbstractSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("абстрактные сокеты Unix есть только в Linux, а не в %s", runtime.GOOS)
	}
	sink := listenNotify(t, "@bsetup-pushd-notify-"+strconv.Itoa(os.Getpid())+"-"+
		strconv.FormatInt(time.Now().UnixNano(), 10))

	notifierFor(sink.addr, &syncBuffer{}).stopping()

	assert.Equalf(t, []string{"STOPPING=1\nSTATUS=остановка"}, sink.messages(),
		"уведомление обязано дойти до абстрактного сокета %s", sink.addr)
}

// Отказ отправки процесс не останавливает и не молчит (NFR-31, NFR-13): запись
// error называет сокет и само уведомление.
func TestNotifyFailureIsLogged(t *testing.T) {
	out := &syncBuffer{}
	gone := filepath.Join(socketDir(t), "gone")

	notifierFor(gone, out).ready("")

	recs := logRecords(t, out.String(), "уведомление systemd не отправлено")
	require.Lenf(t, recs, 1, "отказ отправки обязан оставить одну запись, журнал: %s", out.String())
	assert.Equalf(t, "ERROR", recs[0]["level"], "отказ отправки — запись error")
	assert.Equalf(t, gone, recs[0]["socket"], "запись называет сокет")
	assert.Equalf(t, "READY=1\nSTATUS=", recs[0]["state"], "запись называет уведомление")
}

// Пока идёт долгий шаг старта — миграция схемы бывает дольше срока старта
// юнита, — срок продлевается: сразу, затем раз в период и ещё раз с концом
// шага, которое убирает строку Status. После него продлений нет.
func TestExtendWhileExtendsUntilStepEnds(t *testing.T) {
	sink := newNotifySink(t)
	n := notifierFor(sink.addr, &syncBuffer{})
	n.every, n.extend = 5*time.Millisecond, 30*time.Millisecond

	err := n.extendWhile(t.Context(), statusOpeningPorts, func() error {
		// Медленное открытие: шаг длится, пока не придут три продления по
		// таймеру — и не дольше трёх секунд.
		require.Eventuallyf(t, func() bool { return sink.count("EXTEND_TIMEOUT_USEC=") >= 3 },
			3*time.Second, time.Millisecond, "продления по таймеру обязаны приходить, пока шаг идёт")
		return nil
	})
	require.NoErrorf(t, err, "удачный шаг — без ошибки")
	sent := sink.messages()

	require.GreaterOrEqualf(t, len(sent), 5, "продления обязаны уйти: %q", sent)
	assert.Equalf(t, "STATUS=открытие хранилища, шины и присутствия\nEXTEND_TIMEOUT_USEC=30000", sent[0],
		"первое продление — сразу, со строкой Status шага")
	for _, m := range sent[1 : len(sent)-1] {
		assert.Equalf(t, "EXTEND_TIMEOUT_USEC=30000", m, "по таймеру — только продление в микросекундах")
	}
	assert.Equalf(t, "STATUS=\nEXTEND_TIMEOUT_USEC=30000", sent[len(sent)-1],
		"с концом шага — последнее продление и пустая строка Status")
	assert.Neverf(t, func() bool { return len(sink.messages()) > len(sent) }, 50*time.Millisecond, 5*time.Millisecond,
		"после конца шага продление прекращается: горутина продления вызова не переживает")
}

// STOPPING=1 — последнее уведомление: READY=1 или RELOADING=1 перечитывания,
// которое пришлось на остановку, сказали бы systemd неправду.
func TestNotifyAfterStoppingSendsNothing(t *testing.T) {
	cases := map[string]func(n *notifier){
		"READY=1":     func(n *notifier) { n.ready("") },
		"RELOADING=1": func(n *notifier) { n.reloading() },
	}
	for name, notify := range cases {
		t.Run(name, func(t *testing.T) {
			sink := newNotifySink(t)
			n := notifierFor(sink.addr, &syncBuffer{})
			n.stopping()

			notify(n)

			assert.Equalf(t, []string{"STOPPING=1\nSTATUS=остановка"}, sink.messages(),
				"после STOPPING=1 процесс systemd ничего не шлёт")
		})
	}
}

// Последнее продление уходит до возврата extendWhile, а не после: иначе оно
// пришло бы в systemd после READY=1 или STOPPING=1. Отправку, застрявшую на
// время, изображает шов post, а часы пузыря synctest — виртуальные.
func TestExtendWhileReturnsAfterItsLastExtension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := notifierFor("/run/systemd/notify", &syncBuffer{})
		release := make(chan struct{})
		n.post = func(state string) error {
			if strings.HasPrefix(state, "STATUS=\n") {
				<-release // последнее продление застряло в отправке
			}
			return nil
		}
		returned := make(chan error, 1)
		go func() {
			returned <- n.extendWhile(t.Context(), statusOpeningPorts, func() error { return nil })
		}()

		synctest.Wait()

		select {
		case err := <-returned:
			t.Fatalf("extendWhile вернулся (%v), пока последнее продление ещё отправлялось", err)
		default:
		}
		close(release)
		require.NoErrorf(t, <-returned, "шаг без ошибки")
	})
}

// Сокет каждого уведомления закрывается сразу: продление раз в extendEvery на
// долгой миграции иначе копило бы дескрипторы до сборки мусора.
func TestNotifyClosesItsSocketAfterEachSend(t *testing.T) {
	sink := newNotifySink(t)
	n := notifierFor(sink.addr, &syncBuffer{})
	// Сборщик мусора закрыл бы брошенные сокеты сам и спрятал бы утечку.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := openFiles(t)

	for i := range 60 {
		n.ready("")
		if i%5 == 4 {
			sink.messages() // очередь сокета-приёмника не переполняется
		}
	}

	assert.Lessf(t, openFiles(t)-before, 10, "60 уведомлений не оставляют открытых сокетов")
}

// openFiles — число открытых дескрипторов процесса: /dev/fd есть и в Linux, и
// в macOS.
func openFiles(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/dev/fd")
	require.NoErrorf(t, err, "/dev/fd читается")
	return len(fds)
}

// Адрес NOTIFY_SOCKET вне сокетов Unix (`vsock:` виртуальной машины) клиент
// уведомлений не обслуживает. systemd тогда не дождётся READY=1 и
// оборвёт старт по сроку, поэтому причина попадает в журнал с первой секунды.
func TestNotifySocketThatIsNotUnixIsLogged(t *testing.T) {
	out := &syncBuffer{}

	notifierFor("vsock:2:1234", out).ready("")

	recs := logRecords(t, out.String(), "NOTIFY_SOCKET — не сокет Unix: уведомления systemd не отправляются")
	require.Lenf(t, recs, 1, "неподдержанный адрес обязан оставить одну запись, журнал: %s", out.String())
	assert.Equalf(t, "ERROR", recs[0]["level"], "неподдержанный адрес — запись error")
	assert.Equalf(t, "vsock:2:1234", recs[0]["socket"], "запись называет адрес")
	assert.Emptyf(t, logRecords(t, out.String(), "уведомление systemd не отправлено"),
		"с неподдержанным адресом отправок нет вовсе")
}

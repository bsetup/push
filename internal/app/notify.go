package app

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Уведомления systemd о состоянии процесса (юнит Type=notify, ADR-0071,
// NFR-31): датаграмма в сокет из NOTIFY_SOCKET по протоколу sd_notify(3) — без
// libsystemd и без go-systemd. READY=1 — слушатели обслуживают, и по нему
// возвращается systemctl start; RELOADING=1 и READY=1 обрамляют перечитывание
// по SIGHUP; STOPPING=1 открывает остановку. Без NOTIFY_SOCKET — Docker,
// тесты, запуск руками — уведомлять некого, и notifier ничего не шлёт.

const (
	// notifySocketEnv — переменная, в которой systemd передаёт адрес сокета.
	notifySocketEnv = "NOTIFY_SOCKET"

	// extendEvery — период EXTEND_TIMEOUT_USEC, пока идёт долгий шаг старта;
	// extendBy — на сколько продлевает срок каждое. Продление дольше периода:
	// одно опоздавшее уведомление старт не обрывает.
	extendEvery = 20 * time.Second
	extendBy    = 30 * time.Second

	// notifySendTimeout — срок одной отправки. Сокет systemd локальный, и
	// отправка, не уложившаяся в срок, — отказ (ADR-0071, п. 2).
	notifySendTimeout = time.Second
)

// Тексты STATUS= — строка Status в systemctl status. Текста ошибок в них нет и
// быть не должно: Status видит всякий, кто вызвал systemctl status, а журнал
// юнита — только администратор (NFR-22). Причина отказа — в журнале.
const (
	statusOpeningPorts   = "открытие хранилища, шины и присутствия"
	statusLoadingTenants = "загрузка арендаторов"
	statusReloading      = "перечитывание конфигурации"
	statusTenantsRefused = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы"
	statusPairsRefused   = "пара TLS не перечитана, действует прежняя"
	statusSeeJournal     = "причина — в журнале"

	// stoppingState — уведомление об остановке: после него прочие не шлются.
	stoppingState = "STOPPING=1\nSTATUS=остановка"
)

// status — строка Status после SIGHUP: перечисляет, что не перечитано
// (арендаторы, пары TLS или то и другое); пустая — отвергнутого нет.
func (o hangupOutcome) status() string {
	var refused []string
	if !o.tenantsApplied {
		refused = append(refused, statusTenantsRefused)
	}
	if o.pairsRefused {
		refused = append(refused, statusPairsRefused)
	}
	if len(refused) == 0 {
		return ""
	}
	return strings.Join(append(refused, statusSeeJournal), "; ")
}

// notifier — клиент sd_notify процесса. nil и notifier без сокета ничего не
// шлют: так их получают тесты и всё, что запущено не под systemd.
type notifier struct {
	// socket — адрес сокета: путь или имя абстрактного сокета с ведущим «@».
	// Ведущий «@» Go на Linux сам переводит в ведущий NUL абстрактного
	// пространства имён (syscall.SockaddrUnix); пусто — уведомлять некого.
	socket string

	// every и extend — период и величина продления срока старта (extendEvery
	// и extendBy); тесты задают свои.
	every, extend time.Duration

	log *slog.Logger

	// mu упорядочивает отправки: главная горутина, горутина перечитывания и
	// продление срока шлют каждая своё, а systemd обязан видеть состояния в
	// том порядке, в каком их прошёл процесс. Под ней — одна локальная
	// датаграмма со сроком notifySendTimeout. stopped — STOPPING=1 отправлен:
	// READY=1 и RELOADING=1 после него были бы неправдой.
	mu      sync.Mutex
	stopped bool

	// post отправляет одно уведомление; nil — датаграмма в socket (write).
	// Шов тестов: отправку, застрявшую на время, сокетом не изобразить.
	post func(state string) error
}

// newNotifier читает адрес сокета из NOTIFY_SOCKET окружения getenv один раз,
// при старте. Адрес, который не путь и не абстрактный сокет (например, vsock:
// виртуальной машины), даёт запись error и работу без уведомлений: systemd не
// дождётся READY=1 и оборвёт старт по сроку, и причина должна быть видна.
func newNotifier(getenv func(string) string, log *slog.Logger) *notifier {
	if log == nil {
		log = slog.Default()
	}
	n := &notifier{every: extendEvery, extend: extendBy, log: log}
	switch socket := getenv(notifySocketEnv); {
	case socket == "":
	case strings.HasPrefix(socket, "/"), strings.HasPrefix(socket, "@"):
		n.socket = socket
	default:
		log.Error("NOTIFY_SOCKET — не сокет Unix: уведомления systemd не отправляются",
			slog.String("socket", socket))
	}
	return n
}

// getenvOf — os.Getenv над перечнем environ в форме os.Environ: окружение
// процесса читает cmd/bsetup-pushd, а сюда оно приходит снимком (Reload.Environ).
func getenvOf(environ []string) func(string) string {
	return func(name string) string {
		for _, kv := range environ {
			if k, v, ok := strings.Cut(kv, "="); ok && k == name {
				return v
			}
		}
		return ""
	}
}

// ready сообщает, что процесс обслуживает, и ставит строку Status status;
// пустая её убирает.
func (n *notifier) ready(status string) { n.send("READY=1\nSTATUS=" + status) }

// reloading сообщает о начале перечитывания: юнит — reloading до READY=1.
// Без MONOTONIC_USEC: его требует только Type=notify-reload, а юнит —
// Type=notify (ADR-0071, п. 7).
func (n *notifier) reloading() { n.send("RELOADING=1\nSTATUS=" + statusReloading) }

// stopping сообщает о начале остановки. Последнее уведомление процесса.
func (n *notifier) stopping() { n.send(stoppingState) }

// extendWhile исполняет f, долгий шаг старта, со строкой Status status и, пока
// f идёт, продлевает срок старта (EXTEND_TIMEOUT_USEC): сразу, затем раз в
// every и ещё раз с концом шага. Последнее продление убирает строку Status,
// чтобы процесс, не поднявший слушателей, не висел с названием прошедшего
// шага, и даёт остатку старта полный срок extend: после долгой миграции он
// иначе получил бы лишь остаток последнего продления. TimeoutStartSec
// продление не отменяет, оно лишь не даёт сроку истечь раньше, чем через
// extend после последнего уведомления. Зависание вне f systemd ловит в обычный
// срок, а внутри f старт ограничивают сроки самих драйверов (ADR-0071, п. 3).
// Горутина продления вызова не переживает: последнее продление уходит до
// возврата, не после READY=1.
func (n *notifier) extendWhile(ctx context.Context, status string, f func() error) error {
	if n.silent() {
		return f()
	}
	extend := "EXTEND_TIMEOUT_USEC=" + strconv.FormatInt(n.extend.Microseconds(), 10)
	n.send("STATUS=" + status + "\n" + extend)

	ctx, cancel := context.WithCancel(ctx)
	var keeper sync.WaitGroup
	keeper.Go(func() {
		ticker := time.NewTicker(n.every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				n.send("STATUS=\n" + extend)
				return
			case <-ticker.C:
				n.send(extend)
			}
		}
	})
	defer keeper.Wait()
	defer cancel()
	return f()
}

func (n *notifier) silent() bool { return n == nil || n.socket == "" }

// send отправляет уведомление state — строки «ключ=значение». Отказ — запись
// error, а не отказ процесса: обслуживать клиентов он может и без systemd.
func (n *notifier) send(state string) {
	if n.silent() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	n.stopped = state == stoppingState
	post := n.write
	if n.post != nil {
		post = n.post
	}
	if err := post(state); err != nil {
		n.log.Error("уведомление systemd не отправлено",
			slog.String("socket", n.socket), slog.String("state", state), slog.Any("error", err))
	}
}

// write шлёт одну датаграмму — своим сокетом на каждое уведомление, как
// sd_notify(3): уведомления редки, не чаще раза в extendEvery. Срок — свой, а не
// вызывающего: STOPPING=1 уходит, когда контексты процесса уже отменены.
func (n *notifier) write(state string) error {
	ctx, cancel := context.WithTimeout(context.Background(), notifySendTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unixgram", n.socket)
	if err != nil {
		return err
	}
	// Закрытие датаграммного сокета после отправки ничего не теряет: ошибка
	// закрытия не говорит о доставке.
	defer func() { _ = conn.Close() }()
	if err = conn.SetWriteDeadline(time.Now().Add(notifySendTimeout)); err != nil {
		return err
	}
	_, err = conn.Write([]byte(state))
	return err
}

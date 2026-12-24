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

const (
	notifySocketEnv = "NOTIFY_SOCKET"

	// Продление дольше периода: одно опоздание не обрывает старт.
	extendEvery = 20 * time.Second
	extendBy    = 30 * time.Second

	notifySendTimeout = time.Second
)

// STATUS виден не только администратору, поэтому не содержит ошибок (NFR-22).
const (
	statusOpeningPorts   = "открытие хранилища, шины и присутствия"
	statusLoadingTenants = "загрузка арендаторов"
	statusReloading      = "перечитывание конфигурации"
	statusTenantsRefused = "перечитывание конфигурации отвергнуто, действуют прежние арендаторы"
	statusPairsRefused   = "пара TLS не перечитана, действует прежняя"
	statusSeeJournal     = "причина — в журнале"

	stoppingState = "STOPPING=1\nSTATUS=остановка"
)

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

// nil notifier ничего не отправляет: systemd может отсутствовать.
type notifier struct {
	socket string

	every, extend time.Duration

	log *slog.Logger

	// mu упорядочивает уведомления разных горутин для systemd.
	// После STOPPING уведомления READY и RELOADING недопустимы.
	mu      sync.Mutex
	stopped bool

	// nil post выбирает сокет; тесты подменяют его для зависшей отправки.
	post func(state string) error
}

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

func (n *notifier) ready(status string) { n.send("READY=1\nSTATUS=" + status) }

func (n *notifier) reloading() { n.send("RELOADING=1\nSTATUS=" + statusReloading) }

func (n *notifier) stopping() { n.send(stoppingState) }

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

// Свой срок нужен для STOPPING после отмены контекстов процесса.
func (n *notifier) write(state string) error {
	ctx, cancel := context.WithTimeout(context.Background(), notifySendTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unixgram", n.socket)
	if err != nil {
		return err
	}
	// Ошибка закрытия сокета не сообщает о доставке датаграммы.
	defer func() { _ = conn.Close() }()
	if err = conn.SetWriteDeadline(time.Now().Add(notifySendTimeout)); err != nil {
		return err
	}
	_, err = conn.Write([]byte(state))
	return err
}

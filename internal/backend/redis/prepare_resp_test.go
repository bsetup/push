package redis

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// respServer — поддельный сервер RESP2 на loopback для живого клиента
// go-redis: рукопожатие HELLO 3 он отвергает, и клиент остаётся на RESP2;
// HELLO без аргументов (проверка политики, policy.go) называет режим
// standalone, CONFIG GET — политику noeviction, PING — PONG, прочее —
// отказ «unknown command». На команде drop сервер рвёт связь, не ответив;
// own, если задан, отвечает на команду первым (второе значение — ответил ли).
type respServer struct {
	ln   net.Listener
	drop func(args []string) bool
	own  func(args []string) (string, bool)
}

func newRESPServer(t *testing.T, drop func(args []string) bool) string {
	t.Helper()
	return startRESPServer(t, &respServer{drop: drop})
}

// startRESPServer запускает сервер s на loopback и отдаёт его адрес.
func startRESPServer(t *testing.T, s *respServer) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoErrorf(t, err, "поддельный сервер RESP слушает loopback")
	s.ln = ln
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return ln.Addr().String()
}

func (s *respServer) serve() {
	for {
		cn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(cn)
	}
}

func (s *respServer) handle(cn net.Conn) {
	defer func() { _ = cn.Close() }()
	r := bufio.NewReader(cn)
	for {
		args, err := readCommand(r)
		if err != nil || s.drop != nil && s.drop(args) {
			return
		}
		answer, ok := "", false
		if s.own != nil {
			answer, ok = s.own(args)
		}
		if !ok {
			answer = reply(args)
		}
		if _, err := io.WriteString(cn, answer); err != nil {
			return
		}
	}
}

// reply — ответ сервера на команду, кроме той, на которой он рвёт связь.
func reply(args []string) string {
	switch name := strings.ToLower(args[0]); {
	case name == "hello" && len(args) == 1:
		return "*4\r\n$6\r\nserver\r\n$5\r\nredis\r\n$4\r\nmode\r\n$10\r\nstandalone\r\n"
	case name == "config":
		return "*2\r\n$16\r\nmaxmemory-policy\r\n$10\r\nnoeviction\r\n"
	case name == "ping":
		return "+PONG\r\n"
	default:
		return "-ERR unknown command '" + name + "'\r\n"
	}
}

// readCommand читает команду RESP — массив строк.
func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil || n < 1 {
		return nil, fmt.Errorf("не массив RESP: %q", line)
	}
	args := make([]string, n)
	for i := range args {
		if _, err := r.ReadString('\n'); err != nil {
			return nil, err
		}
		arg, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		args[i] = strings.TrimSuffix(arg, "\r\n")
	}
	return args, nil
}

// Обрыв связи на подготовке нового соединения — HELLO или CONFIG GET
// проверки политики — у живого клиента go-redis определённый отказ партии:
// скрипт ещё не уходил, и ядро вправе повторить сообщения по одному
// (ADR-0059, ADR-0081). go-redis снимает с отказа OnConnect одну обёртку и
// повторяет попытку (max_retries=3) — отказ всё равно узнаётся. Обрыв после
// отправки EVALSHA — неизвестный исход: скрипт мог отработать.
func TestBreakWhilePreparingConnectionOnLiveClient(t *testing.T) {
	for name, c := range map[string]struct {
		drop      func(args []string) bool
		uncertain bool
	}{
		"обрыв на HELLO":      {drop: func(a []string) bool { return strings.EqualFold(a[0], "hello") && len(a) == 1 }},
		"обрыв на CONFIG GET": {drop: func(a []string) bool { return strings.EqualFold(a[0], "config") }},
		"обрыв на EVALSHA": {
			drop: func(a []string) bool { return strings.EqualFold(a[0], "evalsha") }, uncertain: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr := newRESPServer(t, c.drop)
			st, err := NewStore(t.Context(), StoreOptions{
				DSN: "redis://" + addr + "/0?max_retries=3", OpTimeout: 2 * time.Second,
				Logger: newLogBuffer().logger(),
			})
			require.NoErrorf(t, err, "хранилище собирается: обрыв на старте — не отказ (ADR-0035)")
			t.Cleanup(func() { _ = st.Close() })
			id, err := channel.ParseID("aa000000000000000000000000000001")
			require.NoError(t, err)

			_, err = st.Commit(t.Context(), "portal", []push.Draft{
				{Message: &pb.OutgoingMessage{Body: "тело", Expiry: 60}, Rcpt: []channel.Ref{{Private: id}}},
			})

			require.Errorf(t, err, "%s: партия отказывает", name)
			assert.Equalf(t, c.uncertain, errors.Is(err, push.ErrUncertain), "%s: исход партии: %v", name, err)
			if !c.uncertain {
				assert.Containsf(t, err.Error(), "подготовка соединения Redis: EOF",
					"%s: отказ называет подготовку соединения и причину: %v", name, err)
			}
		})
	}
}

// Обёртка отказа подготовки соединения (prepareError) не прячет причину от
// errors.As: ожидание записи потока шины узнаёт сквозь неё срок сокета
// (waitFailure), и срок на подготовке соединения — то же «сервер не
// ответил», что и срок без обёртки.
func TestPrepareErrorExposesCauseToAs(t *testing.T) {
	expired := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	err := error(prepareError{expired})

	var netErr net.Error
	require.ErrorAsf(t, err, &netErr, "причина видна errors.As сквозь обёртку: %v", err)
	assert.Truef(t, netErr.Timeout(), "срок сокета узнаётся: %v", netErr)
	assert.Containsf(t, waitFailure(err, time.Second, time.Second).Error(), "сервер не ответил",
		"срок на подготовке соединения — молчание сервера")
}

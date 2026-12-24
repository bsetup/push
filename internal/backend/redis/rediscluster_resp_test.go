package redis

import (
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

func TestRedisClusterScriptFollowsRedirectButNotBreak(t *testing.T) {
	for name, c := range map[string]struct {
		redirect string
		drop     bool
	}{
		"MOVED, затем ответ": {redirect: "MOVED"},
		"ASK, затем ответ":   {redirect: "ASK"},
		"MOVED, затем обрыв": {redirect: "MOVED", drop: true},
		"ASK, затем обрыв":   {redirect: "ASK", drop: true},
	} {
		t.Run(name, func(t *testing.T) {
			var sent atomic.Int32
			target := startRESPServer(t, &respServer{
				drop: func(a []string) bool {
					if !isScript(a) {
						return false
					}
					sent.Add(1)
					return c.drop
				},
				own: func(a []string) (string, bool) {
					switch {
					case strings.EqualFold(a[0], "asking"):
						return "+OK\r\n", true
					case strings.EqualFold(a[0], "evalsha"):
						return "-NOSCRIPT No matching script. Please use EVAL.\r\n", true
					case strings.EqualFold(a[0], "eval"):
						return "*2\r\n:1700000001\r\n$16\r\n0000000000000001\r\n", true
					}
					return "", false
				},
			})
			var self string
			seed := startRESPServer(t, &respServer{own: func(a []string) (string, bool) {
				switch {
				case strings.EqualFold(a[0], "cluster") && strings.EqualFold(a[1], "slots"):
					return clusterSlots(self), true
				case isScript(a):
					return "-" + c.redirect + " 1234 " + target + "\r\n", true
				}
				return "", false
			}})
			self = seed

			st, err := NewStore(t.Context(), StoreOptions{
				DSN: "redis+cluster://" + seed + "?max_retries=3", OpTimeout: 2 * time.Second,
				Logger: newLogBuffer().logger(),
			})
			require.NoErrorf(t, err, "хранилище на Cluster собирается")
			t.Cleanup(func() { _ = st.Close() })
			id, err := channel.ParseID("aa000000000000000000000000000001")
			require.NoError(t, err)

			_, err = st.Commit(t.Context(), "portal", []push.Draft{
				{Message: &pb.OutgoingMessage{Body: "тело", Expiry: 60}, Rcpt: []channel.Ref{{Private: id}}},
			})

			if !c.drop {
				require.NoErrorf(t, err, "%s: переадресация безопасна — партия фиксируется на названном узле", name)
				return
			}
			require.ErrorIsf(t, err, push.ErrUncertain, "%s: обрыв после отправки — неизвестный исход: %v", name, err)
			assert.Equalf(t, int32(1), sent.Load(), "%s: оборванный скрипт не отправлен второй раз", name)
		})
	}
}

func isScript(a []string) bool {
	return strings.EqualFold(a[0], "evalsha") || strings.EqualFold(a[0], "eval")
}

func clusterSlots(addr string) string {
	host, port, _ := net.SplitHostPort(addr)
	id := strings.Repeat("a", 40)
	return "*1\r\n*3\r\n:0\r\n:16383\r\n*3\r\n$" + strconv.Itoa(len(host)) + "\r\n" + host + "\r\n:" + port +
		"\r\n$40\r\n" + id + "\r\n"
}

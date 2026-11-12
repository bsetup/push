package transport

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
)

// cloningStore отдаёт докачку свежими копиями, как SQL-драйверы и Redis, —
// memory отдаёт свои же объекты, и их держит само хранилище, — и помнит
// слабые ссылки на отданное.
type cloningStore struct {
	*hookStore
	mu    sync.Mutex
	given []weak.Pointer[pb.OutgoingMessage]
}

func (s *cloningStore) Since(
	ctx context.Context,
	tenant string,
	rcpt []channel.Ref,
	cursor protocol.MessageID,
) ([]*pb.OutgoingMessage, error) {
	msgs, err := s.hookStore.Since(ctx, tenant, rcpt, cursor)
	out := make([]*pb.OutgoingMessage, 0, len(msgs))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range msgs {
		c, _ := proto.Clone(m).(*pb.OutgoingMessage)
		out = append(out, c)
		s.given = append(s.given, weak.Make(c))
	}
	return out, err
}

// alive — сколько отданных докачкой сообщений ещё достижимо.
func (s *cloningStore) alive() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, w := range s.given {
		if w.Value() != nil {
			n++
		}
	}
	return n
}

// Докачка уходит клиенту одним кадром, и дальше сессии она не нужна. Сессия,
// державшая её до конца соединения, держала сотню тел на каждого
// переподключившегося: волна в десять тысяч переподключений после перезапуска
// оставляла занятыми 1,2 ГиБ кучи на всё время жизни соединений (Linux-замеры
// шага 27, test/bench/conns -scenario wave).
func TestWebSocketSessionReleasesBacklogOnceSent(t *testing.T) {
	var st *cloningStore
	h := newWSHarness(t, func(o *tuning) {
		st = &cloningStore{hookStore: newHookStore(o.Limits)}
		o.Store = st
		o.Core = newCore(o)
	})
	seed := h.publish(t, chanPrivate, `"seed"`, 3600)
	for i := range 10 {
		h.publish(t, chanPrivate, fmt.Sprintf(`"m%d"`, i), 3600)
	}

	c := h.mustDial(t, wsTarget(t, chanPrivate, "mid="+seed.String()))
	require.Lenf(t, wsFrames(t, c), 10, "первый кадр — докачка из десяти сообщений после курсора")
	require.Equalf(t, 10, st.alive(), "хранилище отдало докачку свежими копиями — их и отслеживаем")

	assert.Eventuallyf(t, func() bool {
		runtime.GC()
		return st.alive() == 0
	}, 5*time.Second, 20*time.Millisecond,
		"докачка, отданная клиенту, обязана освобождаться, пока соединение открыто: достижимо %d из 10", st.alive())

	h.publishFast(t, chanPrivate, `"live"`)
	assert.Equalf(t, []string{`"live"`}, bodies(wsFrames(t, c)), "соединение после докачки живо и получает живое")
}

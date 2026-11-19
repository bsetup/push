package transport

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

// allocated — байты, выделенные процессом за время f: всеми горутинами, в
// том числе горутинами слушателя, обслуживающими запрос.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// discardWriter — ответ, который не копит тела: случаю важны выделения
// обработчика, а рекордер добавил бы к ним свою копию тела на каждый ответ.
type discardWriter struct {
	header http.Header
	status int
	bytes  int
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) WriteHeader(status int)      { d.status = status }
func (d *discardWriter) Write(b []byte) (int, error) { d.bytes += len(b); return len(b), nil }

// Кадр живого сообщения кодируется один раз на сообщение и общий у всех
// получателей, и ответ опроса отдаёт его как есть: без копии в строку и
// обратно в байты на каждого подписчика. При pollers опросах одного сообщения
// размером size выделяется меньше 4×size: по две копии кадра на опрос в эту
// границу не укладываются.
func TestLiveLongPollAnswerDoesNotCopyFrame(t *testing.T) {
	const (
		pollers = 8
		size    = 256 << 10
	)
	h := newFullHarness(t, longPoll)
	rcpt := make([]*pb.Receiver, 0, pollers)
	answers := make([]*discardWriter, pollers)
	var done sync.WaitGroup
	for i := range pollers {
		hexChannel := fmt.Sprintf("%032x", i+1)
		rcpt = append(rcpt, &pb.Receiver{Id: idBytes(t, hexChannel), IsPrivate: true})
		answers[i] = &discardWriter{header: http.Header{}}
		r := get(t, subscribeTarget(t, hexChannel))
		before := h.core.Hub().Channels()
		done.Go(func() { h.handler.ServeHTTP(answers[i], r) })
		require.Eventuallyf(t, func() bool { return h.core.Hub().Channels() > before }, wsWait, time.Millisecond,
			"опрос %d обязан встать в реестр", i+1)
	}
	body := `"` + strings.Repeat("x", size) + `"`
	publication := push.PublishRequest{
		Tenant: h.tenantOf(t, "", ""),
		Trust:  push.Trusted,
		Batch: &pb.RequestBatch{Requests: []*pb.Request{{
			Command: &pb.Request_IncomingMessages{IncomingMessages: &pb.IncomingMessagesRequest{
				Messages: []*pb.IncomingMessage{{Receivers: rcpt, Body: body}},
			}},
		}}},
	}

	spent := allocated(func() {
		_, err := h.core.Publish(context.Background(), publication)
		require.NoErrorf(t, err, "публикация обязана проходить")
		done.Wait()
	})

	for i, a := range answers {
		require.Equalf(t, http.StatusOK, a.status, "опрос %d получил живое сообщение", i+1)
		require.Greaterf(t, a.bytes, size, "опрос %d получил кадр целиком", i+1)
	}
	assert.Lessf(t, spent, uint64(4*size),
		"%d опросов одного сообщения в %d КиБ выделили %d КиБ: кадр копируется на каждого подписчика",
		pollers, size>>10, spent>>10)
}

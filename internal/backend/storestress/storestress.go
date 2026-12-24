//go:build backends

package storestress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/storetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
)

type Store = storetest.Store

type Clock struct {
	mu sync.Mutex
	at time.Time
}

func NewClock(at time.Time) *Clock { return &Clock{at: at} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *Clock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

func Ref(t testing.TB, i int) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(fmt.Sprintf("%032x", i+1))
	require.NoErrorf(t, err, "идентификатор канала %d обязан разбираться", i)
	return channel.Ref{Private: id}
}

// Случайный канал разделяет прогоны на общей СУБД без префикса.
func RandomRef(t testing.TB) channel.Ref {
	t.Helper()
	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoErrorf(t, err, "случайный идентификатор канала обязан порождаться")
	id, err := channel.ParseID(hex.EncodeToString(b))
	require.NoErrorf(t, err, "случайный идентификатор канала обязан разбираться")
	return channel.Ref{Private: id}
}

func Publish(
	ctx context.Context,
	st Store,
	tenant, body string,
	expiry uint32,
	rcpt ...channel.Ref,
) (protocol.MessageID, error) {
	ids, err := st.Commit(
		ctx,
		tenant,
		[]push.Draft{{Message: &pb.OutgoingMessage{Body: body, Expiry: expiry}, Rcpt: rcpt}},
	)
	if err != nil {
		return protocol.MessageID{}, err
	}
	if len(ids) != 1 {
		return protocol.MessageID{}, fmt.Errorf("партия из одного черновика выдала %d mid", len(ids))
	}
	return ids[0], nil
}

func Fill(t *testing.T, st Store, tenant string, n, channels, workers int, expiry uint32, offset int) {
	t.Helper()
	var (
		next  atomic.Int64
		wg    sync.WaitGroup
		errs  atomic.Int64
		first atomic.Value
	)
	// Ref использует FailNow, поэтому вызывается в горутине теста.
	refs := make([]channel.Ref, channels)
	for c := range refs {
		refs[c] = Ref(t, offset+c)
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if _, err := Publish(context.Background(), st, tenant, "m", expiry, refs[i%channels]); err != nil {
					errs.Add(1)
					first.CompareAndSwap(nil, err.Error())
				}
			}
		}()
	}
	wg.Wait()
	require.Zerof(t, errs.Load(), "заполнение истории %d сообщениями в %d потоков не должно отказывать, первая ошибка: %v",
		n, workers, first.Load())
}

type Latency struct {
	Max    time.Duration
	Count  int
	Errors int
	First  error
}

func Probe(st Store, tenant string, stop <-chan struct{}, ref channel.Ref) Latency {
	var p Latency
	for {
		select {
		case <-stop:
			return p
		default:
		}
		start := time.Now()
		_, err := Publish(context.Background(), st, tenant, "probe", 3600, ref)
		p.Max = max(p.Max, time.Since(start))
		p.Count++
		if err != nil {
			p.Errors++
			if p.First == nil {
				p.First = err
			}
		}
	}
}

//go:build backends

// Package storestress — нагрузочные проверки порта Store поверх живых
// драйверов: конкурентная выдача mid из нескольких процессов, заполнение
// истории и замер задержек публикации на фоне чужой работы. Пришёл из
// адверсариального аудита П5 (docs/plans/02-audit.md) вместе с тестами
// драйверов, которые на нём стоят.
//
// Пакет живёт за тегом backends целиком, как и его потребители: нагрузка на
// живой СУБД в обычном make test не нужна. Назван не storestress_test по той
// же причине, что и storetest: его импортируют тесты других пакетов.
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

// Store — порт целиком, как его видит контрактный набор.
type Store = storetest.Store

// Clock — управляемые часы драйвера: протухание и горизонты проверяются без
// ожидания реального времени.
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

// Ref — приватный канал с номером i: различимые идентификаторы без случайности.
func Ref(t testing.TB, i int) channel.Ref {
	t.Helper()
	id, err := channel.ParseID(fmt.Sprintf("%032x", i+1))
	require.NoErrorf(t, err, "идентификатор канала %d обязан разбираться", i)
	return channel.Ref{Private: id}
}

// RandomRef — приватный канал со случайным идентификатором: развести данные
// прогонов на общем инстансе СУБД, где префикс задать нечем.
func RandomRef(t testing.TB) channel.Ref {
	t.Helper()
	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoErrorf(t, err, "случайный идентификатор канала обязан порождаться")
	id, err := channel.ParseID(hex.EncodeToString(b))
	require.NoErrorf(t, err, "случайный идентификатор канала обязан разбираться")
	return channel.Ref{Private: id}
}

// Publish фиксирует одно сообщение партией из одного черновика — путь
// публикации ядра без ядра.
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

// Fill пишет n сообщений по channels каналам в workers потоков, начиная с
// канала offset.
func Fill(t *testing.T, st Store, tenant string, n, channels, workers int, expiry uint32, offset int) {
	t.Helper()
	var (
		next  atomic.Int64
		wg    sync.WaitGroup
		errs  atomic.Int64
		first atomic.Value
	)
	// Каналы разбираются в горутине теста: Ref отказывает через require, а
	// FailNow из чужой горутины завершил бы её, не остановив тест (СК-14).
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

// Latency — задержки публикаций одного издателя на фоне чужой работы.
type Latency struct {
	Max    time.Duration
	Count  int
	Errors int
	First  error
}

// Probe публикует в цикле до закрытия stop и собирает задержки.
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

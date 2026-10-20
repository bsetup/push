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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
func Publish(ctx context.Context, st Store, tenant, body string, expiry uint32, rcpt ...channel.Ref) (protocol.MessageID, error) {
	ids, err := st.Commit(ctx, tenant, []push.Draft{{Message: &pb.OutgoingMessage{Body: body, Expiry: expiry}, Rcpt: rcpt}})
	if err != nil {
		return protocol.MessageID{}, err
	}
	if len(ids) != 1 {
		return protocol.MessageID{}, fmt.Errorf("партия из одного черновика выдала %d mid", len(ids))
	}
	return ids[0], nil
}

// PastFreshSecond публикует в канал, пока секунда mid не уйдёт дальше той, с
// которой заведён счётчик, и отдаёт последний выданный mid. Свежий счётчик
// заводится на секунду вперёд (П5-06), и mid «из будущего» в его первую
// секунду — не округление часов, а правило; защита от очистки в ту же секунду
// тоже действует с этого момента (ADR-0040).
func PastFreshSecond(t *testing.T, st Store, tenant string, ref channel.Ref) protocol.MessageID {
	t.Helper()
	first, err := Publish(t.Context(), st, tenant, "заводит счётчик", 3600, ref)
	require.NoErrorf(t, err, "первая публикация арендатора %q обязана проходить", tenant)
	var last protocol.MessageID
	require.Eventuallyf(t, func() bool {
		id, err := Publish(context.Background(), st, tenant, "ждёт секунду", 3600, ref)
		if err != nil {
			return false
		}
		last = id
		return id.Created().After(first.Created())
	}, 5*time.Second, 50*time.Millisecond, "часы хранилища обязаны обогнать секунду %s свежего счётчика", first)
	return last
}

// issued — один выданный mid и кто его получил.
type issued struct {
	id     protocol.MessageID
	store  int
	worker int
	seq    int
}

// ConcurrentCommit фиксирует партии из нескольких независимых экземпляров
// драйвера — «процессов» на одной базе — и проверяет FR-27 и FR-32 на живой
// СУБД: ни повторов, ни дыр счётчика, порядок счётчика совпадает с порядком
// mid, а у каждого исполнителя mid строго растёт. Партии — от одного до
// четырёх сообщений: mid каждой обязаны идти подряд.
func ConcurrentCommit(t *testing.T, stores []Store, tenant string, workers, per int) {
	t.Helper()
	var (
		mu    sync.Mutex
		all   []issued
		wg    sync.WaitGroup
		errs  atomic.Int64
		holes atomic.Int64
	)
	for si, st := range stores {
		for w := range workers {
			ref := Ref(t, si*workers+w)
			wg.Add(1)
			go func() {
				defer wg.Done()
				local := make([]issued, 0, per*4)
				for i := range per {
					drafts := make([]push.Draft, 1+i%4)
					for j := range drafts {
						drafts[j] = push.Draft{Message: &pb.OutgoingMessage{Body: "m", Expiry: 60}, Rcpt: []channel.Ref{ref}}
					}
					ids, err := st.Commit(context.Background(), tenant, drafts)
					if err != nil {
						errs.Add(1)
						continue
					}
					for j, id := range ids {
						if j > 0 && id.Counter() != ids[j-1].Counter()+1 {
							holes.Add(1)
						}
						local = append(local, issued{id: id, store: si, worker: w, seq: len(local)})
					}
				}
				mu.Lock()
				all = append(all, local...)
				mu.Unlock()
			}()
		}
	}
	wg.Wait()

	require.Zerof(t, errs.Load(), "Commit под конкурентной нагрузкой не должен отказывать")
	require.Zerof(t, holes.Load(), "mid одной партии обязаны идти подряд")

	seen := map[protocol.MessageID]bool{}
	counters := map[uint64]bool{}
	for _, x := range all {
		assert.Falsef(t, seen[x.id], "mid %s выдан дважды", x.id)
		assert.Falsef(t, counters[x.id.Counter()], "счётчик %d выдан дважды (mid %s)", x.id.Counter(), x.id)
		seen[x.id], counters[x.id.Counter()] = true, true
	}
	for c := uint64(1); c <= uint64(len(all)); c++ {
		require.Truef(t, counters[c], "счётчик %d не выдан никому: у партий нет права на дыры", c)
	}

	slices.SortFunc(all, func(a, b issued) int { return compareUint(a.id.Counter(), b.id.Counter()) })
	for i := 1; i < len(all); i++ {
		require.Positivef(t, all[i].id.Compare(all[i-1].id),
			"порядок mid обязан повторять порядок счётчика: счётчик %d → %s, счётчик %d → %s",
			all[i-1].id.Counter(), all[i-1].id, all[i].id.Counter(), all[i].id)
	}

	slices.SortFunc(all, func(a, b issued) int {
		if a.store != b.store {
			return a.store - b.store
		}
		if a.worker != b.worker {
			return a.worker - b.worker
		}
		return a.seq - b.seq
	})
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if prev.store == cur.store && prev.worker == cur.worker {
			require.Positivef(t, cur.id.Compare(prev.id),
				"у исполнителя %d процесса %d mid обязан расти: %s после %s", cur.worker, cur.store, cur.id, prev.id)
		}
	}
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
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
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				if _, err := Publish(context.Background(), st, tenant, "m", expiry, Ref(t, offset+i%channels)); err != nil {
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

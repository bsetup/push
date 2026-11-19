//go:build backends

package storestress

import (
	"context"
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

// Выдача mid партиями несколькими «процессами» на одной базе: порядок,
// непрерывность счётчика и видимость партий (ADR-0002, ADR-0040).

// VisibleAcrossPools — контрактная проверка видимости партий (storetest),
// где пишут независимые экземпляры драйвера на одной базе, а читает третий:
// строку счётчика, скрипт Redis или транзакцию соседнего процесса видимость
// обязана держать так же, как мьютекс одного процесса.
func VisibleAcrossPools(t *testing.T, writers []Store, reader Store, tenant string) {
	t.Helper()
	storetest.VisibleAsWhole(t, writers, reader, tenant)
}

// PastFreshSecond публикует в канал, пока секунда mid не уйдёт дальше той, с
// которой заведён счётчик, и отдаёт последний выданный mid. Свежий счётчик
// заводится на секунду вперёд (FR-32, см. push.Store.Commit): mid «из
// будущего» в его первую секунду — правило, а не округление часов. Защита от
// очистки в ту же секунду действует с этого момента (ADR-0040).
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

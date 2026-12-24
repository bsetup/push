package storetest

import (
	"context"
	"crypto/rand"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

const (
	// Один писатель не выявит разрыв между выдачей mid и записью.
	visibleWriters = 8

	visiblePartitions = 20

	visibleBudget = 300 * time.Millisecond
)

// Раунды продолжаются после перемежения: окно ошибки может быть узким.
func VisibleAsWhole(t *testing.T, pools []Store, reader Store, tenant string) {
	t.Helper()
	writers := make([]Store, visibleWriters)
	for i := range writers {
		writers[i] = pools[i%len(pools)]
	}
	// Свежий канал исключает чужую историю из проверки непрерывности.
	var base [8]byte
	_, _ = rand.Read(base[:]) // crypto/rand.Read не отказывает (Go 1.24+)
	deadline := time.Now().Add(visibleBudget)
	observed := false
	for round := 0; round == 0 || time.Now().Before(deadline); round++ {
		ref := privateRef(t, fmt.Sprintf("%x%016x", base, round))
		if visibleRound(t, writers, reader, tenant, ref) {
			observed = true
		}
	}
	require.Truef(t, observed,
		"ни один раунд не застал перемежения пишущих за %s: проверка видимости при конкурентной записи ничего не проверила",
		visibleBudget)
}

func visibleRound(t *testing.T, writers []Store, reader Store, tenant string, ref channel.Ref) bool {
	t.Helper()
	// Проба без получателей узнаёт счётчик, не добавляя историю.
	probe, err := reader.Commit(t.Context(), tenant, []push.Draft{draft("проба", dayExpiry)})
	require.NoErrorf(t, err, "проба счётчика обязана проходить")
	seen := probe[0].Counter()

	var finished atomic.Int32
	failed := make(chan error, len(writers))
	for w, st := range writers {
		go func() {
			defer finished.Add(1)
			for p := 1; p <= visiblePartitions; p++ {
				drafts := make([]push.Draft, p)
				for i := range drafts {
					drafts[i] = draft(fmt.Sprintf("w%d", w), dayExpiry, ref)
				}
				if _, err := st.Commit(context.Background(), tenant, drafts); err != nil {
					failed <- err
					return
				}
				// Уступить читателю: memory-драйвер иначе может закончить до чтения.
				runtime.Gosched()
			}
		}()
	}

	total := seen + uint64(visiblePartitions*(visiblePartitions+1)/2)*uint64(len(writers))
	var (
		cursor   protocol.MessageID
		previous string
		observed bool
	)
	for seen < total {
		active := len(writers) - int(finished.Load())
		got, err := reader.Since(t.Context(), tenant, []channel.Ref{ref}, cursor)
		require.NoErrorf(t, err, "выборка истории обязана проходить во время записи")
		select {
		case err := <-failed:
			require.NoErrorf(t, err, "Commit партии обязан проходить")
		default:
		}
		for i, m := range got {
			id, err := protocol.MessageIDFromBytes(m.GetId())
			require.NoErrorf(t, err, "mid из истории обязан разбираться")
			// При полном лимите ключа свежий хвост может начинаться позже курсора.
			if i > 0 || len(got) < 100 {
				require.Equalf(t, seen+1, id.Counter(),
					"виден mid %s, а mid со счётчиком %d — ещё нет: партия видна не целиком", id, seen+1)
			}
			if previous != "" && m.GetBody() != previous && active >= 2 {
				observed = true
			}
			previous = m.GetBody()
			seen = id.Counter()
			cursor = id
		}
		if active == 0 {
			require.NotEmptyf(
				t,
				got,
				"запись закончена, а чтение остановилось на счётчике %d из %d: сообщений в истории не хватает",
				seen,
				total,
			)
		}
	}
	return observed
}

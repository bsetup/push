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
	// visibleWriters — пишущих горутин в проверке видимости: при трёх
	// выдачу mid и запись двумя шагами у драйвера в памяти проверка ловила
	// в 0–5 прогонах из 30, при восьми и раундах до visibleBudget — в 30 из
	// 30, если процессоров больше одного (замеры — docs/plans/01-current.md).
	visibleWriters = 8
	// visiblePartitions — партий у каждого пишущего за раунд, размером 1…20.
	visiblePartitions = 20
	// visibleBudget — сколько проверка гоняет раунды на свежих каналах.
	visibleBudget = 300 * time.Millisecond
)

// VisibleAsWhole проверяет видимость партий под конкурентным чтением:
// visibleWriters пишущих горутин поровну раскладываются на pools (один
// экземпляр драйвера или разные пулы на одной базе), reader читает историю
// канала, пока они работают. Каждое чтение обязано видеть непрерывный
// префикс счётчиков.
//
// Раунды идут на свежих каналах до истечения visibleBudget (хотя бы один), и
// хотя бы один обязан застать перемежение — смену пишущего в видимой
// последовательности, пока не закончили хотя бы двое; не застал ни один —
// проверка ничего не проверила, и это красный. Раунды не прекращаются на
// первом перемежении: окно между выдачей mid и записью у сломанного драйвера
// узкое, и каждый следующий раунд — ещё одна возможность его поймать.
func VisibleAsWhole(t *testing.T, pools []Store, reader Store, tenant string) {
	t.Helper()
	writers := make([]Store, visibleWriters)
	for i := range writers {
		writers[i] = pools[i%len(pools)]
	}
	// Свежий канал на каждый раунд: курсор раунда начинается с нуля, и
	// чужая история в канале сломала бы проверку непрерывности.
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

// visibleRound — один раунд: пишущие пишут в канал ref, читатель проверяет
// непрерывность. Возвращает, застал ли раунд перемежение пишущих.
func visibleRound(t *testing.T, writers []Store, reader Store, tenant string, ref channel.Ref) bool {
	t.Helper()
	// Счётчик арендатора к началу раунда: проба без получателей получает
	// mid, а в историю не ложится, и mid раунда идут за ней подряд.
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
				// Уступить читателю: драйвер в памяти без единой точки
				// ожидания иначе дописывает всё раньше первого чтения, если
				// процессор у теста один.
				runtime.Gosched()
			}
		}()
	}

	total := seen + uint64(visiblePartitions*(visiblePartitions+1)/2)*uint64(len(writers)) //nolint:gosec // длина среза неотрицательна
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
			// Ровно сто — предел ключа (FR-30): тогда отдан свежий хвост, и
			// начало выборки законно дальше курсора.
			if i > 0 || len(got) < 100 {
				require.Equalf(t, seen+1, id.Counter(),
					"виден mid %s, а mid со счётчиком %d — ещё нет: партия видна не целиком", id, seen+1)
			}
			// Перемежение — смена пишущего в видимой последовательности,
			// пока пишут хотя бы двое: читатель застал партии разных
			// пишущих посреди их работы.
			if previous != "" && m.GetBody() != previous && active >= 2 {
				observed = true
			}
			previous = m.GetBody()
			seen = id.Counter()
			cursor = id
		}
		if active == 0 {
			require.NotEmptyf(t, got, "запись закончена, а чтение остановилось на счётчике %d из %d: сообщений в истории не хватает",
				seen, total)
		}
	}
	return observed
}

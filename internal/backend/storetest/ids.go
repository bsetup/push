package storetest

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
	"bsetup-push/internal/push"
)

// Состав mid (ADR-0002): старшие 10 цифр — время часов хранилища в секундах,
// младшие 16 — монотонный счётчик арендатора. Порядок выдачи строго растёт, а
// лексикографический порядок совпадает с хронологическим (FR-26, FR-27).

// Счётчик закреплён за арендатором (ADR-0002): партия одного не сдвигает
// счётчик другого, и первые mid двух арендаторов совпадают.
func testCommitCountsPerTenant(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	firstA := commit(t, st, tenantA, draft("a1", dayExpiry, ref), draft("a2", dayExpiry, ref))
	firstB := commit(t, st, tenantB, draft("b1", dayExpiry, ref))

	assert.Equalf(t, uint64(1), firstB[0].Counter(),
		"счётчик %q начинается заново, а не продолжает чужой: выдано %s", tenantB, firstB[0])
	assert.Equalf(t, firstA[0].String(), firstB[0].String(),
		"mid уникален в пределах арендатора, а не глобально (ADR-0002): курсор докачки живёт внутри одного арендатора")
}

// FR-32 и ADR-0002 разом. Две независимые защиты: перевод часов назад не даёт
// значения меньше уже выданного, потому что секундная часть замирает на
// предыдущем максимуме; полная очистка хранилища обнуляет счётчик, но старшие
// цифры — реальное время, и оно после очистки только больше. Обе беды
// одновременно (очистка при переведённых назад часах) не спасает ничто:
// состояние, которым защищаться, лежало в самом хранилище.
func testCommitResilient(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	put(t, st, tenantA, "заводит счётчик", dayExpiry, ref)
	clk.Advance(10 * time.Second)
	issued := put(t, st, tenantA, "через десять секунд", dayExpiry, ref)
	assert.Equalf(t, base.Add(10*time.Second).Unix(), issued.Created().Unix(),
		"старшие цифры %s — время часов хранилища, а не дата запуска кластера (ADR-0002)", issued)
	assert.Lenf(t, issued.String(), 26, "внешний формат mid — 26 десятичных цифр (FR-26), получено %q", issued)

	clk.Set(base.Add(-time.Hour))
	afterSkew := put(t, st, tenantA, "часы назад", dayExpiry, ref)
	assert.Positivef(t, afterSkew.Compare(issued),
		"после перевода часов назад выдано %s, а раньше было %s — курсор докачки поехал бы вспять", afterSkew, issued)
	assert.Equalf(t, issued.Created().Unix(), afterSkew.Created().Unix(),
		"секундная часть обязана замереть на предыдущем максимуме, а не следовать за часами")

	clk.Set(base.Add(time.Minute))
	wiped := newStore(t, clk.options())
	afterWipe := put(t, wiped, tenantA, "после очистки", dayExpiry, ref)
	assert.Equalf(t, uint64(1), afterWipe.Counter(), "очистка хранилища обнуляет счётчик — это и есть проверяемый случай")
	assert.Positivef(t, afterWipe.Compare(afterSkew),
		"после очистки выдано %s, а клиенты уже держат курсор %s — докачка сломалась бы (FR-32)", afterWipe, afterSkew)
}

// Очистка хранилища в ту же секунду, что и последняя выдача, не даёт mid
// меньше уже выданного (FR-32, П5-06): свежий счётчик заводится на секунду
// вперёд. Счётчик, сам заведённый в эту же секунду, такой защиты не даёт —
// поэтому выдача перед очисткой здесь идёт секундами позже.
func testCommitAfterWipeInSameSecond(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	commit(t, st, tenantA, draft("заводит счётчик", dayExpiry, ref))
	clk.Advance(10 * time.Second)
	issued := commit(t, st, tenantA, draft("a", dayExpiry, ref), draft("b", dayExpiry, ref))

	wiped := newStore(t, clk.options())
	after := commit(t, wiped, tenantA, draft("после очистки", dayExpiry, ref))

	assert.Positivef(t, after[0].Compare(issued[1]),
		"после очистки в ту же секунду выдано %s, а клиенты держат курсор %s — докачка встала бы (FR-32)",
		after[0], issued[1])
	assert.Equalf(t, clk.Now().Unix()+1, after[0].Created().Unix(),
		"свежий счётчик заводится на секунду вперёд: выдано %s", after[0])
}

// Выдача атомарна: одновременные партии не дают ни повтора, ни дыры в
// счётчике, и mid каждой партии идут подряд. Проверяется под -race —
// однопоточный оригинал этот класс проблем не проявлял вовсе (NFR-02).
func testCommitConcurrent(t *testing.T, newStore Factory) {
	const (
		workers   = 8
		perWorker = 25
	)
	clk := newClock()
	st := newStore(t, clk.options())
	ref := privateRef(t, chanA)

	var (
		mu     sync.Mutex
		issued []protocol.MessageID
		wg     sync.WaitGroup
	)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				drafts := make([]push.Draft, 1+(w+i)%3)
				for j := range drafts {
					drafts[j] = draft("m", dayExpiry, ref)
				}
				ids, err := st.Commit(context.Background(), tenantA, drafts)
				if !assert.NoErrorf(t, err, "конкурентный Commit обязан проходить") {
					continue
				}
				for j := 1; j < len(ids); j++ {
					assert.Equalf(t, ids[j-1].Counter()+1, ids[j].Counter(), "mid одной партии идут подряд: %s", digits(ids))
				}
				mu.Lock()
				issued = append(issued, ids...)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	sort.Slice(issued, func(i, j int) bool { return issued[i].Compare(issued[j]) < 0 })
	for i, id := range issued {
		require.Equalf(t, uint64(i+1), id.Counter(), //nolint:gosec // i — индекс среза, неотрицателен
			"счётчики обязаны идти без повторов и дыр, начиная с единицы: на месте %d выдано %s", i, id)
	}
}

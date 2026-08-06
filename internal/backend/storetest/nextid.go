package storetest

import (
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol"
)

// Состав mid: старшие 10 цифр — время часов хранилища в секундах, младшие 16 —
// монотонный счётчик арендатора (ADR-0002). Порядок выдачи строго возрастает,
// и лексикографический порядок совпадает с хронологическим (FR-26, FR-27).
func testNextIDMonotonic(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())

	first, err := st.NextID(t.Context(), tenantA)
	require.NoErrorf(t, err, "первый NextID обязан пройти")
	second, err := st.NextID(t.Context(), tenantA)
	require.NoErrorf(t, err, "второй NextID обязан пройти")

	clk.Advance(2 * time.Second)
	third, err := st.NextID(t.Context(), tenantA)
	require.NoErrorf(t, err, "третий NextID обязан пройти")

	assert.Lenf(t, first.String(), 26, "внешний формат mid — 26 десятичных цифр (FR-26), получено %q", first)
	assert.Equalf(t, base.Unix(), first.Created().Unix(),
		"старшие цифры %s — время часов хранилища, а не дата запуска кластера (ADR-0002)", first)
	assert.Equalf(t, uint64(1), first.Counter(), "счётчик арендатора начинается с единицы, как INCR оригинала")
	assert.Equalf(t, uint64(2), second.Counter(), "счётчик растёт на единицу за выдачу")
	assert.Equalf(t, base.Add(2*time.Second).Unix(), third.Created().Unix(),
		"после сдвига часов старшие цифры %s обязаны показывать новую секунду", third)

	assert.Negativef(t, first.Compare(second), "выдача обязана возрастать: %s < %s", first, second)
	assert.Negativef(t, second.Compare(third), "выдача обязана возрастать: %s < %s", second, third)
}

// Счётчик закреплён за арендатором, а не за процессом (ADR-0002): арендаторы
// не делят одну точку конкуренции и не видят интенсивности чужого трафика.
func testNextIDPerTenant(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())

	firstA, err := st.NextID(t.Context(), tenantA)
	require.NoError(t, err)
	secondA, err := st.NextID(t.Context(), tenantA)
	require.NoError(t, err)
	firstB, err := st.NextID(t.Context(), tenantB)
	require.NoError(t, err)

	assert.Equalf(t, uint64(2), secondA.Counter(), "счётчик %q дошёл до двух", tenantA)
	assert.Equalf(t, uint64(1), firstB.Counter(),
		"счётчик %q начинается заново, а не продолжает чужой: получено %s", tenantB, firstB)
	assert.Equalf(t, firstA.String(), firstB.String(),
		"mid уникален в пределах арендатора, а не глобально (ADR-0002): при общем счётчике на процесс эти два значения разошлись бы, "+
			"а курсор докачки всегда живёт внутри одного арендатора")
}

// FR-32 и ADR-0002 разом. Две независимые защиты: перевод часов назад не даёт
// значения меньше уже выданного, потому что секундная часть замирает на
// предыдущем максимуме; полная очистка хранилища обнуляет счётчик, но старшие
// цифры — реальное время, и оно после очистки только больше. Обе беды
// одновременно (очистка при переведённых назад часах) не спасает ничто:
// состояние, которым защищаться, лежало в самом хранилище.
func testNextIDResilient(t *testing.T, newStore Factory) {
	clk := newClock()
	st := newStore(t, clk.options())

	issued, err := st.NextID(t.Context(), tenantA)
	require.NoError(t, err)

	clk.Set(base.Add(-time.Hour))
	afterSkew, err := st.NextID(t.Context(), tenantA)
	require.NoErrorf(t, err, "перевод часов назад не повод отказывать в выдаче")
	assert.Positivef(t, afterSkew.Compare(issued),
		"после перевода часов назад выдано %s, а раньше было %s — курсор докачки поехал бы вспять", afterSkew, issued)
	assert.Equalf(t, base.Unix(), afterSkew.Created().Unix(),
		"секундная часть обязана замереть на предыдущем максимуме, а не следовать за часами")

	clk.Set(base.Add(time.Minute))
	wiped := newStore(t, clk.options())
	afterWipe, err := wiped.NextID(t.Context(), tenantA)
	require.NoErrorf(t, err, "пересозданное хранилище обязано выдавать идентификаторы")
	assert.Equalf(t, uint64(1), afterWipe.Counter(), "очистка хранилища обнуляет счётчик — это и есть проверяемый случай")
	assert.Positivef(t, afterWipe.Compare(afterSkew),
		"после очистки выдано %s, а клиенты уже держат курсор %s — докачка сломалась бы (FR-32)", afterWipe, afterSkew)
}

// Выдача атомарна: одновременные вызовы не дают ни повтора, ни дыры в
// счётчике. Проверяется под -race — однопоточный оригинал этот класс проблем
// не проявлял вовсе (NFR-02).
func testNextIDConcurrent(t *testing.T, newStore Factory) {
	const (
		workers   = 8
		perWorker = 25
	)

	clk := newClock()
	st := newStore(t, clk.options())

	var (
		mu     sync.Mutex
		issued []protocol.MessageID
		wg     sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				id, err := st.NextID(t.Context(), tenantA)
				assert.NoErrorf(t, err, "конкурентный NextID обязан проходить")
				mu.Lock()
				issued = append(issued, id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	require.Lenf(t, issued, workers*perWorker, "каждый вызов обязан вернуть идентификатор")
	sort.Slice(issued, func(i, j int) bool { return issued[i].Compare(issued[j]) < 0 })
	for i := 1; i < len(issued); i++ {
		require.Negativef(t, issued[i-1].Compare(issued[i]),
			"идентификаторы %s и %s совпали: выдача не атомарна", issued[i-1], issued[i])
	}
	assert.Equalf(t, uint64(1), issued[0].Counter(), "счётчик обязан начинаться с единицы: выдано %s", issued[0])
	assert.Equalf(t, uint64(workers*perWorker), issued[len(issued)-1].Counter(),
		"счётчик обязан пройти без дыр до %d: выдано %s", workers*perWorker, digits(issued[len(issued)-1:]))
}

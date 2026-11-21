package bustest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/push"
)

// Часть контракта, которой нужен разрыв связи шины с её транспортом.
// Разорвать связь умеет не всякая фабрика: у драйвера redis это посредник
// между процессом и сервером в тестах драйвера, у будущего драйвера — что-то
// своё. Поэтому разрыв — необязательная возможность фабрики, а не часть
// Factory: драйвер, умеющий его, вызывает RunBreaks рядом с Run. Сама
// проверка — свойство порта (push.Bus, отметки Broken и Resumed), а не
// драйвера, и потому живёт здесь.

// Link — связь одной шины с транспортом: Break рвёт её (открытые соединения
// закрываются, новые не устанавливаются), Repair возвращает.
type Link interface {
	Break()
	Repair()
}

// BreakFactory открывает шину инстанса со своей связью, которую контракт
// рвёт; остальное — как у Factory.
type BreakFactory func(t *testing.T, o Options) (push.Bus, Link)

// RunBreaks прогоняет часть контракта порта Bus, которой нужен разрыв связи
// (NFR-10).
func RunBreaks(t *testing.T, newBus BreakFactory) {
	t.Helper()

	t.Run("пропущенное за разрыв приходит после Resumed по порядку", func(t *testing.T) {
		testMissedArriveAfterResumed(t, newBus)
	})
}

// Конверты, опубликованные соседом, пока связь подписчика порвана, приходят
// после восстановления пачкой в отметке Resumed — в порядке публикации и с
// номерами (ADR-0080, FR-66). Отметке предшествует Broken, одна на разрыв; за
// ней поток идёт живыми конвертами.
func testMissedArriveAfterResumed(t *testing.T, newBus BreakFactory) {
	a, _ := newBus(t, Options{Origin: originA})
	b, link := newBus(t, Options{Origin: originB})
	stream := subscribe(t, b)

	link.Break()
	require.Truef(t, receive(t, stream).Broken, "первым после разрыва связи обязана идти отметка Broken")
	want := []string{"первое за разрыв", "второе за разрыв", "третье за разрыв"}
	for i, body := range want {
		env := envelope(t, body)
		env.Seq = seqA + uint64(i)
		publish(t, a, env)
	}
	link.Repair()

	got := receive(t, stream)
	require.Truef(t, got.Resumed, "после восстановления связи шина с хранением ставит Resumed: %+v", got)
	require.Lenf(t, got.Missed, len(want), "пачка обязана нести всё пропущенное за разрыв: %+v", got.Missed)
	for i, body := range want {
		assert.Equalf(t, body, got.Missed[i].Message.GetBody(), "конверт %d пачки — на своём месте", i)
		assert.Equalf(t, seqA+uint64(i), got.Missed[i].Seq, "конверт %d пачки несёт номер издателя", i)
	}

	publish(t, a, envelope(t, "после восстановления"))
	assert.Equalf(t, "после восстановления", receive(t, stream).Message.GetBody(),
		"за отметкой поток идёт живыми конвертами, без повтора пропущенного")
}

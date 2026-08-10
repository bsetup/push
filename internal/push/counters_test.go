package push

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/protocol/pb"
)

// countersSpy — суточные счётчики глазами ядра.
type countersSpy struct {
	mu    sync.Mutex
	kinds []string
}

func (c *countersSpy) Message(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kinds = append(c.kinds, kind)
}

func (c *countersSpy) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.kinds...)
}

// Каждое опубликованное сообщение считается по своему полю type, и значение
// уходит в счётчик как есть: свести незаполненный тип к «unknown» — правило
// самого счётчика (docs/compatibility.md §9.2, application.js:178).
func TestPublishedMessagesAreCountedByType(t *testing.T) {
	spy := &countersSpy{}
	core := newCore(t, Options{Counters: spy})

	first := message("здравствуйте", 60, privateReceiver(t, chanPrivate))
	first.Type = "im_message"
	second := message("и вам", 60, privateReceiver(t, chanPrivate))

	_, err := core.Publish(t.Context(), request(t, Trusted, batch(incoming(first, second))))
	require.NoErrorf(t, err, "публикация обязана пройти")

	assert.Equalf(t, []string{"im_message", ""}, spy.messages(),
		"каждое сообщение обязано попасть в счётчик со своим типом, незаполненный — пустой строкой")
}

// Отвергнутый батч не считается: у оригинала счётчик стоит внутри publish, за
// проверкой получателей (application.js:172-178).
func TestRejectedBatchIsNotCounted(t *testing.T) {
	spy := &countersSpy{}
	core := newCore(t, Options{Counters: spy})

	_, err := core.Publish(t.Context(), request(t, Untrusted,
		batch(incoming(message("тело", 60, &pb.Receiver{Id: idBytes(t, chanPrivate), IsPrivate: true})))))

	require.Errorf(t, err, "приватный канал недоверенному запрещён (FR-10)")
	assert.Emptyf(t, spy.messages(), "неопубликованное сообщение в счётчик попадать не должно")
}

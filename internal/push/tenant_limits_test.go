package push

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/config"
	"bsetup-push/internal/hub"
)

// Нулевой лимит арендатора означает «не задан» и берётся из общих (FR-44):
// валидатор конфигурации нулей не пропускает, но арендатор, собранный не из
// файла, лимитов может не нести, и лимит в ноль сообщений отверг бы любую его
// публикацию. Тест убивает мутантов P06-zero-limit-not-inherited и
// S04-maxpayload-no-inheritance.
func TestTenantZeroLimitsAreInheritedFromGlobal(t *testing.T) {
	core := newCore(t, Options{})
	tn := tenantWithLimits(t, config.Limits{})

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: tn, Trust: Trusted,
		Batch: batch(incoming(messages(t, 2)...))})

	require.NoErrorf(t, err, "два сообщения при нулевом лимите арендатора и общем в сто обязаны приниматься")
	assert.Equalf(t, testLimits().MaxPayload, core.MaxPayload(tn),
		"предел тела арендатора без своего значения — общий")
}

// Неположительный горизонт message_ttl потолка не ставит: потолок expiry в
// ноль секунд делал бы каждое сообщение эфемерным. Валидатор такой горизонт не
// пропускает, но ядро на него не полагается. Тест убивает мутанта
// P07-ttl0-makes-ephemeral.
func TestZeroMessageTTLLeavesExpiryUncapped(t *testing.T) {
	limits := testLimits()
	limits.MessageTTL = 0
	expiry := deliveredExpiry(t, limits, 3600)

	assert.Equalf(t, uint32(3600), expiry, "нулевой горизонт не урезает expiry до нуля")
}

// Отрицательный горизонт потолка не ставит: секунды длительности ниже нуля
// приводятся к нулю без переполнения в uint32 (минус пять секунд дали бы
// 2³²−5). Только этот тест убивает мутанта P11-ttlSeconds-negative-wraps.
func TestNegativeMessageTTLDoesNotWrapIntoCeiling(t *testing.T) {
	limits := testLimits()
	limits.MessageTTL = config.Duration(-5 * time.Second)
	expiry := deliveredExpiry(t, limits, math.MaxUint32)

	assert.Equalf(t, uint32(math.MaxUint32), expiry, "отрицательный горизонт не урезает expiry")
}

// deliveredExpiry публикует одно сообщение с названным expiry при общих
// лимитах limits и арендаторе без своих и возвращает expiry, дошедший до
// подписчика.
func deliveredExpiry(t *testing.T, limits config.Limits, expiry uint32) uint32 {
	t.Helper()
	h := hub.New(hub.Options{})
	core := newCore(t, Options{Hub: h, Limits: limits})
	tn := tenantWithLimits(t, config.Limits{})
	conn := h.Add(tn.ID, []channel.Ref{ref(t, chanPrivate)}, 0)

	_, err := core.Publish(t.Context(), PublishRequest{Tenant: tn, Trust: Trusted,
		Batch: batch(incoming(message("тело", expiry, privateReceiver(t, chanPrivate))))})
	require.NoErrorf(t, err, "публикация обязана приниматься")
	return receive(t, conn).GetExpiry()
}

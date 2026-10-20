package memory

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/backend/presencetest"
	"bsetup-push/internal/channel"
	"bsetup-push/internal/push"
)

// Контрактный набор порта Presence, единый для всех драйверов (NFR-10):
// драйвер не переписывает проверки, а подставляет фабрику.
func TestPresenceSatisfiesPortContract(t *testing.T) {
	presencetest.Run(t, func(t *testing.T, o presencetest.Options) push.Presence {
		p := NewPresence(PresenceOptions{Now: o.Now, OnlineTTL: o.OnlineTTL, OnlineDelta: o.OnlineDelta})
		t.Cleanup(func() { _ = p.Close() })
		return p
	})
}

// Умолчания драйвера — умолчания FR-33: пустые опции обязаны давать 120 + 10
// секунд, а не «ноль», который протухал бы метку в тот же миг.
func TestPresenceDefaultsToDocumentedLifetime(t *testing.T) {
	p := NewPresence(PresenceOptions{})
	t.Cleanup(func() { _ = p.Close() })

	id, err := channel.ParseID("aa000000000000000000000000000001")
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")
	ref := []channel.Ref{{Private: id}}

	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "метка на умолчаниях обязана быть живой, а не мгновенно протухшей")
}

// Срок метки на умолчаниях — ровно 130 секунд, online_ttl + online_delta
// (FR-33): жива на 129-й секунде, мертва на 131-й. Контрактный набор проверяет
// то же на значениях, которые передаёт сам; здесь — что их сумма и есть
// умолчание драйвера.
func TestPresenceDefaultLifetimeIsHundredThirtySeconds(t *testing.T) {
	at := time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	p := NewPresence(PresenceOptions{Now: func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at
	}})
	t.Cleanup(func() { _ = p.Close() })
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(d)
	}
	id, err := channel.ParseID("aa000000000000000000000000000001")
	require.NoErrorf(t, err, "идентификатор канала обязан разбираться")
	ref := []channel.Ref{{Private: id}}
	require.NoErrorf(t, p.Touch(t.Context(), "portal-a", ref), "отметка присутствия обязана пройти")

	advance(129 * time.Second)
	got, err := p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{true}, got, "на 129-й секунде метка на умолчаниях ещё жива")

	advance(2 * time.Second)
	got, err = p.Online(t.Context(), "portal-a", ref)
	require.NoErrorf(t, err, "чтение присутствия обязано пройти")
	assert.Equalf(t, []bool{false}, got, "на 131-й секунде метка на умолчаниях протухла: срок — 120 + 10 секунд")
}

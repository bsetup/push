package memory

import (
	"testing"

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

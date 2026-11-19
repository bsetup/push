package tenant

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// markCase — случай проверки пометок отказа 4036. Пометка задаёт атрибут cause
// записи о потерянной публикации (ADR-0075, п. 12; ADR-0076, п. 6): логин
// Basic, учтённый реестром, или облачный clientId. Логин, которого реестр не
// учёл, отказа не вызывает; 4036 по clientId обычного режима и по отключённому
// арендатору префикса или хоста пометки не несёт.
type markCase struct {
	name string
	sel  Selector
	// login и cloud — какую пометку отказ обязан нести; обе false — без пометок.
	login, cloud bool
}

// checkMarks — каждый селектор отвергается 4036 и несёт только свою пометку.
func checkMarks(t *testing.T, r *Registry, cases []markCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := r.Resolve(t.Context(), c.sel)

			require.ErrorIsf(t, err, ErrUnknownTenant, "селектор %+v — 4036", c.sel)
			assert.Equalf(t, c.login, errors.Is(err, ErrRefusedByLogin), "пометка логина у отказа: %v", err)
			assert.Equalf(t, c.cloud, errors.Is(err, ErrRefusedByCloudClientID), "пометка облачного clientId: %v", err)
		})
	}
}

// Логин помечает отказ, только когда реестр его учёл и он сам разошёлся с
// союзом: не называет включённого арендатора, называет не того, кого clientId
// или префикс пути.
func TestResolveMarksRefusalsCausedByLogin(t *testing.T) {
	checkMarks(t, basicUnion(t), []markCase{
		{name: "неизвестный логин", sel: Selector{User: "nobody"}, login: true},
		{name: "логин отключённого", sel: Selector{User: "off"}, login: true},
		{name: "логин и clientId разных", sel: Selector{User: "a", ClientID: "client-b"}, login: true},
		{name: "логин и неизвестный clientId", sel: Selector{User: "a", ClientID: "нет"}, login: true},
		{name: "префикс и чужой логин", sel: Selector{Prefix: "a", User: "b"}, login: true},
		{name: "неизвестный clientId без логина", sel: Selector{ClientID: "нет"}},
		{name: "префикс отключённого с логином", sel: Selector{Prefix: "off", User: "off"}},
		{name: "отключённый Host", sel: Selector{Host: "off.example.org"}},
	})

	checkMarks(t, multiTenantRegistry(t), []markCase{
		{name: "логин без basic-арендатора не учтён", sel: Selector{User: "nobody", ClientID: "нет"}},
	})
}

// Облачный clientId помечает отказ, когда не назвал включённого арендатора или
// разошёлся с префиксом пути, и при единственном арендаторе тоже. clientId
// обычного режима — свободной формы и пометки не даёт.
func TestResolveMarksRefusalsCausedByCloudClientID(t *testing.T) {
	r := NewRegistry(Default{CloudMode: true, Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: cloudKeyA, ClientID: cloudClientA, Hosts: []string{"a.example.org"}, Enabled: true},
		{ID: "off", Key: cloudKeyB, ClientID: cloudClientB, Enabled: false},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "облачные арендаторы загружаются")
	checkMarks(t, r, []markCase{
		{name: "неизвестный clientId", sel: Selector{ClientID: "1" + cloudClientA[1:]}, cloud: true},
		{name: "clientId отключённого", sel: Selector{ClientID: cloudClientB}, cloud: true},
		{
			name: "префикс и чужой clientId", sel: Selector{Prefix: "a", ClientID: cloudClientB}, cloud: true,
		},
		{name: "префикс отключённого", sel: Selector{Prefix: "off", ClientID: cloudClientB}},
		{name: "префикс, которого нет", sel: Selector{Prefix: "gone"}},
	})

	single := NewRegistry(Default{CloudMode: true, Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: cloudKeyA, ClientID: cloudClientA, Enabled: true},
	}))
	require.NoErrorf(t, single.Reload(t.Context()), "единственный облачный арендатор загружается")
	checkMarks(t, single, []markCase{
		{name: "единственный и чужой clientId", sel: Selector{ClientID: cloudClientB}, cloud: true},
	})

	checkMarks(t, multiTenantRegistry(t), []markCase{
		{name: "clientId обычного режима", sel: Selector{ClientID: cloudClientA}},
	})
}

package tenant

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Секреты публикации basic-арендаторов: знаки из [A-Za-z0-9._~-], не короче
// config.minPublishSecretBytes, у каждого свой (ADR-0075, п. 4).
var (
	secretA   = strings.Repeat("a", 40)
	secretOff = strings.Repeat("o", 40)
)

// basicUnion — обычный режим с basic-арендатором в союзе: логин Basic —
// селектор (ADR-0075, п. 5). a — basic, b — network, off — отключённый basic.
func basicUnion(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{
			ID: "a", Key: "key-a", ClientID: "client-a", Hosts: []string{"a.example.org"}, Enabled: true,
			PublishAuth: config.PublishAuthBasic, PublishSecret: secretA,
		},
		{ID: "b", Key: "key-b", ClientID: "client-b", Hosts: []string{"b.example.org"}, Enabled: true, PublishAuth: network},
		{
			ID: "off", Key: "key-off", ClientID: "client-off", Hosts: []string{"off.example.org"}, Enabled: false,
			PublishAuth: config.PublishAuthBasic, PublishSecret: secretOff,
		},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "союз с basic-арендатором обязан загружаться")
	return r
}

type resolveCase struct {
	name    string
	sel     Selector
	wantID  string
	wantErr error
}

func checkResolve(t *testing.T, r *Registry, cases []resolveCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Resolve(t.Context(), tc.sel)
			if tc.wantErr != nil {
				require.ErrorIsf(t, err, tc.wantErr, "селектор %+v", tc.sel)
				assert.Nilf(t, got, "при отказе арендатора нет: %+v", tc.sel)
				return
			}
			require.NoErrorf(t, err, "селектор %+v обязан находить арендатора", tc.sel)
			assert.Equalf(t, tc.wantID, got.ID, "селектор %+v нашёл не того арендатора", tc.sel)
		})
	}
}

// Префикс пути — первый признак (ADR-0078): арендатор префикса обязан быть
// включён, предъявленный clientId — его, логин — его id; Host при префиксе не
// учитывается, а неизвестный префикс не откатывается ни на Host, ни на
// единственного.
func TestResolveByPrefix(t *testing.T) {
	checkResolve(t, basicUnion(t), []resolveCase{
		{name: "префикс", sel: Selector{Prefix: "a"}, wantID: "a"},
		{name: "Host при префиксе не учитывается", sel: Selector{Prefix: "a", Host: "b.example.org"}, wantID: "a"},
		{name: "clientId своего арендатора", sel: Selector{Prefix: "a", ClientID: "client-a"}, wantID: "a"},
		{name: "clientId соседа — 4036", sel: Selector{Prefix: "a", ClientID: "client-b"}, wantErr: ErrUnknownTenant},
		{name: "неизвестный clientId — 4036", sel: Selector{Prefix: "a", ClientID: "нет"}, wantErr: ErrUnknownTenant},
		{name: "логин своего id", sel: Selector{Prefix: "a", User: "a"}, wantID: "a"},
		{name: "логин соседа — 4036", sel: Selector{Prefix: "a", User: "b"}, wantErr: ErrUnknownTenant},
		{name: "network-арендатор префикса", sel: Selector{Prefix: "b", Host: "a.example.org"}, wantID: "b"},
		{name: "отключённый — 4036", sel: Selector{Prefix: "off"}, wantErr: ErrUnknownTenant},
		{name: "удалённый — 4036, не Host", sel: Selector{Prefix: "gone", Host: "b.example.org"}, wantErr: ErrUnknownTenant},
		{
			name:    "удалённый — 4036, не clientId",
			sel:     Selector{Prefix: "gone", ClientID: "client-b"},
			wantErr: ErrUnknownTenant,
		},
		{name: "регистр id различается", sel: Selector{Prefix: "A"}, wantErr: ErrUnknownTenant},
	})
}

// Префикс определяет арендатора до ветки единственного: единственный не
// обслуживает запрос, назвавший префиксом другого или предъявивший чужой
// clientId при своём префиксе.
func TestResolvePrefixPrecedesSingleTenant(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: "key-solo", ClientID: "client-solo", Enabled: true},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "единственный арендатор загружается")

	checkResolve(t, r, []resolveCase{
		{name: "свой префикс", sel: Selector{Prefix: "solo", Host: "unknown.example.org"}, wantID: "solo"},
		{name: "удалённый префикс — 4036", sel: Selector{Prefix: "gone"}, wantErr: ErrUnknownTenant},
		{
			name:    "свой префикс, чужой clientId — 4036",
			sel:     Selector{Prefix: "solo", ClientID: "чужой"},
			wantErr: ErrUnknownTenant,
		},
		{name: "без префикса чужой clientId обслуживается", sel: Selector{ClientID: "чужой"}, wantID: "solo"},
	})
}

// Логин Basic — селектор по id наравне с clientId, когда в союзе есть
// basic-арендатор (ADR-0075, п. 6): неизвестный или отключённый — 4036,
// логин и clientId разных арендаторов — 4036, Host при логине не
// учитывается. Без логина арендатора находят clientId, затем Host, и
// basic-арендатора тоже: проверку выберет его способ (AuthorizePublisher).
func TestResolveByBasicLogin(t *testing.T) {
	checkResolve(t, basicUnion(t), []resolveCase{
		{name: "логин", sel: Selector{User: "a"}, wantID: "a"},
		{name: "Host при логине не учитывается", sel: Selector{User: "a", Host: "b.example.org"}, wantID: "a"},
		{name: "логин и clientId одного", sel: Selector{User: "a", ClientID: "client-a"}, wantID: "a"},
		{name: "логин и clientId разных — 4036", sel: Selector{User: "a", ClientID: "client-b"}, wantErr: ErrUnknownTenant},
		{name: "логин и неизвестный clientId — 4036", sel: Selector{User: "a", ClientID: "нет"}, wantErr: ErrUnknownTenant},
		{name: "неизвестный логин — 4036", sel: Selector{User: "nobody", Host: "a.example.org"}, wantErr: ErrUnknownTenant},
		{name: "логин отключённого — 4036", sel: Selector{User: "off"}, wantErr: ErrUnknownTenant},
		{name: "логин network-арендатора", sel: Selector{User: "b"}, wantID: "b"},
		{name: "регистр логина различается", sel: Selector{User: "A"}, wantErr: ErrUnknownTenant},
		{name: "без логина — clientId basic-арендатора", sel: Selector{ClientID: "client-a"}, wantID: "a"},
		{name: "без логина — Host basic-арендатора", sel: Selector{Host: "a.example.org"}, wantID: "a"},
	})
}

// Единственный basic-арендатор не обслуживает «любой запрос», если тот назвал
// логином другого (FR-42, ADR-0075, п. 6); без логина — обслуживает.
func TestResolveSingleBasicTenantRefusesForeignLogin(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: "key-solo", Enabled: true, PublishAuth: config.PublishAuthBasic, PublishSecret: secretA},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "единственный basic-арендатор загружается")

	checkResolve(t, r, []resolveCase{
		{name: "неизвестный логин — 4036", sel: Selector{User: "nobody"}, wantErr: ErrUnknownTenant},
		{name: "свой логин", sel: Selector{User: "solo", Host: "unknown.example.org"}, wantID: "solo"},
		{name: "без логина — единственный", sel: Selector{ClientID: "чужой", Host: "unknown.example.org"}, wantID: "solo"},
	})
}

// Без basic-арендатора в союзе логин не учитывается: однопортальная установка
// за nginx с auth_basic и порталы с network не меняются (FR-42, ADR-0075, п. 5
// и сценарий 1).
func TestResolveIgnoresLoginWithoutBasicTenant(t *testing.T) {
	single := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: "key-solo", Enabled: true},
	}))
	require.NoErrorf(t, single.Reload(t.Context()), "единственный арендатор загружается")
	checkResolve(t, single, []resolveCase{
		{name: "логин nginx auth_basic", sel: Selector{User: "admin"}, wantID: "solo"},
		{name: "логин и чужой clientId", sel: Selector{User: "admin", ClientID: "чужой"}, wantID: "solo"},
	})

	checkResolve(t, multiTenantRegistry(t), []resolveCase{
		{name: "логин не мешает clientId", sel: Selector{User: "nobody", ClientID: "client-b"}, wantID: "b"},
		{name: "логин не мешает Host", sel: Selector{User: "b", Host: "a.example.org"}, wantID: "a"},
		{name: "логин сам арендатора не называет — 4025", sel: Selector{User: "a"}, wantErr: ErrTenantRequired},
		{name: "префикс при чужом логине", sel: Selector{Prefix: "a", User: "nobody"}, wantID: "a"},
	})
}

// Логин — селектор, если в союзе есть basic-арендатор, отключённый тоже
// (ADR-0075, п. 5): признак считает союз, как правило явного объявления, и
// отключение арендатора не меняет того, как находят соседей. Здесь basic —
// только отключённый: неизвестный логин всё равно 4036, а не «логина нет» с
// откатом на clientId соседа.
func TestResolveCountsDisabledBasicTenantForLogins(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: "key-a", ClientID: "client-a", Enabled: true, PublishAuth: network},
		{ID: "b", Key: "key-b", ClientID: "client-b", Enabled: true, PublishAuth: network},
		{
			ID: "off", Key: "key-off", ClientID: "client-off", Enabled: false,
			PublishAuth: config.PublishAuthBasic, PublishSecret: secretOff,
		},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "союз с отключённым basic-арендатором загружается")

	checkResolve(t, r, []resolveCase{
		{
			name:    "неизвестный логин и clientId соседа — 4036",
			sel:     Selector{User: "x", ClientID: "client-b"},
			wantErr: ErrUnknownTenant,
		},
		{name: "логин network-арендатора", sel: Selector{User: "b", ClientID: "client-b"}, wantID: "b"},
		{name: "логин отключённого — 4036", sel: Selector{User: "off"}, wantErr: ErrUnknownTenant},
	})
}

// cloudKey — ключ облачного арендатора: не короче config.MinKeyBytes и свой у
// каждого (ADR-0076, п. 2).
func cloudKey(id string) string { return id + "-" + strings.Repeat("k", 40) }

// Облачный режим (ADR-0076, п. 5): предъявленный clientId обязан совпасть с
// арендатором и при единственном арендаторе; без clientId — Host, затем
// единственный; Authorization не учитывается.
func TestResolveCloudModeRequiresKnownClientID(t *testing.T) {
	single := NewRegistry(Default{CloudMode: true, Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: cloudKey("solo"), ClientID: strings.Repeat("1", 32), Enabled: true},
	}))
	require.NoErrorf(t, single.Reload(t.Context()), "единственный облачный арендатор загружается")
	checkResolve(t, single, []resolveCase{
		{name: "свой clientId", sel: Selector{ClientID: strings.Repeat("1", 32)}, wantID: "solo"},
		{name: "чужой clientId — 4036", sel: Selector{ClientID: strings.Repeat("2", 32)}, wantErr: ErrUnknownTenant},
		{name: "без clientId — единственный", sel: Selector{Host: "unknown.example.org"}, wantID: "solo"},
		{name: "префикс без clientId", sel: Selector{Prefix: "solo"}, wantID: "solo"},
		{name: "Authorization не учитывается", sel: Selector{User: "nobody"}, wantID: "solo"},
	})

	pair := NewRegistry(Default{CloudMode: true, Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: cloudKey("a"), ClientID: strings.Repeat("a", 32), Hosts: []string{"a.example.org"}, Enabled: true},
		{ID: "b", Key: cloudKey("b"), ClientID: strings.Repeat("b", 32), Hosts: []string{"b.example.org"}, Enabled: true},
	}))
	require.NoErrorf(t, pair.Reload(t.Context()), "облачные арендаторы без publish_auth загружаются")
	checkResolve(t, pair, []resolveCase{
		{name: "clientId раньше Host", sel: Selector{ClientID: strings.Repeat("a", 32), Host: "b.example.org"}, wantID: "a"},
		{name: "без clientId — Host", sel: Selector{Host: "b.example.org"}, wantID: "b"},
		{
			name:    "префикс и чужой clientId — 4036",
			sel:     Selector{Prefix: "a", ClientID: strings.Repeat("b", 32)},
			wantErr: ErrUnknownTenant,
		},
		{name: "без признаков — 4025", sel: Selector{User: "a"}, wantErr: ErrTenantRequired},
	})
}

// Known отвечает маршрутизатору, называет ли сегмент пути арендатора
// действующего снимка — отключённого тоже: его префикс получает 4036, а не
// 404 (ADR-0078). Регистр различается, удалённый перезагрузкой — неизвестен.
// Тест убивает мутанта T14-known-skips-disabled.
func TestKnownNamesEveryTenantOfSnapshot(t *testing.T) {
	src := NewConfigSource([]config.Tenant{
		{ID: "a", Key: "key-a", Enabled: true, PublishAuth: network},
		{ID: "off", Key: "key-off", Enabled: false, PublishAuth: network},
	})
	r := NewRegistry(Default{Algo: "sha1"}, src)
	assert.Falsef(t, r.Known("a"), "до загрузки неизвестен никто")
	require.NoErrorf(t, r.Reload(t.Context()), "союз загружается")

	assert.Truef(t, r.Known("a"), "включённый арендатор известен")
	assert.Truef(t, r.Known("off"), "отключённый арендатор известен: его префикс — 4036, а не 404")
	assert.Falsef(t, r.Known("A"), "id сравнивается с учётом регистра")
	assert.Falsef(t, r.Known("gone"), "неизвестный id")
	assert.Falsef(t, r.Known(""), "пустой сегмент не арендатор")

	src.Replace([]config.Tenant{{ID: "off", Key: "key-off", Enabled: true}})
	require.NoErrorf(t, r.Reload(t.Context()), "перезагрузка проходит")
	assert.Falsef(t, r.Known("a"), "удалённый перезагрузкой арендатор неизвестен")
}

// Отказ по логину не цитирует логин: рядом с ним в адресе публикации пароль,
// и перепутанные поля отдали бы секрет журналу (NFR-22).
func TestLoginRefusalDoesNotQuoteLogin(t *testing.T) {
	_, err := basicUnion(t).Resolve(t.Context(), Selector{User: secretA})

	require.ErrorIsf(t, err, ErrUnknownTenant, "неизвестный логин — 4036")
	assert.NotContainsf(t, err.Error(), secretA, "логин в отказе не цитируется: %v", err)
}

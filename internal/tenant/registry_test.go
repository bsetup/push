package tenant

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: HMAC-SHA1 — алгоритм подписи протокола Bitrix (FR-04), не выбор проекта
	"encoding/hex"
	"strings"
	"sync"
	"testing"

	"bsetup-push/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// network — явный способ защиты публикации: при двух и более арендаторах
// обычного режима он объявляется у каждого (FR-62).
const network = config.PublishAuthNetwork

// Ключ и векторы — со стенда оригинала, те же, что в internal/channel.
const (
	regKey     = "labkey0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000labkey"
	regPriv    = "53579c023fc34a1fe22cb57a74ef5ae7"
	regSigPriv = "d5aeff98208394a49fcbaef451332ad69f92bcb9" // HMAC-SHA1(regKey, regPriv)
)

func multiTenantRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: "key-a", ClientID: "client-a", Hosts: []string{"a.example.org"}, Enabled: true, PublishAuth: network},
		{ID: "b", Key: "key-b", ClientID: "client-b", Hosts: []string{"b.example.org"}, Enabled: true, PublishAuth: network},
		{
			ID: "off", Key: "key-off", ClientID: "client-off", Hosts: []string{"off.example.org"}, Enabled: false,
			PublishAuth: network,
		},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "загрузка валидного списка обязана проходить")
	return r
}

// Определение арендатора (FR-41, FR-45): без префикса пути и логина Basic
// clientId из query проверяется раньше заголовка Host; предъявленный, но
// неизвестный или отключённый идентификатор — ErrUnknownTenant (код 4036),
// отсутствие признаков при нескольких арендаторах — ErrTenantRequired (код
// 4025). Тест убивает мутанта T01-host-case-sensitive.
func TestResolveByClientIDAndHost(t *testing.T) {
	r := multiTenantRegistry(t)
	ctx := t.Context()

	cases := []struct {
		name     string
		clientID string
		host     string
		wantID   string
		wantErr  error
	}{
		{name: "по clientId", clientID: "client-a", wantID: "a"},
		{name: "clientId приоритетнее Host", clientID: "client-a", host: "b.example.org", wantID: "a"},
		{name: "по Host без clientId", host: "b.example.org", wantID: "b"},
		{name: "Host сопоставляется без учёта регистра", host: "B.Example.ORG", wantID: "b"},
		{name: "неизвестный clientId — 4036", clientID: "нет-такого", wantErr: ErrUnknownTenant},
		{name: "clientId отключённого арендатора — 4036", clientID: "client-off", wantErr: ErrUnknownTenant},
		{
			name:     "неизвестный clientId не откатывается на Host",
			clientID: "нет-такого",
			host:     "b.example.org",
			wantErr:  ErrUnknownTenant,
		},
		{name: "Host отключённого арендатора — 4036", host: "off.example.org", wantErr: ErrUnknownTenant},
		{name: "ни clientId, ни известного Host — 4025", host: "unknown.example.org", wantErr: ErrTenantRequired},
		{name: "вовсе без признаков — 4025", wantErr: ErrTenantRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Resolve(ctx, Selector{ClientID: tc.clientID, Host: tc.host})
			if tc.wantErr != nil {
				assert.ErrorIsf(t, err, tc.wantErr, "clientID=%q host=%q", tc.clientID, tc.host)
				return
			}
			require.NoErrorf(t, err, "clientID=%q host=%q обязан резолвиться", tc.clientID, tc.host)
			assert.Equalf(t, tc.wantID, got.ID, "какой арендатор разрешился")
		})
	}
}

// Единственный включённый арендатор обычного режима обслуживает запрос без
// префикса пути и логина Basic с любыми clientId и Host: коды 4025 и 4036 на
// таком запросе не возникают (site/content/docs/compatibility/requests.md §4.4, FR-42), и
// однопортальная установка не отличается от установки без мультиарендности.
func TestResolveSingleTenantIgnoresIdentifiers(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: "key-solo", ClientID: "client-solo", Enabled: true},
	}))
	require.NoError(t, r.Reload(t.Context()))

	for _, probe := range [][2]string{
		{"", ""},
		{"чужой-clientId", ""},
		{"", "unknown.example.org"},
		{"чужой-clientId", "unknown.example.org"},
	} {
		got, err := r.Resolve(t.Context(), Selector{ClientID: probe[0], Host: probe[1]})
		require.NoErrorf(t, err, "clientID=%q host=%q: единственный арендатор обязан резолвиться всегда", probe[0], probe[1])
		assert.Equalf(t, "solo", got.ID, "разрешиться обязан единственный арендатор")
	}
}

// Единственный арендатор отключён — портал выключен, и определение арендатора
// отвечает ErrUnknownTenant (FR-42).
func TestResolveSingleDisabledTenantFails(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "solo", Key: "key-solo", Enabled: false},
	}))
	require.NoError(t, r.Reload(t.Context()))

	_, err := r.Resolve(t.Context(), Selector{})
	assert.ErrorIsf(t, err, ErrUnknownTenant, "отключённый единственный арендатор не обслуживается")
}

// Арендаторы только явные (ADR-0067): пустой союз источников — отказ загрузки.
// Пакет config отклоняет конфигурацию без [[tenant]] на разборе; реестр держит
// ту же линию для таблицы БД, которую валидатор не видит. Таблица, опустевшая
// на работающем процессе, действующий снимок не трогает: перечитывание
// отказывает, а арендаторы этого снимка обслуживаются.
func TestReloadFailsWithoutTenants(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"})
	err := r.Reload(t.Context())
	require.Errorf(t, err, "пустой союз источников обязан быть фатальным")
	assert.Containsf(t, err.Error(), "ни один источник не дал арендатора", "отказ называет причину: %v", err)
	assert.Containsf(t, err.Error(), "в основной файл конфигурации или в файл арендаторов из [tenants] include "+
		"(tenants.d)", "отказ называет оба места, где объявляют арендатора: %v", err)
	_, err = r.Resolve(t.Context(), Selector{})
	require.Errorf(t, err, "после неудачной загрузки резолвить нечего")

	table := &fakeTable{}
	table.set(row("portal", regKey, true))
	r = NewRegistry(Default{Algo: "sha1"}, NewSQLSource(table.open(t), config.Limits{}, nil))
	require.NoErrorf(t, r.Reload(t.Context()), "таблица с арендатором загружается")
	table.set()

	err = r.Reload(t.Context())

	require.Errorf(t, err, "опустевшая таблица обязана отвергаться и при перечитывании")
	got, err := r.Resolve(t.Context(), Selector{})
	require.NoErrorf(t, err, "действующий снимок остаётся после отказа перечитывания")
	assert.Equalf(t, "portal", got.ID, "обслуживается арендатор прежнего снимка")
}

// Реестр строит Verifier каждому арендатору с его алгоритмом: арендатор без
// своего algo наследует его из [security], и его sha1-подпись сходится; у
// арендатора со своим sha256 подпись sha1 не сходится.
func TestReloadBuildsVerifiersWithAlgoFallback(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "inherit", Key: regKey, Enabled: true, PublishAuth: network},
		{ID: "own", Key: regKey, Algo: "sha256", ClientID: "client-own", Enabled: true, PublishAuth: network},
	}))
	require.NoError(t, r.Reload(t.Context()))

	inherited, err := r.Resolve(t.Context(), Selector{Prefix: "inherit"})
	require.NoErrorf(t, err, "арендатор без своего алгоритма обязан резолвиться по префиксу")
	assert.Equalf(t, "sha1", inherited.Algo, "арендатор без своего алгоритма наследует его из [security]")
	_, err = inherited.Verifier().ParseChannelID(regPriv+"."+regSigPriv, true)
	require.NoErrorf(t, err, "sha1-подпись обязана сходиться у арендатора с унаследованным sha1")

	got, err := r.Resolve(t.Context(), Selector{ClientID: "client-own"})
	require.NoError(t, err)
	assert.Equalf(t, "sha256", got.Algo, "свой алгоритм арендатора сохраняется")

	_, err = got.Verifier().ParseChannelID(regPriv+"."+regSigPriv, true)
	assert.Errorf(t, err, "sha1-подпись не должна сходиться у sha256-арендатора")
}

// Союз источников, нарушающий правила, отвергается: дубли id, client_id и
// hosts между источниками, негодные id, ключи, алгоритмы и hosts, ошибка
// источника. Правила те же, что у валидатора конфига (FR-41, FR-43),
// применённые к объединённому списку.
func TestReloadRejectsBrokenUnion(t *testing.T) {
	cases := map[string][]Source{
		"дубль id между источниками": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k1", Enabled: true, PublishAuth: network}}),
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k2", Enabled: true, PublishAuth: network}}),
		},
		"дубль client_id между источниками": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k1", ClientID: "c", Enabled: true, PublishAuth: network}}),
			NewConfigSource([]config.Tenant{{ID: "y", Key: "k2", ClientID: "c", Enabled: true, PublishAuth: network}}),
		},
		"пересечение hosts между источниками": {
			NewConfigSource([]config.Tenant{
				{ID: "x", Key: "k1", Hosts: []string{"h.example.org"}, Enabled: true, PublishAuth: network},
			}),
			NewConfigSource([]config.Tenant{
				{ID: "y", Key: "k2", Hosts: []string{"H.example.org"}, Enabled: true, PublishAuth: network},
			}),
		},
		"пустой id": {
			NewConfigSource([]config.Tenant{{Key: "k1", Enabled: true}}),
		},
		"пустой ключ арендатора": {
			NewConfigSource([]config.Tenant{{ID: "x", Enabled: true}}),
		},
		"неизвестный алгоритм": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k1", Algo: "md5", Enabled: true}}),
		},
		"пустой host в списке": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k1", Hosts: []string{""}, Enabled: true}}),
		},
		// Правила id и ключа — те же, что у валидатора (config.CheckTenantID,
		// config.CheckSigningKey): строку таблицы БД валидатор не видит.
		"id с пробелом": {
			NewConfigSource([]config.Tenant{{ID: "a b", Key: "k1", Enabled: true}}),
		},
		"id длиннее предела": {
			NewConfigSource([]config.Tenant{{ID: strings.Repeat("x", config.MaxTenantIDLength+1), Key: "k1", Enabled: true}}),
		},
		"ключ из пробелов": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "   ", Enabled: true}}),
		},
		"ключ-плейсхолдер": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "CHANGE-ME", Enabled: true}}),
		},
		"пробельный host в списке": {
			NewConfigSource([]config.Tenant{{ID: "x", Key: "k1", Hosts: []string{" "}, Enabled: true}}),
		},
		"ошибка источника пробрасывается": {
			NewSQLSource(nil, config.Limits{}, nil),
		},
	}
	for name, sources := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry(Default{Algo: "sha1"}, sources...)
			assert.Errorf(t, r.Reload(t.Context()), "загрузка обязана отвергнуть союз: %s", name)
		})
	}
}

// Тексты ошибок загрузки не содержат ключей (NFR-22): называть арендатора —
// можно, его секрет — нельзя.
func TestReloadErrorsDoNotLeakKeys(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "x", Key: probe, Algo: "md5", Enabled: true},
	}))
	err := r.Reload(t.Context())
	require.Error(t, err)
	assert.NotContainsf(t, err.Error(), probe, "ключ арендатора не должен попадать в ошибку загрузки")
}

// Определение арендатора до первой загрузки возвращает ошибку.
func TestResolveBeforeReloadFails(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"})
	_, err := r.Resolve(t.Context(), Selector{})
	assert.Errorf(t, err, "нельзя резолвить по незагруженному реестру")
}

// Registry — реализация KeyResolver: смена источника ключей не затрагивает
// проверку подписей (NFR-11).
var _ KeyResolver = (*Registry)(nil)

// Реестр из разобранной конфигурации (FromConfig) находит арендатора из
// [[tenant]], и его ключ проверяет подписи портала.
func TestFromConfigEndToEnd(t *testing.T) {
	src := `
[store]
dsn = "/tmp/s.db"

[security]
algo = "sha1"

[[tenant]]
id = "portal"
key = "` + regKey + `"
`
	cfg, _, err := config.Parse([]byte(src), func(string) (string, bool) { return "", false })
	require.NoError(t, err)

	r := FromConfig(cfg)
	require.NoError(t, r.Reload(t.Context()))

	got, err := r.Resolve(t.Context(), Selector{})
	require.NoError(t, err)
	assert.Equalf(t, "portal", got.ID, "резолвится арендатор из [[tenant]]")

	_, err = got.Verifier().ParseChannelID(regPriv+"."+regSigPriv, true)
	assert.NoErrorf(t, err, "ключ арендатора дошёл до Verifier через FromConfig")
}

// Reload и Resolve безопасны при одновременном вызове: фоновая перезагрузка из
// БД не останавливает обслуживание запросов. Гонки ловит детектор.
func TestResolveDuringReloadIsRaceFree(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{{ID: "solo", Key: regKey, Enabled: true}}))
	require.NoError(t, r.Reload(t.Context()))

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// Отказ перезагрузки уходит в канал и разбирается горутиной теста:
	// require.FailNow из чужой горутины завершил бы только её (testifylint
	// go-require).
	reloadErrs := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := r.Reload(context.Background()); err != nil {
					reloadErrs <- err
					return
				}
			}
		}
	}()
	for range 200 {
		_, err := r.Resolve(t.Context(), Selector{})
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-reloadErrs:
		require.NoErrorf(t, err, "перезагрузка во время определения арендатора обязана проходить")
	default:
	}
}

// Диагностический ключ приходит из [security] и действует у каждого арендатора
// (FR-53, site/content/docs/configuration/params.md): запросы им подписывает нагрузочный стенд,
// к порталу он отношения не имеет.
func TestDiagnosticKeyReachesEveryTenantVerifier(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	reg := FromConfig(config.Config{
		Security: config.Security{Algo: "sha1", TestKey: diagKey},
		TenantList: []config.Tenant{
			{ID: "portal-a", Key: "ключ портала A", ClientID: "a", Enabled: true, PublishAuth: network},
			{ID: "portal-b", Key: "ключ портала B", ClientID: "b", Enabled: true, PublishAuth: network},
		},
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр обязан загружаться")

	for _, clientID := range []string{"a", "b"} {
		tn, err := reg.Resolve(t.Context(), Selector{ClientID: clientID})
		require.NoErrorf(t, err, "арендатор %q обязан резолвиться", clientID)

		signed := diagChannel(t, diagKey)
		_, err = tn.Verifier().ParseChannelID(signed, true)
		require.NoErrorf(t, err, "подпись диагностическим ключом обязана приниматься у арендатора %q", clientID)
		require.Truef(t, tn.Verifier().Diagnostic(signed),
			"запрос арендатора %q, подписанный диагностическим ключом, обязан помечаться", clientID)
	}
}

// Без security.test_key механизм выключен: подпись, сделанная им, не сходится.
func TestDiagnosticKeyAbsentWhenNotConfigured(t *testing.T) {
	const diagKey = "диагностический ключ стенда"
	reg := FromConfig(config.Config{
		Security:   config.Security{Algo: "sha1"},
		TenantList: []config.Tenant{{ID: "default", Key: "ключ портала", Enabled: true}},
	})
	require.NoErrorf(t, reg.Reload(t.Context()), "реестр обязан загружаться")

	tn, err := reg.Resolve(t.Context(), Selector{})
	require.NoErrorf(t, err, "единственный арендатор обязан резолвиться")

	_, err = tn.Verifier().ParseChannelID(diagChannel(t, diagKey), true)
	require.Errorf(t, err, "без заданного ключа его подпись сходиться не должна")
}

// diagChannel — CHANNEL_ID приватного канала, подписанный ключом key (схема №1).
func diagChannel(t *testing.T, key string) string {
	t.Helper()
	const id = "53579c023fc34a1fe22cb57a74ef5ae7"
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(id))
	return id + "." + hex.EncodeToString(mac.Sum(nil))
}

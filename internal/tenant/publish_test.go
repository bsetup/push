package tenant

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Право публиковать проверяет способ найденного арендатора (ADR-0075, п. 7):
// network учётных данных не требует, basic — пароль, равный секрету
// публикации; иначе — PublishRefusal с причиной, оборачивающий
// ErrPublishUnauthorized (4026).
func TestAuthorizePublisherFollowsTenantMode(t *testing.T) {
	basic := &Tenant{ID: "a", PublishAuth: config.PublishAuthBasic, PublishSecret: Secret(secretA)}
	open := &Tenant{ID: "b", PublishAuth: config.PublishAuthNetwork}

	cases := []struct {
		name   string
		tenant *Tenant
		creds  Credentials
		reason RefusalReason
	}{
		{name: "network без учётных данных", tenant: open},
		{name: "network с посторонним Basic", tenant: open, creds: Credentials{User: "admin", Password: "x"}},
		{name: "basic с верным паролем", tenant: basic, creds: Credentials{User: "a", Password: Secret(secretA)}},
		{name: "basic без заголовка", tenant: basic, reason: ReasonNoPassword},
		{
			name:   "basic с пустым логином",
			tenant: basic,
			creds:  Credentials{Password: Secret(secretA)},
			reason: ReasonNoPassword,
		},
		{name: "basic с пустым паролем", tenant: basic, creds: Credentials{User: "a"}, reason: ReasonNoPassword},
		{
			name:   "basic с чужим паролем",
			tenant: basic,
			creds:  Credentials{User: "a", Password: Secret(secretOff)},
			reason: ReasonWrongPassword,
		},
		{
			name: "basic с началом секрета", tenant: basic, creds: Credentials{User: "a", Password: Secret(secretA[:39])},
			reason: ReasonWrongPassword,
		},
		{
			name: "basic с секретом и хвостом", tenant: basic, creds: Credentials{User: "a", Password: Secret(secretA + "a")},
			reason: ReasonWrongPassword,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := AuthorizePublisher(tc.tenant, tc.creds)

			if tc.reason == "" {
				require.NoErrorf(t, err, "публикация обязана проходить: %+v", tc.creds)
				return
			}
			require.ErrorIsf(t, err, ErrPublishUnauthorized, "отказ — 4026: %v", err)
			var refusal PublishRefusal
			require.ErrorAsf(t, err, &refusal, "причину достаёт один errors.As: %v", err)
			assert.Equalf(t, tc.reason, refusal.Reason, "причина отказа: %v", err)
		})
	}
}

// Basic-арендатор, найденный без логина по clientId или Host, требует пароль:
// портал B, назвавший A, получает 4026, если A — basic (ADR-0075, п. 7).
// Определение арендатора и проверка идут одним путём, как в транспорте.
// Единственный арендатор без поля — network, и однопортальная установка за
// nginx с auth_basic публикует без пароля (ADR-0075, п. 2 и 5).
func TestAuthorizePublisherAppliesModeOfResolvedTenant(t *testing.T) {
	r := basicUnion(t)
	for _, sel := range []Selector{{ClientID: "client-a"}, {Host: "a.example.org"}} {
		found, err := r.Resolve(t.Context(), sel)
		require.NoErrorf(t, err, "селектор %+v находит basic-арендатора", sel)

		err = AuthorizePublisher(found, Credentials{})

		var refusal PublishRefusal
		require.ErrorAsf(t, err, &refusal, "basic-арендатор без пароля — отказ: %+v", sel)
		assert.Equalf(t, ReasonNoPassword, refusal.Reason, "причина — пароля нет: %+v", sel)
	}

	single := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{{ID: "solo", Key: "key", Enabled: true}}))
	require.NoErrorf(t, single.Reload(t.Context()), "единственный арендатор загружается")
	found, err := single.Resolve(t.Context(), Selector{User: "admin"})
	require.NoErrorf(t, err, "единственный арендатор находится")
	assert.Equalf(t, config.PublishAuthNetwork, found.PublishAuth, "единственный без поля — network (ADR-0075, п. 2)")
	assert.NoErrorf(t, AuthorizePublisher(found, Credentials{User: "admin", Password: "x"}),
		"однопортальная установка за nginx с auth_basic публикует, как прежде")
}

// Способ, которого проверка не знает, публикацию не пропускает и кода 4026 не
// даёт: реестр проставляет способ каждому арендатору обычного режима, и
// незнакомый значит, что проверка разошлась с моделью.
func TestAuthorizePublisherRefusesUnknownMode(t *testing.T) {
	for _, mode := range []string{"", "Basic", "none"} {
		err := AuthorizePublisher(&Tenant{ID: "x", PublishAuth: mode}, Credentials{User: "x", Password: "p"})

		require.Errorf(t, err, "способ %q не пропускает публикацию", mode)
		assert.NotErrorIsf(
			t,
			err,
			ErrPublishUnauthorized,
			"способ %q — не отказ клиенту, а расхождение модели: %v",
			mode,
			err,
		)
	}
}

// basic-арендатор без секрета не открывает публикацию пустым паролем: реестр
// такого не загрузит, но проверка не опирается на это.
func TestAuthorizePublisherRefusesWhenSecretIsEmpty(t *testing.T) {
	bare := &Tenant{ID: "a", PublishAuth: config.PublishAuthBasic}

	for _, creds := range []Credentials{{User: "a"}, {User: "a", Password: "x"}} {
		err := AuthorizePublisher(bare, creds)

		assert.ErrorIsf(t, err, ErrPublishUnauthorized, "пустой секрет не совпадает ни с чем: %+v", creds)
	}
}

// Ни секрет, ни предъявленный пароль не попадают в текст отказа и в вывод
// учётных данных (NFR-22).
func TestPublishRefusalCarriesNoSecret(t *testing.T) {
	basic := &Tenant{ID: "a", PublishAuth: config.PublishAuthBasic, PublishSecret: Secret(secretA)}
	wrong := Credentials{User: "a", Password: Secret(secretOff)}

	err := AuthorizePublisher(basic, wrong)

	require.Errorf(t, err, "чужой пароль отвергается")
	assert.NotContainsf(t, err.Error(), secretA, "секрет в отказе: %v", err)
	assert.NotContainsf(t, err.Error(), secretOff, "предъявленный пароль в отказе: %v", err)
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		assert.NotContainsf(t, fmt.Sprintf(verb, wrong), secretOff, "%s раскрывает пароль учётных данных", verb)
	}
}

// Причину достаёт errors.As и сквозь обёртку обвязки, а сентинел виден
// errors.Is — так код 4026 и метка причины берутся из одной ошибки.
func TestPublishRefusalSurvivesWrapping(t *testing.T) {
	wrapped := fmt.Errorf("публикация арендатора %q: %w", "a", PublishRefusal{Reason: ReasonWrongPassword})

	var refusal PublishRefusal
	require.ErrorAsf(t, wrapped, &refusal, "причина видна сквозь обёртку: %v", wrapped)
	assert.Equalf(t, ReasonWrongPassword, refusal.Reason, "причина та же")
	require.ErrorIsf(t, wrapped, ErrPublishUnauthorized, "сентинел виден сквозь обёртку: %v", wrapped)
	assert.Truef(t, strings.HasPrefix(refusal.Error(), ErrPublishUnauthorized.Error()),
		"текст отказа начинается текстом сентинела: %q", refusal.Error())
}

// Текст отказа называет причину: у каждой своя фраза, а причина без фразы —
// значением метки, и запись не теряет, за что отказано.
func TestPublishRefusalNamesItsReason(t *testing.T) {
	texts := map[string]RefusalReason{}
	for _, reason := range []RefusalReason{ReasonNoPassword, ReasonWrongPassword} {
		text := PublishRefusal{Reason: reason}.Error()
		prev, dup := texts[text]
		assert.Falsef(t, dup, "у причин %q и %q один текст: %q", prev, reason, text)
		texts[text] = reason
	}
	assert.Containsf(t, PublishRefusal{Reason: "other_reason"}.Error(), "other_reason",
		"причина без своей фразы называется значением")
}

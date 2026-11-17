package tenant

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bsetup-push/internal/config"
)

// Отказ 4036 цитирует clientId из query, а присылает его клиент: запись об
// отказе росла бы с запросом до max_header_bytes. В тексте — не больше
// maxQuotedClientID байт идентификатора, остальное постоянно.
func TestUnknownClientIDIsQuotedBoundedInRefusal(t *testing.T) {
	r := multiTenantRegistry(t)

	_, short := r.Resolve(t.Context(), Selector{ClientID: "x"})
	require.ErrorIsf(t, short, ErrUnknownTenant, "неизвестный clientId — 4036")
	fixed := len(short.Error()) - len("x")

	for name, clientID := range map[string]string{
		"1 МиБ латиницы":                strings.Repeat("a", 1<<20),
		"1 МиБ кириллицы":               strings.Repeat("я", 1<<19),
		"ровно предел":                  strings.Repeat("a", maxQuotedClientID),
		"сразу за пределом":             strings.Repeat("a", maxQuotedClientID+1),
		"предел посреди символа":        strings.Repeat("a", maxQuotedClientID-1) + "я" + strings.Repeat("b", 100),
		"предел внутри четырёхбайтовой": strings.Repeat("a", maxQuotedClientID-2) + "😀" + strings.Repeat("b", 100),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.Resolve(t.Context(), Selector{ClientID: clientID})

			require.ErrorIsf(t, err, ErrUnknownTenant, "неизвестный clientId — по-прежнему 4036")
			// Многоточие усечения — три байта.
			assert.LessOrEqualf(t, len(err.Error()), fixed+maxQuotedClientID+len("…"),
				"текст отказа не длиннее постоянной части и %d байт идентификатора, получено %d байт",
				maxQuotedClientID, len(err.Error()))
			assert.Truef(t, utf8.ValidString(err.Error()), "усечение не рвёт символ посреди: %q", err.Error())
		})
	}
}

// Короткий clientId цитируется целиком и без пометки усечения: оператор ищет
// по записи именно то, что прислали.
func TestShortUnknownClientIDIsQuotedWhole(t *testing.T) {
	_, err := multiTenantRegistry(t).Resolve(t.Context(), Selector{ClientID: "нет-такого"})

	require.ErrorIsf(t, err, ErrUnknownTenant, "неизвестный clientId — 4036")
	require.ErrorContainsf(t, err, `"нет-такого"`, "идентификатор в пределе цитируется целиком: %v", err)
	assert.NotContainsf(t, err.Error(), "…", "пометка усечения только у усечённого: %v", err)
}

// All отдаёт копии: хосты у читателя — свой срез. Иначе правка читателя
// переписала бы хосты действующего арендатора, которого находит Resolve.
func TestAllReturnsCopiesOfHosts(t *testing.T) {
	r := NewRegistry(Default{Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "a", Key: "key-a", Hosts: []string{"a.example.org"}, Enabled: true},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "загрузка валидного списка обязана проходить")

	first := r.All()
	require.Lenf(t, first, 1, "арендатор один")
	first[0].Hosts[0] = "испорчено.example.org"

	again := r.All()
	assert.Equalf(t, []string{"a.example.org"}, again[0].Hosts, "правка копии не доходит до реестра")
	got, err := r.Resolve(t.Context(), Selector{})
	require.NoErrorf(t, err, "единственный арендатор резолвится")
	assert.Equalf(t, []string{"a.example.org"}, got.Hosts, "действующий арендатор не затронут правкой копии")
}

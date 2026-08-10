package tenant

import (
	"context"
	"testing"

	"bsetup-push/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FR-50: inspect показывает список арендаторов, и показывать он обязан весь
// союз источников — резолюция по clientId и Host на этот вопрос не отвечает,
// потому что арендатор без обоих признаков ни одним из них не находится.
func TestAllReturnsEveryTenantOfEverySource(t *testing.T) {
	r := NewRegistry(Default{Key: "unused", Algo: "sha1"},
		NewConfigSource([]config.Tenant{
			{ID: "из-конфига", Key: "key-a", Enabled: true},
			{ID: "без-признаков", Key: "key-b", Enabled: true},
		}),
		staticSource{{ID: "из-базы", Key: "key-c", Enabled: true}},
	)
	require.NoErrorf(t, r.Reload(t.Context()), "загрузка валидного списка обязана проходить")

	all := r.All()

	ids := make([]string, 0, len(all))
	for _, tt := range all {
		ids = append(ids, tt.ID)
	}
	assert.Equalf(t, []string{"без-признаков", "из-базы", "из-конфига"}, ids,
		"весь союз источников в порядке идентификатора: %v", ids)
}

// Отключённый арендатор из списка не пропадает: диагностика начинается ровно с
// вопроса «почему этот портал получает 4036», и ответ на него — строка со
// снятым признаком включённости.
func TestAllKeepsDisabledTenant(t *testing.T) {
	r := NewRegistry(Default{Key: "unused", Algo: "sha1"}, NewConfigSource([]config.Tenant{
		{ID: "живой", Key: "key-a", Enabled: true},
		{ID: "выключенный", Key: "key-b", Enabled: false},
	}))
	require.NoErrorf(t, r.Reload(t.Context()), "загрузка валидного списка обязана проходить")

	all := r.All()

	require.Lenf(t, all, 2, "выключенный арендатор обязан оставаться в списке: %+v", all)
	assert.Falsef(t, all[0].Enabled, "признак включённости обязан доезжать до выдачи: %+v", all[0])
}

// Неявный default виден так же, как явные записи: однопортальная установка
// иначе увидела бы в inspect пустой список там, где арендатор всё-таки есть
// (FR-42).
func TestAllShowsImplicitDefault(t *testing.T) {
	r := NewRegistry(Default{Key: "ключ", Algo: "sha256"})
	require.NoErrorf(t, r.Reload(t.Context()), "пустой список с ключом обязан давать неявного default")

	all := r.All()

	require.Lenf(t, all, 1, "неявный арендатор ровно один: %+v", all)
	assert.Equalf(t, DefaultID, all[0].ID, "идентификатор неявного арендатора")
	assert.Equalf(t, "sha256", all[0].Algo, "алгоритм неявного арендатора берётся из [security]")
}

// До первой загрузки списка нет: All отвечает пустотой, а не паникой на
// неинициализированном снимке.
func TestAllOnUnloadedRegistryIsEmpty(t *testing.T) {
	r := NewRegistry(Default{Key: "ключ", Algo: "sha1"})

	assert.Emptyf(t, r.All(), "незагруженный реестр обязан отдавать пустой список")
}

// staticSource — источник-двойник вместо таблицы БД: All обязан собирать союз
// источников, а не только конфиг, и второй источник здесь именно для этого.
type staticSource []Tenant

func (s staticSource) Load(context.Context) ([]Tenant, error) { return s, nil }

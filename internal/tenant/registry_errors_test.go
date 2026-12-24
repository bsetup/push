package tenant

import (
	"testing"

	"bsetup-push/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReloadNamesBrokenTenantByIDNotPosition(t *testing.T) {
	cases := map[string]struct {
		broken config.Tenant
		want   string
	}{
		"негодный id": {config.Tenant{ID: "a b", Key: "key-b", Enabled: true}, `арендатор "a b": в id допустимы`},
		"id не задан": {config.Tenant{Key: "key-b", Enabled: true}, "у арендатора не задан id"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry(Default{Algo: "sha1"},
				NewConfigSource([]config.Tenant{{ID: "fine", Key: "key-a", Enabled: true}}),
				NewConfigSource([]config.Tenant{c.broken}))

			err := r.Reload(t.Context())

			require.Errorf(t, err, "союз с арендатором %+v обязан отвергаться", c.broken)
			assert.Containsf(t, err.Error(), c.want, "отказ обязан называть арендатора по id или причиной: %v", err)
			assert.NotContainsf(t, err.Error(), "№", "порядковый номер арендатора в отказе: %v", err)
			assert.NotContainsf(t, err.Error(), `id = ""`, "пустой id не называется пустой строкой: %v", err)
		})
	}
}

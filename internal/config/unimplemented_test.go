package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloudGateRefusal — отказ временного заслона облачного режима целиком:
// единственное нарушение конфигурации, которую он отвергает.
const cloudGateRefusal = "конфигурация неработоспособна:\n  - server.cloud_mode = true: облачный режим ещё не " +
	"реализован — сервер не проверял бы подпись публикации (ADR-0076)"

// Временный заслон облачного режима: схема его знает, а сервер подпись
// публикации ещё не проверяет — конфигурация отвергается при старте, а не
// поднимает сервер, молча пропускающий публикацию без проверки. Тест
// снимается вместе с заслоном.
func TestCloudModeIsRefusedUntilImplemented(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		vars []string
	}{
		"файлом":     {cloudMain, nil},
		"переменной": {minimalSrc, []string{"BSPUSH_SERVER_CLOUD_MODE", "true"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), env(c.vars...))

			require.Errorf(t, err, "облачный режим %s обязан отвергаться", name)
			assert.Containsf(t, err.Error(), "server.cloud_mode = true: облачный режим ещё не реализован",
				"отказ называет нереализованное: %v", err)
		})
	}
}

// basic исполняется — проверку пароля делает транспорт (ADR-0075), — и
// конфигурация с ним принимается при старте и при перечитывании.
func TestBasicTenantIsAcceptedAtStartAndReload(t *testing.T) {
	basicPortal := undeclaredPortal("a") + "publish_auth = \"basic\"\npublish_secret = \"" + secretA + "\"\n"

	fresh := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", basicPortal)
	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))

	next, err := running.WithTenantsOf(fresh)

	require.NoErrorf(t, err, "перечитывание с basic-арендатором обязано приниматься: %v", err)
	require.Lenf(t, next.TenantList, 1, "арендатор перечитан")
	assert.Equalf(t, PublishAuthBasic, next.TenantList[0].PublishAuth, "способ защиты — basic")
	assert.Equalf(t, secretA, next.TenantList[0].PublishSecret, "секрет публикации перечитан")
}

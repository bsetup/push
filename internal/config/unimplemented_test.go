package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Временный заслон до шагов 5–6 плана: схема знает basic и облачный режим,
// а сервер их ещё не исполняет — конфигурация с ними отвергается при старте
// и при перечитывании, а не поднимает сервер, молча пропускающий публикацию
// без проверки. Тест снимается вместе с заслоном.
func TestUnimplementedPublishModesAreRefused(t *testing.T) {
	const basicTenant = "[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\npublish_auth = \"basic\"\n" +
		"publish_secret = \"" + secretA + "\"\n[store]\ndsn = \"/tmp/s.db\"\n"
	for name, c := range map[string]struct {
		src  string
		vars []string
		want string
	}{
		"облачный режим файлом":     {cloudMain, nil, "server.cloud_mode = true: облачный режим ещё не реализован"},
		"облачный режим переменной": {minimalSrc, []string{"BSPUSH_SERVER_CLOUD_MODE", "true"}, "server.cloud_mode = true: облачный режим ещё не реализован"},
		"basic": {basicTenant, nil, `арендатор "default": publish_auth = "basic" ещё не реализован`},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), env(c.vars...))

			require.Errorf(t, err, "%s: конфигурация обязана отвергаться до шагов 5–6", name)
			assert.Containsf(t, err.Error(), c.want, "отказ называет нереализованное: %v", err)
			assert.NotContainsf(t, err.Error(), secretA, "отказ не цитирует секрет: %v", err)
		})
	}

	running := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	fresh := loaded(t, "config.toml", tenantsMain, "tenants.d/a.toml", portal("a"))
	fresh.TenantList[0].PublishAuth = PublishAuthBasic
	fresh.TenantList[0].PublishSecret = secretA

	_, err := running.WithTenantsOf(fresh)

	require.Errorf(t, err, "перечитывание с basic-арендатором обязано отвергаться до шага 5")
	assert.Containsf(t, err.Error(), `publish_auth = "basic" ещё не реализован`, "отказ перечитывания: %v", err)
}

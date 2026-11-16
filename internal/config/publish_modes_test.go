package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Облачный режим исполняется — подпись публикации проверяет транспорт
// (ADR-0076), — и конфигурация с ним принимается при старте, файлом и
// переменной, и при перечитывании арендаторов.
func TestCloudModeIsAcceptedAtStartAndReload(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		vars []string
	}{
		"файлом": {cloudMain, nil},
		"переменной": {
			"[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + "client_id = \"" + cloudClientA + "\"\n",
			[]string{"BSPUSH_SERVER_CLOUD_MODE", "true"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := Parse([]byte(c.src), env(c.vars...))

			require.NoErrorf(t, err, "облачный режим %s принимается: %v", name, err)
			assert.Truef(t, cfg.Server.CloudMode, "облачный режим включён")
			require.Lenf(t, cfg.TenantList, 1, "облачный арендатор один")
			assert.Equalf(t, cloudClientA, cfg.TenantList[0].ClientID, "clientId — хеш лицензии")
			assert.Emptyf(t, cfg.TenantList[0].PublishAuth, "способа защиты у облачного арендатора нет")
		})
	}

	cloudMainNoTenant := "[server]\ncloud_mode = true\n[store]\ndsn = \"/tmp/s.db\"\n" +
		"[tenants]\ninclude = [\"tenants.d/*.toml\"]\n"
	portalB := "[[tenant]]\nid = \"portal-b\"\nkey = \"" + key32 + "-b\"\nclient_id = \"" + cloudClientB + "\"\n"
	running := loaded(t, "config.toml", cloudMainNoTenant, "tenants.d/a.toml",
		"[[tenant]]\nid = \"portal-a\"\nkey = \""+key32+"-a\"\nclient_id = \""+cloudClientA+"\"\n")
	fresh := loaded(t, "config.toml", cloudMainNoTenant, "tenants.d/a.toml",
		"[[tenant]]\nid = \"portal-a\"\nkey = \""+key32+"-a\"\nclient_id = \""+cloudClientA+"\"\n",
		"tenants.d/b.toml", portalB)

	next, err := running.WithTenantsOf(fresh)

	require.NoErrorf(t, err, "перечитывание облачных арендаторов принимается: %v", err)
	require.Lenf(t, next.TenantList, 2, "второй облачный портал добавлен перечитыванием")
}

// Облачный режим не принимает портал с ключом лицензии DEMO: его clientId —
// md5('BITRIXDEMOLICENCE'), общий у всех DEMO-установок, и арендатора не
// называет (ADR-0076, п. 2). Отказ — при старте, с id арендатора.
func TestCloudModeRefusesDEMOLicence(t *testing.T) {
	src := "[server]\ncloud_mode = true\n[store]\ndsn = \"/tmp/s.db\"\n" +
		"[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\nclient_id = \"9300e3d70f5eb313b91e90b11fe0bdea\"\n"

	_, _, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "хеш DEMO облачным арендатором не принимается")
	assert.Containsf(t, err.Error(), `арендатор "default": client_id — хеш ключа лицензии DEMO`,
		"отказ называет арендатора и причину: %v", err)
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

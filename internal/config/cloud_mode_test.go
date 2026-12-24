package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cloudMain = "[server]\ncloud_mode = true\n[store]\ndsn = \"/tmp/s.db\"\n" +
	"[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\nclient_id = \"" + cloudClientA + "\"\n"

var rootPaths = Paths{Sub: "/sub/", SubWS: "/subws/", Pub: "/pub/", Rest: "/rest/"}

func TestCloudModeDefaultsPathsToRoot(t *testing.T) {
	cases := []struct {
		name string
		src  string
		vars []string
		want Paths
	}{
		{name: "облачный режим файлом", src: cloudMain, want: rootPaths},
		{
			name: "облачный режим переменной",
			src:  "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + "client_id = \"" + cloudClientA + "\"\n",
			vars: []string{"BSPUSH_SERVER_CLOUD_MODE", "true"},
			want: rootPaths,
		},
		{
			name: "путь файла сильнее режима",
			src:  cloudMain + "[paths]\npub = \"/push/pub/\"\n",
			want: with(rootPaths, func(p *Paths) { p.Pub = "/push/pub/" }),
		},
		{
			name: "путь переменной сильнее режима",
			src:  cloudMain,
			vars: []string{"BSPUSH_PATHS_SUBWS", "/push/subws/"},
			want: with(rootPaths, func(p *Paths) { p.SubWS = "/push/subws/" }),
		},
		{
			name: "путь файла, равный умолчанию обычного режима, остаётся",
			src:  cloudMain + "[paths]\nsub = \"/bitrix/sub/\"\n",
			want: with(rootPaths, func(p *Paths) { p.Sub = "/bitrix/sub/" }),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, _, err := Parse([]byte(c.src), env(c.vars...))

			require.NoErrorf(t, err, "облачная конфигурация принимается: %v", err)
			assert.Truef(t, cfg.Server.CloudMode, "облачный режим включён")
			assert.Equalf(t, c.want, cfg.Paths, "пути облачного режима")
		})
	}

	cfg, _, err := Parse([]byte(minimalSrc), noEnv)
	require.NoErrorf(t, err, "обычный режим разбирается: %v", err)
	assert.Falsef(t, cfg.Server.CloudMode, "облачный режим по умолчанию выключен")
	assert.Equalf(t, defaults().Paths, cfg.Paths, "обычный режим — пути /bitrix/")
}

func TestCloudModeChangeRequiresRestart(t *testing.T) {
	running, _, err := Parse(
		[]byte(defaultTenant(key32)+"client_id = \""+cloudClientA+"\"\n[store]\ndsn = \"/tmp/s.db\"\n"),
		noEnv,
	)
	require.NoErrorf(t, err, "обычный режим разбирается: %v", err)
	fresh, _, err := Parse([]byte(cloudMain), noEnv)
	require.NoErrorf(t, err, "облачная конфигурация принимается: %v", err)
	require.Truef(t, fresh.Server.CloudMode, "свежая конфигурация — облачная")

	assert.Equalf(t, []string{"server", "paths"}, RestartRequired(running, fresh),
		"смена режима и путей по умолчанию требует перезапуска")
}

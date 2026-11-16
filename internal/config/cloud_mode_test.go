package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloudMain — основной файл облачного режима с облачным арендатором default;
// extra дописывается в конец.
const cloudMain = "[server]\ncloud_mode = true\n[store]\ndsn = \"/tmp/s.db\"\n" +
	"[[tenant]]\nid = \"default\"\nkey = \"" + key32 + "\"\nclient_id = \"" + cloudClientA + "\"\n"

// assembled — конфигурация основного файла src вместе с отказом её проверки:
// облачный режим отвергает временный заслон (cloudGateRefusal), и Parse такую
// конфигурацию не отдаёт вовсе; собранное отдаёт assemble.
func assembled(src string, vars ...string) (Config, error) {
	cfg, _, err := assemble([]byte(src), env(vars...), nil, nil)
	return cfg, err
}

// rootPaths — пути облачного режима по умолчанию: адреса портал строит от
// корня — https://<shared_server_address>/pub/ (ADR-0076).
var rootPaths = Paths{Sub: "/sub/", SubWS: "/subws/", Pub: "/pub/", Rest: "/rest/"}

// Облачный режим меняет умолчание путей на корневые — по образцу пресета
// server.mode: только у ключей, не заданных ни файлом, ни переменной.
// Обычный режим остаётся на /bitrix/. Режим включает и переменная
// BSPUSH_SERVER_CLOUD_MODE.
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
			cfg, err := assembled(c.src, c.vars...)

			require.EqualErrorf(t, err, cloudGateRefusal, "отказ — только заслон облачного режима")
			assert.Truef(t, cfg.Server.CloudMode, "облачный режим включён")
			assert.Equalf(t, c.want, cfg.Paths, "пути облачного режима")
		})
	}

	cfg, _, err := Parse([]byte(minimalSrc), noEnv)
	require.NoErrorf(t, err, "обычный режим разбирается: %v", err)
	assert.Falsef(t, cfg.Server.CloudMode, "облачный режим по умолчанию выключен")
	assert.Equalf(t, defaults().Paths, cfg.Paths, "обычный режим — пути /bitrix/")
}

// Смена режима — перезапуск, как у прочего [server] (ADR-0076): перечитывание
// называет и раздел server, и раздел paths, умолчание которого сменил режим.
func TestCloudModeChangeRequiresRestart(t *testing.T) {
	running, _, err := Parse(
		[]byte(defaultTenant(key32)+"client_id = \""+cloudClientA+"\"\n[store]\ndsn = \"/tmp/s.db\"\n"),
		noEnv,
	)
	require.NoErrorf(t, err, "обычный режим разбирается: %v", err)
	fresh, err := assembled(cloudMain)
	require.EqualErrorf(t, err, cloudGateRefusal, "отказ — только заслон облачного режима")
	require.Truef(t, fresh.Server.CloudMode, "свежая конфигурация — облачная")

	assert.Equalf(t, []string{"server", "paths"}, RestartRequired(running, fresh),
		"смена режима и путей по умолчанию требует перезапуска")
}

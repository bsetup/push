package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Годность id арендатора как префикса /<id>/ при путях [paths] (ADR-0078, см.
// CheckPrefixID): конфликтный id отвергается отказом с id, путём и ссылкой на
// решение, остальные принимаются, в том числе отличающиеся регистром или
// длиной сегмента.
func TestCheckPrefixID(t *testing.T) {
	bitrix := defaults().Paths
	pushPaths := Paths{Sub: "/push/sub/", SubWS: "/push/subws/", Pub: "/push/pub/", Rest: "/push/rest/"}
	cases := []struct {
		name  string
		id    string
		paths Paths
		want  string
	}{
		{name: "портал при путях /bitrix/", id: "portal-a", paths: bitrix},
		{name: "начало пути другим регистром", id: "Bitrix", paths: bitrix},
		{name: "сегмент короче сегмента пути", id: "bitri", paths: bitrix},
		{name: "сегмент длиннее сегмента пути", id: "pushx", paths: pushPaths},
		{
			name: "/<id>/ — начало путей", id: "push", paths: pushPaths,
			want: `id "push": префикс /push/ — начало paths.sub = "/push/sub/"`,
		},
		{
			name: "путь — начало /<id>/", id: "portal", paths: with(bitrix, func(p *Paths) { p.Rest = "/portal" }),
			want: `id "portal": префикс /portal/ — продолжение paths.rest = "/portal"`,
		},
		{
			name: "путь от корня — начало любого /<id>/", id: "portal-a", paths: with(bitrix, func(p *Paths) { p.Pub = "/" }),
			want: `id "portal-a": префикс /portal-a/ — продолжение paths.pub = "/"`,
		},
		{
			name:  "сегмент пути облачного режима",
			id:    "subws",
			paths: Paths{Sub: "/sub/", SubWS: "/subws/", Pub: "/pub/", Rest: "/rest/"},
			want:  `id "subws": префикс /subws/ — начало paths.subws = "/subws/"`,
		},
		{name: "пустой путь оставлен своему отказу", id: "portal-a", paths: with(bitrix, func(p *Paths) { p.Sub = "" })},
	}
	for _, reserved := range []string{"bitrix", "pub", "sub", "subws", "rest", "api", "register-client", "server-stat", "systemctl"} {
		cases = append(cases, struct {
			name  string
			id    string
			paths Paths
			want  string
		}{
			name: "резерв " + reserved, id: reserved, paths: pushPaths,
			want: `id "` + reserved + `": /` + reserved + `/ — путь маршрута оригинала`,
		})
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckPrefixID(c.id, c.paths)

			if c.want == "" {
				assert.NoErrorf(t, err, "id %q при путях %+v обязан приниматься: %v", c.id, c.paths, err)
				return
			}
			require.Errorf(t, err, "id %q при путях %+v обязан отвергаться", c.id, c.paths)
			assert.Containsf(t, err.Error(), c.want, "отказ называет id и путь: %v", err)
			assert.Containsf(t, err.Error(), "ADR-0078", "отказ ссылается на решение: %v", err)
		})
	}
}

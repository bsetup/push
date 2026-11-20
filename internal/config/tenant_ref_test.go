package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Отказы и предупреждения называют арендатора по id: так его называет
// эксплуатант и так его адресует окружение. Порядковый номер сдвигается, когда
// арендатора добавляют или убирают, и указывал бы на соседа (ADR-0066).
func TestTenantErrorsNameIDNotIndex(t *testing.T) {
	src := `
[server]
max_buffer_bytes = 1048576
[security]
test_key = "` + key32 + `"
[store]
dsn = "x.db"
[limits]
message_ttl = "24h"
rate_limit_enabled = true
[[tenant]]
id = "alpha"
key = "` + key32 + `"
hosts = ["A.example"]
client_id = "c"
[[tenant]]
id = "beta"
key = ""
algo = "md5"
hosts = [" "]
[tenant.limits]
max_payload = 2097152
max_conn_per_channel = -1
channel_ttl = "1h"
message_ttl = "48h"
rate_limit_enabled = false
[[tenant]]
id = "gamma"
key = "short"
hosts = ["a.example"]
client_id = "c"
`
	_, warnings, err := Parse([]byte(src), noEnv)

	require.Errorf(t, err, "конфигурация с нарушениями арендаторов обязана отвергаться")
	for _, want := range []string{
		`арендатор "beta": key: ключ подписи пуст — задайте key или key_file в файле или переменную ` +
			"BSPUSH_TENANT_BETA_KEY либо BSPUSH_TENANT_BETA_KEY_FILE",
		`арендатор "beta": algo = "md5"`,
		`арендатор "beta": пустая запись в hosts`,
		`арендатор "beta": limits.max_payload = 2097152 больше server.max_buffer_bytes = 1048576`,
		`арендатор "beta": limits.max_conn_per_channel = -1`,
		`арендатор "beta": limits.channel_ttl: срок задаётся только общей секцией`,
		`арендатор "beta": limits.message_ttl = 48h0m0s больше общего limits.message_ttl = 24h0m0s`,
		`арендатор "beta": limits.rate_limit_enabled = false при общем limits.rate_limit_enabled = true`,
		`хост "A.example" (арендатор "alpha") и хост "a.example" (арендатор "gamma") совпадают без учёта регистра`,
		`client_id "c" объявлен дважды — арендатор "alpha" и арендатор "gamma"`,
	} {
		assert.Containsf(t, err.Error(), want, "отказ обязан называть арендатора по id: %v", err)
	}
	problems := strings.Split(err.Error(), "\n  - ")[1:]
	require.NotEmptyf(t, problems, "отказ перечисляет нарушения списком: %v", err)
	for _, p := range problems {
		assert.Containsf(t, p, `арендатор "`, "каждое нарушение здесь — арендатора, и оно называет его id: %q", p)
		assert.NotContainsf(t, p, "tenant[", "порядковый номер арендатора в отказе: %q", p)
	}

	for _, want := range []string{
		`арендатор "alpha": ключ совпадает с security.test_key`,
		`арендатор "gamma": ключ короче 32 байт`,
	} {
		assert.Truef(t, hasWarning(warnings, want), "предупреждение обязано называть арендатора по id %q: %q", want, warnings)
	}
}

// Арендатор без id называется причиной, а не номером и не пустой строкой;
// переменной окружения ему не подсказывают: без годного id её нет.
func TestTenantWithoutIDIsRefusedWithReason(t *testing.T) {
	cases := map[string]string{
		"ключа id нет":       "",
		"id — пустая строка": "id = \"\"\n",
	}
	for name, id := range cases {
		t.Run(name, func(t *testing.T) {
			src := "[store]\ndsn = \"x.db\"\n[[tenant]]\n" + id + "key = \"\"\n[tenant.limits]\nmax_payload = -1\n" +
				"[[tenant]]\n" + id + "key = \"k\"\n"

			_, _, err := Parse([]byte(src), noEnv)

			require.Errorf(t, err, "арендатор без id обязан отвергаться")
			msg := err.Error()
			assert.Containsf(t, msg, "у арендатора не задан id", "отказ обязан называть причину: %v", msg)
			assert.Containsf(t, msg, "арендатор без id: key: ключ подписи пуст — задайте key или key_file в файле:",
				"ключ арендатора без id задаётся только файлом: %v", msg)
			assert.Containsf(t, msg, "арендатор без id: limits.max_payload = -1", "нарушение лимита: %v", msg)
			for _, banned := range []string{"BSPUSH_TENANT_", `арендатор ""`, `id = ""`, "tenant[", "дают одно имя переменной"} {
				assert.NotContainsf(t, msg, banned, "отказ арендатору без id не содержит %q: %v", banned, msg)
			}
		})
	}

	_, _, err := Parse([]byte("[store]\ndsn = \"x.db\"\n[[tenant]]\nid = \"-a\"\nkey = \"\"\n"), noEnv)
	require.Errorf(t, err, "негодный id обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "-a": в id допустимы`, "отказ называет id и причину: %v", err)
	assert.NotContainsf(t, err.Error(), "BSPUSH_TENANT_", "у негодного id переменной нет — и подсказки тоже: %v", err)
}

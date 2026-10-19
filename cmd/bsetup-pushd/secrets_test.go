package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Подкоманда config зовётся из ExecStartPre юнита, и всё, что она печатает, —
// в обоих потоках, — systemd уносит в journald на каждом старте. Ни одна форма
// строки подключения, собранная аудитом (internal/config/testdata/hostile/
// dsn.txt), не выходит оттуда с паролем ни на одном из трёх путей, где config
// её показывает: адрес Store, адрес присутствия в отказе валидатора и адрес
// базы арендаторов (NFR-22; аудит П3-08, П8-03).
func TestConfigPrintsNoPasswordOfAuditForms(t *testing.T) {
	for _, f := range auditDSN(t) {
		cases := map[string]string{
			"store": "[security]\nkey = \"k\"\n[store]\ndriver = \"" + f.driver + "\"\n",
			// Режим cluster не принимает присутствие на файле SQLite и
			// называет в отказе сам адрес — а форма ключ=значение и есть для
			// валидатора «не сетевой адрес».
			"presence": "[server]\nmode = \"cluster\"\n[security]\nkey = \"k\"\n[store]\ndriver = \"redis\"\n" +
				"dsn = \"redis://127.0.0.1:1/0\"\n[bus]\ndsn = \"redis://127.0.0.1:1/0\"\n[presence]\ndriver = \"sql\"\n",
			"арендаторы": "[security]\nkey = \"k\"\n[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"sql\"\n",
		}
		env := map[string]string{"store": "BSPUSH_STORE_DSN", "presence": "BSPUSH_PRESENCE_DSN", "арендаторы": "BSPUSH_TENANTS_DSN"}

		for where, src := range cases {
			t.Run(where+" "+f.driver+" "+f.secret, func(t *testing.T) {
				t.Setenv(env[where], f.dsn)
				var out, errOut bytes.Buffer

				run([]string{"config", "-config", writeConfig(t, src)}, &out, &errOut)

				assert.NotContainsf(t, out.String()+errOut.String(), f.secret,
					"config обязан печатать %s без пароля формы %s, stdout: %q, stderr: %q",
					where, f.driver, out.String(), errOut.String())
			})
		}
	}
}

// auditForm — форма строки подключения из набора аудита.
type auditForm struct{ driver, dsn, secret string }

func auditDSN(t *testing.T) []auditForm {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "config", "testdata", "hostile", "dsn.txt"))
	require.NoErrorf(t, err, "набор форм DSN аудита обязан читаться")
	var out []auditForm
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		require.Lenf(t, f, 3, "строка набора — драйвер, DSN и секрет через табуляцию: %q", line)
		out = append(out, auditForm{driver: f[0], dsn: f[1], secret: f[2]})
	}
	require.Lenf(t, out, 21, "в наборе аудита двадцать одна форма DSN")
	return out
}

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigPrintsNoPasswordOfAuditForms(t *testing.T) {
	for i, f := range auditDSN(t) {
		cases := map[string]string{
			"store": oneTenant + "[store]\ndriver = \"" + f.driver + "\"\n",
			"presence": "[server]\nmode = \"cluster\"\n" + oneTenant + "[store]\ndriver = \"redis\"\n" +
				"dsn = \"redis://127.0.0.1:1/0\"\n[bus]\ndsn = \"redis://127.0.0.1:1/0\"\n[presence]\ndriver = \"sql\"\n",
			"арендаторы": "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"sql\"\n",
		}
		env := map[string]string{
			"store":      "BSPUSH_STORE_DSN",
			"presence":   "BSPUSH_PRESENCE_DSN",
			"арендаторы": "BSPUSH_TENANTS_DSN",
		}

		for where, src := range cases {
			// Имя подтеста попадает в печатаемый путь и не должно содержать секрет.
			t.Run(fmt.Sprintf("%s %s %d", where, f.driver, i), func(t *testing.T) {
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

type auditForm struct{ driver, dsn, secret string }

func auditDSN(t *testing.T) []auditForm {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "config", "testdata", "hostile", "dsn.txt"))
	require.NoErrorf(t, err, "набор форм DSN обязан читаться")
	var out []auditForm
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		require.Lenf(t, f, 3, "строка набора — драйвер, DSN и секрет через табуляцию: %q", line)
		out = append(out, auditForm{driver: f[0], dsn: f[1], secret: f[2]})
	}
	require.Lenf(t, out, 28, "в наборе двадцать восемь форм DSN")
	return out
}

func TestInspectPrintsNoPasswordOfAuditForms(t *testing.T) {
	isolateEnvironment(t)
	for _, f := range auditDSN(t) {
		t.Run(f.driver+" "+f.secret, func(t *testing.T) {
			t.Setenv("BSPUSH_STORE_DSN", f.dsn)
			// go-redis повторяет подключение до истечения срока операции.
			path := writeConfig(t, oneTenant+"[store]\ndriver = \""+f.driver+"\"\nop_timeout = \"300ms\"\n")
			var out, errOut bytes.Buffer

			run([]string{"inspect", "-config", path, "-channel", cliPriv, "-tenant", "default"}, &out, &errOut)

			assert.NotContainsf(t, out.String()+errOut.String(), f.secret,
				"inspect обязан отказывать без пароля формы %s, stdout: %q, stderr: %q",
				f.driver, out.String(), errOut.String())
		})
	}
}

func TestServePrintsNoPasswordTailOfDSNWithAtInPassword(t *testing.T) {
	isolateEnvironment(t)
	for _, f := range auditDSN(t) {
		if !strings.Contains(f.dsn, "HEAD@") && !strings.Contains(f.dsn, "%40X@") {
			continue
		}
		t.Run(f.driver+" "+f.secret, func(t *testing.T) {
			t.Setenv("BSPUSH_STORE_DSN", f.dsn)
			path := writeConfig(t, `
[server]
shutdown_timeout = "2s"
[[tenant]]
id = "default"
key = "k"
[store]
driver = "`+f.driver+`"
op_timeout = "1s"
[[listener]]
address = "127.0.0.1:0"
routes = ["sub"]
[log]
level = "debug"
format = "json"
[observability]
address = "127.0.0.1:0"
`)
			p := launchServe(t, path)
			p.eventually(t, func() bool {
				out := p.out.String()
				return p.done() || (strings.Contains(out, "недоступн") && strings.Contains(out, "процесс запущен"))
			}, 10*time.Second, "serve обязан отказать или запуститься и записать отказ драйвера")
			if p.done() {
				var exitErr *exec.ExitError
				require.ErrorAsf(t, p.err, &exitErr, "отказ запуска обязан завершиться с кодом 1, вывод: %q", p.out.String())
				require.Equalf(t, 1, exitErr.ExitCode(), "отказ запуска обязан завершиться с кодом 1, вывод: %q", p.out.String())
			} else {
				p.signal(t, syscall.SIGTERM)
				p.waitExit(t, 10*time.Second, "остановка после SIGTERM")
				require.NoErrorf(t, p.err, "serve обязан завершиться штатно, вывод: %q", p.out.String())
			}

			assert.NotContainsf(t, p.out.String(), f.secret,
				"serve обязан обходиться без хвоста пароля формы %s, вывод: %q",
				f.driver, p.out.String())
		})
	}
}

func TestConfigRefusesDSNThatDriverRefusesToParse(t *testing.T) {
	isolateEnvironment(t)
	for _, f := range []struct {
		port, driver, dsn, secret string
		refused                   bool
	}{
		{"store", "postgres", "postgres://user:PGHEAD@PGATSECRET@127.0.0.1:1/db", "PGATSECRET", true},
		{"store", "postgres", "postgresql://user:PG%40X@PGENCATSECRET@127.0.0.1:1/db", "PGENCATSECRET", true},
		{"store", "postgres", "postgres://user:/PGLEADSLASHSECRET@127.0.0.1:1/db", "PGLEADSLASHSECRET", true},
		{"store", "mysql", "mysql://user:12?MYQUERYSECRET@127.0.0.1:1/db", "MYQUERYSECRET", true},
		{"store", "mysql", "mysql://user:pa%zzMYSQLSECRET@127.0.0.1:1/db", "MYSQLSECRET", true},
		{"store", "redis", "redis://:/REDISLEADSLASHSECRET@127.0.0.1:1/0", "REDISLEADSLASHSECRET", true},
		{"store", "mysql", "mysql://user:MYHEAD@MYATSECRET@127.0.0.1:1/db", "MYATSECRET", false},
		{"store", "redis", "redis://:RDHEAD@RDATSECRET@127.0.0.1:1/0", "RDATSECRET", false},
		{"store", "postgres", "postgres://user:PG%40ONLYSECRET@127.0.0.1:1/db", "PG%40ONLYSECRET", false},
	} {
		t.Run(f.dsn, func(t *testing.T) {
			t.Setenv("BSPUSH_STORE_DSN", f.dsn)
			path := writeConfig(
				t,
				oneTenant+"[store]\ndriver = \""+f.driver+"\"\n[observability]\naddress = \"127.0.0.1:0\"\n",
			)
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", path}, &out, &errOut)

			assert.NotContainsf(t, out.String()+errOut.String(), f.secret, "config не печатает пароль: stdout %q, stderr %q",
				out.String(), errOut.String())
			if !f.refused {
				assert.Zerof(t, code, "строку, которую драйвер разбирает, config пропускает: stderr %q", errOut.String())
				return
			}
			assert.NotZerof(t, code, "строку, которую драйвер отвергнет, config обязан отвергнуть: stdout %q", out.String())
			assert.Containsf(t, errOut.String(), "store.dsn", "отказ называет ключ: %q", errOut.String())
			assert.Containsf(t, errOut.String(), "не разобрана", "отказ называет причину: %q", errOut.String())
		})
	}
}

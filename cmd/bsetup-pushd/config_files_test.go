package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeTree раскладывает файлы конфигурации в свежем каталоге: пары «путь
// относительно каталога — содержимое». Возвращает каталог; основной файл в
// нём — config.toml.
func writeTree(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for i := 0; i+1 < len(files); i += 2 {
		file := filepath.Join(root, filepath.FromSlash(files[i]))
		require.NoErrorf(t, os.MkdirAll(filepath.Dir(file), 0o750), "каталог файла %s", files[i])
		require.NoErrorf(t, os.WriteFile(file, []byte(files[i+1]), 0o600), "файл %s", files[i])
	}
	return root
}

// includeBoth — начало основного файла, включающего фрагменты conf.d и файлы
// арендаторов tenants.d, как conffile пакета.
const includeBoth = "include = [\"conf.d/*.toml\"]\n[tenants]\ninclude = [\"tenants.d/*.toml\"]\n" +
	"[store]\ndriver = \"memory\"\n"

// FR-49: config называет каждый прочитанный файл в порядке чтения — основной,
// фрагменты, файлы арендаторов. Фрагмент, не подошедший под шаблон
// (conf.d/30-debug.conf), не прочитан, и список это показывает: по самой
// конфигурации о нём узнали бы лишь по тому, что его настройка не действует.
func TestConfigPrintsFilesRead(t *testing.T) {
	isolateEnvironment(t)
	root := writeTree(t,
		"config.toml", includeBoth,
		"conf.d/20-obs.toml", "[observability]\naddress = \"127.0.0.1:19090\"\n",
		"conf.d/10-log.toml", "[log]\nlevel = \"warn\"\n",
		"conf.d/30-debug.conf", "[log]\nlevel = \"debug\"\n",
		"tenants.d/default.toml", oneTenant,
	)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	want := "конфигурация корректна\nфайлы:\n" +
		"  " + filepath.Join(root, "config.toml") + "\n" +
		"  " + filepath.Join(root, "conf.d", "10-log.toml") + "\n" +
		"  " + filepath.Join(root, "conf.d", "20-obs.toml") + "\n" +
		"  " + filepath.Join(root, "tenants.d", "default.toml") + "\n" +
		"режим: "
	assert.Containsf(t, out.String(), want,
		"файлы обязаны печататься все и в порядке чтения — после подтверждения и до режима: %q", out.String())
}

// FR-49: строка арендатора называет файл, который его объявил, а у арендатора
// с key_file — ещё и путь файла ключа; затем способ защиты публикации
// (ADR-0075); выключенный помечен. Ключа нет ни в одной строке вывода — ни
// записанного в key, ни прочитанного из файла (NFR-22).
func TestConfigPrintsTenantOrigins(t *testing.T) {
	isolateEnvironment(t)
	keyFile := filepath.Join(t.TempDir(), "portal-b")
	require.NoErrorf(t, os.WriteFile(keyFile, []byte("секрет-из-файла-портала-б\n"), 0o600), "файл ключа")
	root := writeTree(t,
		"config.toml", includeBoth+
			"[[tenant]]\nid = \"portal-a\"\nkey = \"секрет-основного-файла\"\nhosts = [\"a.example.com\"]\n"+
			"publish_auth = \"network\"\n",
		"tenants.d/portals.toml",
		"[[tenant]]\nid = \"portal-b\"\nkey_file = \""+filepath.ToSlash(keyFile)+"\"\nhosts = [\"b.example.com\"]\n"+
			"publish_auth = \"network\"\n"+
			"[[tenant]]\nid = \"portal-c\"\nkey = \"секрет-выключенного\"\nhosts = [\"c.example.com\"]\nenabled = false\n"+
			"publish_auth = \"network\"\n",
	)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	portals := filepath.Join(root, "tenants.d", "portals.toml")
	want := "арендаторы: config\n" +
		"арендатор portal-a: " + filepath.Join(root, "config.toml") + ", публикация network\n" +
		"арендатор portal-b: " + portals + ", ключ из файла " + keyFile + ", публикация network\n" +
		"арендатор portal-c: " + portals + ", публикация network, выключен\n" +
		"listener[0]: "
	assert.Containsf(t, out.String(), want,
		"арендаторы обязаны печататься с файлом, после источника и до слушателей: %q", out.String())
	assert.NotContainsf(t, out.String()+errOut.String(), "секрет-",
		"ключ подписи не должен появляться в выводе (NFR-22), stdout: %q, stderr: %q", out.String(), errOut.String())
}

// FR-49: способ защиты публикации печатается в итоговом виде: network у
// единственного арендатора без поля publish_auth, basic с путём файла секрета
// у арендатора с publish_secret_file. Самого секрета в выводе нет (NFR-22).
// Арендатор облачного режима строки о публикации не получает: публикацию там
// проверяет подпись (ADR-0076).
func TestConfigPrintsPublishAuthAndSecretFile(t *testing.T) {
	isolateEnvironment(t)
	root := writeTree(t, "config.toml", includeBoth, "tenants.d/default.toml", oneTenant)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "арендатор default: "+filepath.Join(root, "tenants.d", "default.toml")+
		", публикация network\n", "единственный арендатор без поля — network: %q", out.String())

	const secret = "publish-secret-of-portal-b.0123456789"
	secretFile := filepath.Join(t.TempDir(), "portal-b")
	require.NoErrorf(t, os.WriteFile(secretFile, []byte(secret+"\n"), 0o600), "файл секрета")
	root = writeTree(t, "config.toml", includeBoth, "tenants.d/portal-b.toml",
		"[[tenant]]\nid = \"portal-b\"\nkey = \"k\"\npublish_auth = \"basic\"\n"+
			"publish_secret_file = \""+filepath.ToSlash(secretFile)+"\"\n")
	out.Reset()
	errOut.Reset()

	code = run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config с basic-арендатором обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "арендатор portal-b: "+filepath.Join(root, "tenants.d", "portal-b.toml")+
		", публикация basic, секрет из файла "+secretFile+"\n", "строка basic-арендатора: %q", out.String())
	assert.NotContainsf(t, out.String()+errOut.String(), secret,
		"секрет публикации не должен появляться в выводе (NFR-22), stdout: %q", out.String())

	root = writeTree(t, "config.toml", includeBoth+"[server]\ncloud_mode = true\n", "tenants.d/portal-c.toml",
		"[[tenant]]\nid = \"portal-c\"\nkey = \"cloud-key-of-portal-c.0123456789abcdef\"\n"+
			"client_id = \"6f1ed002ab5595859014ebf0951522d9\"\n")
	out.Reset()
	errOut.Reset()

	code = run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config облачного режима обязан проходить, stderr: %q", errOut.String())
	assert.Containsf(t, out.String(), "арендатор portal-c: "+filepath.Join(root, "tenants.d", "portal-c.toml")+"\n",
		"строка облачного арендатора — без способа публикации: %q", out.String())
	assert.NotContainsf(t, out.String(), "cloud-key-of-portal-c", "ключ подписи не появляется в выводе (NFR-22)")
}

// При tenants.source = "sql" арендаторов даёт только таблица: [[tenant]]
// основного файла не действуют, а файлы арендаторов не читаются. config не
// печатает ни тех, ни других, чтобы строка арендатора не читалась как
// действующий портал, и не открывает базу арендаторов.
func TestConfigPrintsNoTenantsUnderSQLSource(t *testing.T) {
	isolateEnvironment(t)
	db := filepath.Join(t.TempDir(), "tenants.db")
	root := writeTree(t,
		"config.toml", fmt.Sprintf("[tenants]\ninclude = [\"tenants.d/*.toml\"]\nsource = \"sql\"\ndsn = %q\n"+
			"[store]\ndriver = \"memory\"\n%s", db, oneTenant),
		"tenants.d/default.toml", "[[tenant]]\nid = \"default\"\nkey = \"\"\n",
	)
	var out, errOut bytes.Buffer

	code := run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

	require.Zerof(t, code, "config обязан проходить, stderr: %q", errOut.String())
	assert.NotContainsf(t, out.String(), "\nарендатор ",
		"при source = \"sql\" арендаторов конфигурации нет: %q", out.String())
	assert.NotContainsf(t, out.String(), filepath.Join(root, "tenants.d"),
		"файлы арендаторов при source = \"sql\" не читаются: %q", out.String())
	assert.NoFileExistsf(t, db, "config базу арендаторов не открывает")
}

// Отказ называет файл, в котором его причина: файлов в конфигурации много,
// и без имени причину пришлось бы искать по всем. При отказе код выхода —
// exitFail, а stdout пуст.
func TestConfigRefusalNamesTheFile(t *testing.T) {
	cases := map[string]struct {
		// want — ожидаемый отказ; %s в нём — путь файла file.
		file, src, want string
	}{
		"фрагмент": {
			"conf.d/50-log.toml", "[log]\nlevle = \"warn\"\n",
			"%s: неизвестные ключи в конфигурации: log.levle",
		},
		"файл арендаторов": {
			"tenants.d/portal-b.toml", "[[tenant]]\nid = \"portal-b\"\nkey = \"\"\n",
			`арендатор "portal-b" (%s): key: ключ подписи пуст`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			isolateEnvironment(t)
			root := writeTree(t, "config.toml", includeBoth, c.file, c.src)
			var out, errOut bytes.Buffer

			code := run([]string{"config", "-config", filepath.Join(root, "config.toml")}, &out, &errOut)

			require.Equalf(t, exitFail, code, "конфигурация обязана отвергаться, stdout: %q", out.String())
			want := fmt.Sprintf(c.want, filepath.Join(root, filepath.FromSlash(c.file)))
			assert.Containsf(t, errOut.String(), want, "отказ обязан называть файл: %q", errOut.String())
			assert.Emptyf(t, out.String(), "при отказе stdout пуст: %q", out.String())
		})
	}
}

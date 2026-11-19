package config

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretPath — путь файла ключа, как его монтируют Docker secrets.
const secretPath = "/run/secrets/push"

// keyFileMain — основной файл с единственным арендатором default, ключ
// которого — в файле file.
func keyFileMain(file string) string {
	return "[store]\ndsn = \"/tmp/s.db\"\n[[tenant]]\nid = \"default\"\nkey_file = \"" + file + "\"\n"
}

// keyMain — основной файл с единственным арендатором default и ключом key.
func keyMain(key string) string {
	return "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key)
}

// withSecret кладёт в fsys файл ключа secretPath с содержимым data.
func withSecret(fsys fstest.MapFS, data string) fstest.MapFS {
	fsys[strings.TrimPrefix(secretPath, "/")] = &fstest.MapFile{Data: []byte(data)}
	return fsys
}

// Ключ арендатора берётся из файла key_file — так его отдают Docker secrets:
// значение переменной окружения видно в docker inspect, а файл секрета — нет.
// Путь остаётся в конфигурации: по нему видно, откуда ключ.
func TestKeyFileSuppliesTenantKey(t *testing.T) {
	fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), key32+"\n")

	cfg, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "ключ из файла обязан приниматься: %v", err)
	assert.Emptyf(t, warnings, "предупреждать не о чем: %q", warnings)
	tenant := tenantByID(t, cfg, "default")
	assert.Equalf(t, key32, tenant.Key, "ключ арендатора — содержимое файла без перевода строки")
	assert.Equalf(t, secretPath, tenant.KeyFile, "путь к файлу ключа остаётся в конфигурации")
}

// Образ Docker несёт арендатора default с пустым ключом, а путь к секрету
// задаёт переменная BSPUSH_TENANT_DEFAULT_KEY_FILE: ключ читается из файла,
// и о переменной не предупреждают — она известна.
func TestKeyFileFromEnvFillsEmptyFileKey(t *testing.T) {
	fsys := withSecret(layout("config.toml", tenantsMain, "tenants.d/default.toml", defaultTenant("")), key32)
	vars := []string{"BSPUSH_TENANT_DEFAULT_KEY_FILE", secretPath}

	cfg, warnings, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "путь к ключу из окружения обязан приниматься: %v", err)
	assert.Emptyf(t, warnings, "переменная пути к ключу известна: %q", warnings)
	assert.Equalf(t, key32, tenantByID(t, cfg, "default").Key, "ключ — из файла, названного переменной")
}

// key и key_file вместе отвергаются, откуда бы ни пришло каждое: правило
// старшинства решало бы молча, какой ключ действует, а неверный ключ даёт 4010
// на каждую подпись портала. Отказ называет арендатора и оба выхода: правку
// файла или окружения и пустую переменную.
func TestKeyFileAndKeyTogetherAreRefused(t *testing.T) {
	for name, c := range map[string]struct {
		main string
		vars []string
	}{
		"оба в файле": {keyMain(key32) + "key_file = \"" + secretPath + "\"\n", nil},
		"key в файле, путь — переменной": {
			keyMain(key32), []string{"BSPUSH_TENANT_DEFAULT_KEY_FILE", secretPath},
		},
		"путь в файле, key — переменной": {
			keyFileMain(secretPath), []string{"BSPUSH_TENANT_DEFAULT_KEY", key32},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := withSecret(layout("config.toml", c.main), key32)

			_, _, err := LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))

			require.Errorf(t, err, "key и key_file вместе обязаны отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key и key_file заданы вместе — ключ задаёт одно `+
				"из двух; лишнее уберите из файла или из окружения, а значение файла, не правя его, снимает "+
				"переменная с пустым значением — BSPUSH_TENANT_DEFAULT_KEY= или BSPUSH_TENANT_DEFAULT_KEY_FILE=",
				"отказ называет арендатора и выход: %v", err)
		})
	}
}

// Переменная с пустым значением снимает key_file файла — так ключ из
// окружения заменяет файл ключа, не трогая файл конфигурации.
func TestEmptyKeyFileVariableClearsFileKeyFile(t *testing.T) {
	fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), "key-from-secret-file-0123456789abcdef")
	vars := []string{"BSPUSH_TENANT_DEFAULT_KEY_FILE", "", "BSPUSH_TENANT_DEFAULT_KEY", key32}

	cfg, _, err := LoadFS(fsys, mainFile, env(vars...), environ(vars...))

	require.NoErrorf(t, err, "ключ из окружения при снятом key_file обязан приниматься: %v", err)
	tenant := tenantByID(t, cfg, "default")
	assert.Equalf(t, key32, tenant.Key, "ключ — из переменной, файл не читался")
	assert.Emptyf(t, tenant.KeyFile, "путь к файлу снят пустой переменной")
}

// Срезается один концевой перевод строки — \n или \r\n: его дописывают echo и
// редакторы. Остальные байты — ключ как есть: пробелы по краям ключа портала
// обрезать нельзя, подпись на стороне PHP их учитывает.
func TestKeyFileTrailingNewlineIsTrimmed(t *testing.T) {
	for name, c := range map[string]struct{ data, want string }{
		"\\n":                 {key32 + "\n", key32},
		"\\r\\n":              {key32 + "\r\n", key32},
		"без перевода строки": {key32, key32},
		"пробелы по краям ключа": {" " + key32 + " \n", " " + key32 + " "},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), c.data)

			cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.NoErrorf(t, err, "ключ из файла обязан приниматься: %v", err)
			assert.Equalf(t, c.want, tenantByID(t, cfg, "default").Key, "срезан один концевой перевод строки")
		})
	}
}

// Предел файла ключа, maxKeyFileBytes, включительно: файл такого размера
// принимается как ключ, на байт больший отвергается
// (TestUnreadableOrEmptyKeyFileIsRefusedWithoutContent).
func TestKeyFileOfExactly64KiBIsAccepted(t *testing.T) {
	key := strings.Repeat("k", maxKeyFileBytes)
	fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), key)

	cfg, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "файл ключа ровно в 64 КиБ обязан приниматься: %v", err)
	assert.Lenf(t, tenantByID(t, cfg, "default").Key, maxKeyFileBytes, "ключ прочитан целиком")
}

// Короткий ключ из файла вызывает предупреждение, как ключ из key (ADR-0060), и
// предупреждение содержимого файла не цитирует (NFR-22).
func TestKeyFileContentNeverAppearsInMessages(t *testing.T) {
	const secret = "short-secret-in-file"
	fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), secret+"\n")

	_, warnings, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.NoErrorf(t, err, "короткий ключ портала — предупреждение, а не отказ: %v", err)
	assert.Truef(t, hasWarning(warnings, `арендатор "default": ключ короче 32 байт`),
		"о коротком ключе из файла предупреждают: %q", warnings)
	for _, w := range warnings {
		assert.NotContainsf(t, w, secret, "предупреждение цитирует ключ из файла: %q", w)
	}
}

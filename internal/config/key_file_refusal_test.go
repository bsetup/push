package config

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secretMarker — содержимое файлов ключа в отказах: его не цитирует ни один
// отказ (NFR-22).
const secretMarker = "secret-marker-of-key-file"

// Файл ключа, которого нет, который не прочитать как ключ или в котором
// ключа нет, — отказ при загрузке, а не арендатор, отвечающий 4010 на каждую
// подпись. Отказ называет арендатора, путь и причину, содержимого файла не
// цитирует (NFR-22) и не повторяется вторым отказом «ключ подписи пуст».
func TestUnreadableOrEmptyKeyFileIsRefusedWithoutContent(t *testing.T) {
	secret := strings.TrimPrefix(secretPath, "/")
	for name, c := range map[string]struct {
		file *fstest.MapFile // nil — файла нет
		want string
	}{
		"нет файла": {nil, "файла нет"},
		"каталог":   {&fstest.MapFile{Mode: fs.ModeDir | 0o755}, "это каталог, а не файл ключа"},
		"не обычный файл": {
			&fstest.MapFile{Data: []byte(secretMarker), Mode: fs.ModeNamedPipe}, "не обычный файл",
		},
		"на байт больше 64 КиБ": {
			&fstest.MapFile{Data: []byte(strings.Repeat(secretMarker, maxKeyFileBytes)[:maxKeyFileBytes+1])},
			"файл больше 65536 байт — это не ключ подписи",
		},
		"пустой":        {&fstest.MapFile{}, "ключа в файле нет: файл пуст или в нём только перевод строки"},
		"только \\n":    {&fstest.MapFile{Data: []byte("\n")}, "ключа в файле нет"},
		"только \\r\\n": {&fstest.MapFile{Data: []byte("\r\n")}, "ключа в файле нет"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", keyFileMain(secretPath))
			if c.file != nil {
				fsys[secret] = c.file
			}

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "негодный файл ключа обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+secretPath+`": `+c.want,
				"отказ называет арендатора, путь и причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ цитирует содержимое файла: %v", err)
			assert.NotContainsf(t, err.Error(), "ключ подписи пуст", "второй отказ о том же ключе: %v", err)
		})
	}
}

// Ключ подписи пишется одной строкой: перевод строки или \r, оставшийся после
// среза одного концевого \n или \r\n, — отказ. Вторая строка или \r от
// редактора дали бы ключ, не совпадающий с ключом портала, — 4010 на каждую
// подпись. Отказ содержимого не цитирует.
func TestMultilineKeyFileIsRefused(t *testing.T) {
	for name, data := range map[string]string{
		"вторая строка":               key32 + "\n" + secretMarker + "\n",
		"два перевода строки в конце": secretMarker + key32 + "\n\n",
		"одиночный \\r в конце":       secretMarker + key32 + "\r",
		"\\r внутри":                  secretMarker + "\r" + key32,
	} {
		t.Run(name, func(t *testing.T) {
			fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), data)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "ключ в несколько строк обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+secretPath+`": в файле больше `+
				`одной строки или символ \r — ключ подписи записывается одной строкой`,
				"отказ называет арендатора, путь и причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ цитирует содержимое файла: %v", err)
		})
	}
}

// key_file = "/" — корень файловой системы, каталог: отказ называет его так
// же, как любой каталог, а не пустым именем.
func TestRootKeyFileIsRefusedAsDirectory(t *testing.T) {
	_, _, err := LoadFS(layout("config.toml", keyFileMain("/")), mainFile, noEnv, nil)

	require.Errorf(t, err, "корень вместо файла ключа обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "default": key_file = "/": это каталог, а не файл ключа`,
		"отказ называет путь и причину: %v", err)
}

// [[tenant]] основного файла проверяется и при tenants.source = "sql", хотя
// не действует, — пустой key отвергается и тогда; так же читается и его
// key_file, и файла, которого нет, — отказ.
func TestKeyFileOfMainTenantIsReadUnderSQLSource(t *testing.T) {
	main := "[store]\ndsn = \"/tmp/s.db\"\n[tenants]\nsource = \"sql\"\ndsn = \"/tmp/t.db\"\n" +
		"[[tenant]]\nid = \"default\"\nkey_file = \"" + secretPath + "\"\n"

	_, _, err := LoadFS(layout("config.toml", main), mainFile, noEnv, nil)

	require.Errorf(t, err, "файл ключа, которого нет, обязан отвергаться и при source = \"sql\"")
	assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+secretPath+`": файла нет`,
		"отказ называет арендатора и путь: %v", err)
}

// Ключ из файла подчиняется правилам ключа подписи, как ключ из key: из
// одних пробелов — обрезанная подстановка, CHANGE-ME… — плейсхолдер шаблона
// (ADR-0006). Отказ называет файл, а не key, и ключа не цитирует.
func TestKeyFileKeyFollowsSigningKeyRules(t *testing.T) {
	for name, c := range map[string]struct{ data, want string }{
		"пробелы":     {"   \n", "ключ подписи состоит из одних пробелов"},
		"плейсхолдер": {"CHANGE-ME-" + secretMarker + "\n", "ключ подписи — плейсхолдер CHANGE-ME… из шаблона"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := withSecret(layout("config.toml", keyFileMain(secretPath)), c.data)

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "негодный ключ из файла обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key_file = "`+secretPath+`": `+c.want,
				"отказ называет файл ключа: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ цитирует ключ: %v", err)
		})
	}
}

// Относительный путь key_file — отказ: его было бы не от чего отсчитывать —
// от основного файла, от файла арендаторов или от рабочего каталога, если
// путь задан переменной. Файл есть в обоих местах, и отказ — не из-за его
// отсутствия.
func TestRelativeKeyFileIsRefused(t *testing.T) {
	fsys := layout("config.toml", keyFileMain("secrets/push"), "secrets/push", key32)
	fsys["secrets/push"] = &fstest.MapFile{Data: []byte(key32)}

	_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

	require.Errorf(t, err, "относительный key_file обязан отвергаться")
	assert.Containsf(t, err.Error(), `арендатор "default": key_file: путь не абсолютный`,
		"отказ называет арендатора и причину: %v", err)
}

// Не абсолютный key_file — часто сам ключ: переменная …_KEY_FILE, заданная
// вместо …_KEY, или ключ, вписанный в key_file файла. Отказ значения не
// показывает ни в тексте, ни в предупреждениях: из ExecStartPre он ушёл бы в
// journald (NFR-22).
func TestRelativeKeyFileValueIsNotShown(t *testing.T) {
	const value = secretMarker + "-0123456789abcdef"
	for name, c := range map[string]struct {
		src  string
		vars []string
	}{
		"в файле":     {keyFileMain(value), nil},
		"в окружении": {keyMain(""), []string{"BSPUSH_TENANT_DEFAULT_KEY_FILE", value}},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", c.src)

			_, warnings, err := LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))

			require.Errorf(t, err, "не абсолютный key_file обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key_file: путь не абсолютный (значение не показано`,
				"отказ называет арендатора и причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ показывает значение key_file: %v", err)
			for _, w := range warnings {
				assert.NotContainsf(t, w, secretMarker, "предупреждение показывает значение key_file: %q", w)
			}
		})
	}
}

// Parse разбирает содержимое без файловой системы, и ключ из файла ему
// читать неоткуда: key_file отвергается — и из содержимого, и из окружения, —
// а не превращается в отказ «ключ подписи пуст» по причине, которой в
// конфигурации нет.
func TestParseRefusesKeyFile(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		vars []string
	}{
		"в содержимом": {keyFileMain(secretPath), nil},
		"в окружении":  {keyMain(""), []string{"BSPUSH_TENANT_DEFAULT_KEY_FILE", secretPath}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Parse([]byte(c.src), env(c.vars...))

			require.Errorf(t, err, "key_file в Parse обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": key_file: файл ключа читает только загрузка`,
				"отказ называет причину: %v", err)
			assert.NotContainsf(t, err.Error(), "ключ подписи пуст", "второй отказ о том же ключе: %v", err)
		})
	}
}

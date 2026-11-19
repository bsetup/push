package config

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishSecretPath — путь файла секрета публикации, как его монтируют Docker
// secrets.
const publishSecretPath = "/run/secrets/publish"

// basicMain — основной файл с единственным basic-арендатором default; extra —
// его ключи секрета.
func basicMain(extra string) string {
	return "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + "publish_auth = \"basic\"\n" + extra
}

// withPublishSecret кладёт в fsys файл секрета publishSecretPath.
func withPublishSecret(fsys fstest.MapFS, data string) fstest.MapFS {
	fsys[strings.TrimPrefix(publishSecretPath, "/")] = &fstest.MapFile{Data: []byte(data)}
	return fsys
}

// Секрет публикации задаётся значением, файлом или переменными по правилам
// чтения key_file (ADR-0075, ADR-0069): файл читается при загрузке после
// окружения, срезается один концевой перевод строки, путь остаётся в
// конфигурации. Ни файл, ни переменная отказа не дают.
func TestPublishSecretComesFromFileAndEnv(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		file string
		vars []string
	}{
		"файл из конфигурации": {basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"), secretA + "\n", nil},
		"файл из переменной": {
			basicMain(""), secretA + "\r\n", []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE", publishSecretPath},
		},
		"значение из переменной": {basicMain(""), "", []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET", secretA}},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", c.src)
			if c.file != "" {
				fsys = withPublishSecret(fsys, c.file)
			}

			cfg, _, err := LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))

			require.NoErrorf(t, err, "секрет принят без отказа: %v", err)
			require.Lenf(t, cfg.TenantList, 1, "арендатор собран")
			assert.Equalf(t, secretA, cfg.TenantList[0].PublishSecret, "секрет публикации — без перевода строки")
			if c.file != "" {
				assert.Equalf(t, publishSecretPath, cfg.TenantList[0].PublishSecretFile, "путь файла остаётся")
			}
		})
	}
}

// Файл секрета, которого нет, который не прочитать или в котором секрет
// негоден, отвергается при загрузке; отказ называет id и путь, содержимого
// файла не цитирует (NFR-22). Правила значения свои, у секрета публикации:
// знаки, которые rawurlencode портала оставляет как есть, и длина не меньше
// minPublishSecretBytes.
func TestPublishSecretFileIsRefusedWithoutContent(t *testing.T) {
	for name, c := range map[string]struct {
		file *fstest.MapFile // nil — файла нет
		want string
	}{
		"нет файла":     {nil, "файла нет"},
		"каталог":       {&fstest.MapFile{Mode: fs.ModeDir | 0o755}, "это каталог, а не файл секрета"},
		"пустой":        {&fstest.MapFile{}, "секрета в файле нет: файл пуст или в нём только перевод строки"},
		"вторая строка": {&fstest.MapFile{Data: []byte(secretA + "\n" + secretMarker + "\n")}, "в файле больше одной строки или символ \\r — секрет публикации записывается одной строкой"},
		"на байт больше 64 КиБ": {
			&fstest.MapFile{Data: []byte(strings.Repeat(secretMarker, maxKeyFileBytes)[:maxKeyFileBytes+1])},
			"файл больше 65536 байт — это не секрет публикации",
		},
		"31 байт":           {&fstest.MapFile{Data: []byte(secretMarker[:25] + "-12345\n")}, "секрет публикации короче 32 байт"},
		"недопустимый знак": {&fstest.MapFile{Data: []byte(secretMarker + "/" + secretA + "\n")}, "в секрете публикации допустимы латинские буквы, цифры"},
	} {
		t.Run(name, func(t *testing.T) {
			fsys := layout("config.toml", basicMain("publish_secret_file = \""+publishSecretPath+"\"\n"))
			if c.file != nil {
				fsys[strings.TrimPrefix(publishSecretPath, "/")] = c.file
			}

			_, _, err := LoadFS(fsys, mainFile, noEnv, nil)

			require.Errorf(t, err, "негодный файл секрета обязан отвергаться")
			assert.Containsf(t, err.Error(), `арендатор "default": publish_secret_file = "`+publishSecretPath+`": `+c.want,
				"отказ называет арендатора, путь и причину: %v", err)
			assert.NotContainsf(t, err.Error(), secretMarker, "отказ цитирует содержимое файла: %v", err)
			assert.NotContainsf(t, err.Error(), "без секрета публикации", "второй отказ о том же секрете: %v", err)
		})
	}
}

// Значение и файл вместе отвергаются, откуда бы ни пришло каждое: действующий
// секрет зависел бы от правила старшинства. Отказ об относительном пути не
// показывает значения: на месте пути бывает сам секрет. Parse файлов не
// читает и publish_secret_file отвергает, а не превращает в «секрета нет».
func TestPublishSecretFileRulesFollowKeyFile(t *testing.T) {
	for name, c := range map[string]struct {
		src   string
		vars  []string
		parse bool
		want  string
	}{
		"значение и файл вместе": {
			src:  basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"),
			vars: []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET", secretB},
			want: "publish_secret и publish_secret_file заданы вместе — секрет задаёт одно из двух; лишнее уберите " +
				"из файла или из окружения, а значение файла, не правя его, снимает переменная с пустым значением — " +
				"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET= или BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE= (ADR-0075)",
		},
		"относительный путь": {
			src:  basicMain(""),
			vars: []string{"BSPUSH_TENANT_DEFAULT_PUBLISH_SECRET_FILE", secretMarker + "-0123456789abcdef"},
			want: "publish_secret_file: путь не абсолютный (значение не показано — это может быть сам секрет, а ему " +
				"место в publish_secret)",
		},
		"Parse": {
			src: basicMain("publish_secret_file = \"" + publishSecretPath + "\"\n"), parse: true,
			want: "publish_secret_file: файл секрета читает только загрузка файла конфигурации",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			if c.parse {
				_, _, err = Parse([]byte(c.src), env(c.vars...))
			} else {
				fsys := withPublishSecret(layout("config.toml", c.src), secretA)
				_, _, err = LoadFS(fsys, mainFile, env(c.vars...), environ(c.vars...))
			}

			require.Errorf(t, err, "%s: конфигурация обязана отвергаться", name)
			assert.Containsf(t, err.Error(), `арендатор "default": `+c.want, "отказ называет причину и выход: %v", err)
			for _, secret := range []string{secretA, secretB, secretMarker} {
				assert.NotContainsf(t, err.Error(), secret, "отказ цитирует секрет: %v", err)
			}
			assert.NotContainsf(t, err.Error(), "без секрета публикации", "второй отказ о том же секрете: %v", err)
		})
	}
}

// Файл секрета у арендатора, которому секрет не положен (network, без способа
// или облачный), отвергается одним отказом с настоящей причиной: секрет здесь
// не проверяется. Файл не читается, его может не быть, и второго отказа о
// нём нет.
func TestPublishSecretFileOfTenantWithoutBasicIsRefusedOnce(t *testing.T) {
	file := "publish_secret_file = \"" + publishSecretPath + "\"\n"
	normalGuard := `арендатор "default": publish_secret_file задан без publish_auth = "basic" — секрет публикации проверяется только у basic-арендатора (ADR-0075)`
	cloudAuthGuard := `арендатор "default": publish_auth в облачном режиме не задаётся — публикацию каждого арендатора проверяет подпись signature= (ADR-0076)`
	cloudFileGuard := `арендатор "default": publish_secret_file в облачном режиме не задаётся — публикацию проверяет подпись, секрета публикации нет (ADR-0076)`
	for name, c := range map[string]struct {
		src  string
		want []string
	}{
		"network": {
			src:  "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + "publish_auth = \"network\"\n" + file,
			want: []string{normalGuard},
		},
		"способ не объявлен": {
			src:  "[store]\ndsn = \"/tmp/s.db\"\n" + defaultTenant(key32) + file,
			want: []string{normalGuard},
		},
		"облачный режим": {
			src:  cloudMain + file,
			want: []string{cloudFileGuard},
		},
		"облачный режим и basic": {
			src:  cloudMain + "publish_auth = \"basic\"\n" + file,
			want: []string{cloudAuthGuard, cloudFileGuard},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := LoadFS(layout("config.toml", c.src), mainFile, noEnv, nil)

			require.Errorf(t, err, "%s: секрет без basic обязан отвергаться", name)
			assert.EqualErrorf(t, err,
				"конфигурация неработоспособна:\n  - "+strings.Join(c.want, "\n  - "),
				"%s: ровно ожидаемые отказы; файл не читается и не порождает второй отказ: %v", name, err)
		})
	}
}
